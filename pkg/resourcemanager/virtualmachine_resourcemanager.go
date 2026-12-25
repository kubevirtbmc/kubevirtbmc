package resourcemanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiclient "kubevirt.io/client-go/containerizeddataimporter"
	kvclient "kubevirt.io/client-go/kubevirt"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	"kubevirt.io/kubevirtbmc/pkg/accesslog"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bmcv1 "kubevirt.io/kubevirtbmc/api/bmc/v1beta1"
	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/util"
)

const (
	defaultComputerSystemId = "1"
	defaultManagerId        = "BMC"
	defaultManagerName      = "Manager"
	defaultVirtualMediaId   = "CD1"
	defaultVirtualMediaName = "Virtual Media"

	// orphanDataVolumeTimeout bounds the wait for a leftover virtual media
	// DataVolume to go before a new one is created under its name.
	orphanDataVolumeTimeout = 2 * time.Minute

	// pauseTimeout bounds the wait for KubeVirt to report a pause or resume.
	pauseTimeout      = 5 * time.Second
	pausePollInterval = 100 * time.Millisecond
	// unconfirmedPauseTTL is how long an unconfirmed request outweighs the
	// condition, so one KubeVirt never reports cannot block the opposite.
	unconfirmedPauseTTL = time.Minute
)

var (
	powerStateMap = map[bool]server.ResourcePowerState{
		true:  server.RESOURCEPOWERSTATE_ON,
		false: server.RESOURCEPOWERSTATE_OFF,
	}
	bootSourceMap = map[BootDevice]server.ComputerSystemBootSource{
		BootDevicePxe: server.COMPUTERSYSTEMBOOTSOURCE_PXE,
		BootDeviceHdd: server.COMPUTERSYSTEMBOOTSOURCE_HDD,
		BootDeviceCd:  server.COMPUTERSYSTEMBOOTSOURCE_CD,
	}
)

type bootOverrideCoordinator struct {
	mu      sync.Mutex
	changed chan struct{}
}

func newBootOverrideCoordinator() bootOverrideCoordinator {
	return bootOverrideCoordinator{changed: make(chan struct{}, 1)}
}

// pauseRequest is a pause or resume KubeVirt accepted but has not reported.
type pauseRequest struct {
	want    bool
	vmiUID  types.UID
	expires time.Time
}

type VirtualMachineResourceManager struct {
	virtClient kvclient.Interface
	cdiClient  cdiclient.Interface
	store      StateStore
	// vmConfigSource resolves the virtual media knobs at InsertMedia time;
	// see VirtualMediaConfigSource for the managed/standalone split.
	vmConfigSource VirtualMediaConfigSource
	// kubeClient reads the CA bundle ConfigMap at insert time; the agent sizes
	// the image itself, unlike CDI which resolves CertConfigMap server-side.
	kubeClient client.Client

	// firmwareVersion is reported as Redfish Manager.FirmwareVersion
	// (the BMC build identity, typically the git commit SHA).
	firmwareVersion string

	namespace    string
	name         string
	systemUUID   string
	systemSerial string

	computerSystem ComputerSystemInterface
	manager        ManagerInterface
	virtualMedia   VirtualMediaInterface

	// bootOverrides serializes Set, Clear and Reconcile for both persistence
	// backends. Recreate deployments guarantee this coordinator is the only
	// active writer in managed mode.
	bootOverrides bootOverrideCoordinator

	// pauseMu serializes Pause and Resume and guards unconfirmedPause.
	pauseMu          sync.Mutex
	unconfirmedPause *pauseRequest
}

func NewVirtualMachineResourceManager(
	virtClient kvclient.Interface,
	cdiClient cdiclient.Interface,
	store StateStore,
	kubeClient client.Client,
	vmConfigSource VirtualMediaConfigSource,
	firmwareVersion string,
) *VirtualMachineResourceManager {
	return &VirtualMachineResourceManager{
		virtClient:      virtClient,
		cdiClient:       cdiClient,
		store:           store,
		kubeClient:      kubeClient,
		vmConfigSource:  vmConfigSource,
		firmwareVersion: firmwareVersion,
		bootOverrides:   newBootOverrideCoordinator(),
	}
}

func (m *VirtualMachineResourceManager) Initialize(ctx context.Context, namespace, name string) error {
	vm, err := m.virtClient.KubevirtV1().VirtualMachines(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}

	m.namespace = vm.Namespace
	m.name = vm.Name

	// The VM firmware carries the SMBIOS identity the BMC mirrors on IPMI/Redfish.
	var firmware kubevirtv1.Firmware
	if vm.Spec.Template != nil && vm.Spec.Template.Spec.Domain.Firmware != nil {
		firmware = *vm.Spec.Template.Spec.Domain.Firmware
	}
	m.systemUUID = util.SystemUUID(string(firmware.UUID), vm.Name)
	if m.systemUUID == util.ZeroSystemUUID {
		logrus.Warnf("VM %s/%s has an unusable firmware.uuid %q; reporting the null system UUID",
			vm.Namespace, vm.Name, firmware.UUID)
	}
	m.systemSerial = util.SystemSerial(firmware.Serial, string(vm.UID))

	// Initialize computer system
	m.computerSystem = NewComputerSystem(
		defaultComputerSystemId,
		util.SystemName(vm.Namespace, vm.Name),
		m.systemUUID,
		m.systemSerial,
		powerStateMap[vm.Status.Ready],
	)

	// Initialize manager
	m.manager = NewManager(defaultManagerId, defaultManagerName, m.firmwareVersion)

	// Initialize virtual media
	m.virtualMedia = NewVirtualMedia(defaultVirtualMediaId, defaultVirtualMediaName)

	// Build relationships
	var (
		oDataComputerSystem OdataInterface = m.computerSystem
		oDataManager        OdataInterface = m.manager
	)
	if err := oDataComputerSystem.ManagedBy(oDataManager); err != nil {
		return err
	}
	if err := oDataManager.Manage(oDataComputerSystem); err != nil {
		return err
	}

	return nil
}

func (m *VirtualMachineResourceManager) GetComputerSystem(ctx context.Context) (ComputerSystemInterface, error) {
	if m.computerSystem == nil {
		return nil, fmt.Errorf("computer system not initialized")
	}

	// Update power state and hardware summaries just-in-time until we actually
	// implement a control loop for them.
	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	vmi, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	if apierrors.IsNotFound(err) {
		vmi = nil
	}

	powerState, err := m.getComputerSystemPowerState(vm, vmi)
	if err != nil {
		return nil, err
	}
	computerSystem := m.computerSystem.Clone()
	computerSystem.SetPowerState(powerState)

	if vmi != nil && !vmi.IsFinal() {
		computerSystem.SetPauseUnsupported(pauseBlockedByProbe(&vmi.Spec))
	} else if vm.Spec.Template != nil {
		computerSystem.SetPauseUnsupported(pauseBlockedByProbe(&vm.Spec.Template.Spec))
	}

	var domain *kubevirtv1.DomainSpec
	switch {
	case vmi != nil && !vmi.IsFinal():
		domain = vmi.Spec.Domain.DeepCopy()
		if topology := vmi.Status.CurrentCPUTopology; topology != nil {
			if domain.CPU == nil {
				domain.CPU = &kubevirtv1.CPU{}
			}
			domain.CPU.Sockets = topology.Sockets
			domain.CPU.Cores = topology.Cores
			domain.CPU.Threads = topology.Threads
		}
		if memory := vmi.Status.Memory; memory != nil && memory.GuestCurrent != nil {
			if domain.Memory == nil {
				domain.Memory = &kubevirtv1.Memory{}
			}
			domain.Memory.Guest = memory.GuestCurrent
		}
	case vm.Spec.Template != nil && vm.Spec.Instancetype == nil:
		// TODO: Resolve instancetype and preference references for stopped VMs.
		domain = &vm.Spec.Template.Spec.Domain
	}
	computerSystem.SetHardwareSummary(domain)

	return computerSystem, nil
}

func (m *VirtualMachineResourceManager) getComputerSystemPowerState(
	vm *kubevirtv1.VirtualMachine,
	vmi *kubevirtv1.VirtualMachineInstance,
) (server.ResourcePowerState, error) {
	switch vm.Status.PrintableStatus {
	case kubevirtv1.VirtualMachineStatusRunning, kubevirtv1.VirtualMachineStatusMigrating:
		return server.RESOURCEPOWERSTATE_ON, nil
	case kubevirtv1.VirtualMachineStatusStopped:
		if alwaysPowerOn(vm) || vmiRestartExpected(vm, vmi) {
			return server.RESOURCEPOWERSTATE_ON, nil
		}
		return server.RESOURCEPOWERSTATE_OFF, nil
	case kubevirtv1.VirtualMachineStatusCrashLoopBackOff:
		// KubeVirt retries once the backoff expires.
		if alwaysPowerOn(vm) {
			return server.RESOURCEPOWERSTATE_ON, nil
		}
	case kubevirtv1.VirtualMachineStatusPaused:
		return server.RESOURCEPOWERSTATE_PAUSED, nil
	case kubevirtv1.VirtualMachineStatusStarting,
		kubevirtv1.VirtualMachineStatusWaitingForVolumeBinding:
		return server.RESOURCEPOWERSTATE_POWERING_ON, nil
	case kubevirtv1.VirtualMachineStatusProvisioning:
		if vm.Spec.RunStrategy != nil && *vm.Spec.RunStrategy == kubevirtv1.RunStrategyOnce {
			if vmi == nil {
				return server.RESOURCEPOWERSTATE_POWERING_ON, nil
			}
			if vmi.IsFinal() {
				return server.RESOURCEPOWERSTATE_OFF, nil
			}
			return server.RESOURCEPOWERSTATE_POWERING_ON, nil
		}
		if hasPendingStartRequest(vm.Status.StateChangeRequests) {
			return server.RESOURCEPOWERSTATE_POWERING_ON, nil
		}
		runStrategy, err := vm.RunStrategy()
		if err != nil {
			return server.RESOURCEPOWERSTATE_OFF, nil
		}
		switch runStrategy {
		case kubevirtv1.RunStrategyAlways, kubevirtv1.RunStrategyRerunOnFailure:
			return server.RESOURCEPOWERSTATE_POWERING_ON, nil
		case kubevirtv1.RunStrategyManual:
			if vmi == nil || vmi.IsFinal() {
				return server.RESOURCEPOWERSTATE_OFF, nil
			}
			return server.RESOURCEPOWERSTATE_POWERING_ON, nil
		default:
			return server.RESOURCEPOWERSTATE_OFF, nil
		}
	case kubevirtv1.VirtualMachineStatusStopping, kubevirtv1.VirtualMachineStatusTerminating:
		return server.RESOURCEPOWERSTATE_POWERING_OFF, nil
	}

	// Error and unknown VM statuses do not establish the actual power state.
	// The VMI can; if it cannot either, omit PowerState rather than inventing
	// a non-standard Redfish enum or guessing Off.
	if vmi == nil {
		return server.RESOURCEPOWERSTATE_OFF, nil
	}

	if isVMIPaused(vmi) {
		return server.RESOURCEPOWERSTATE_PAUSED, nil
	}
	switch vmi.Status.Phase {
	case kubevirtv1.Running:
		return server.RESOURCEPOWERSTATE_ON, nil
	case kubevirtv1.Pending, kubevirtv1.Scheduling, kubevirtv1.Scheduled:
		return server.RESOURCEPOWERSTATE_POWERING_ON, nil
	case kubevirtv1.Succeeded, kubevirtv1.Failed:
		return server.RESOURCEPOWERSTATE_OFF, nil
	default:
		return "", nil
	}
}

// alwaysPowerOn reports whether the VM is set to always run and is not being
// deleted. KubeVirt then restores the VM on its own after any guest shutdown or
// failed start, so reporting Off in the gap between VMIs would make clients skip
// the power-off that keeps it halted (issue #342).
func alwaysPowerOn(vm *kubevirtv1.VirtualMachine) bool {
	rs, err := vm.RunStrategy()
	return err == nil && rs == kubevirtv1.RunStrategyAlways && vm.DeletionTimestamp == nil
}

// vmiRestartExpected reports whether KubeVirt is about to replace a failed VMI
// under RunStrategyRerunOnFailure. The VM reads as Stopped in this window, but
// it is only between two starts: reporting Off would tell clients there is
// nothing left to power off, and KubeVirt would boot the VM again behind their
// back (issue #342).
func vmiRestartExpected(vm *kubevirtv1.VirtualMachine, vmi *kubevirtv1.VirtualMachineInstance) bool {
	if vmi == nil || !vmi.IsFinal() || vmi.Status.Phase != kubevirtv1.Failed {
		return false
	}
	rs, err := vm.RunStrategy()
	return err == nil && rs == kubevirtv1.RunStrategyRerunOnFailure
}

func (m *VirtualMachineResourceManager) GetManager(ctx context.Context) (ManagerInterface, error) {
	return m.manager, nil
}

// GetVirtualMedia reads the media state from the VM on every call, like the
// power state, so it cannot drift from the VM.
func (m *VirtualMachineResourceManager) GetVirtualMedia(ctx context.Context) (VirtualMediaInterface, error) {
	if m.virtualMedia == nil {
		return nil, fmt.Errorf("virtual media not initialized")
	}
	if err := m.syncVirtualMedia(ctx); err != nil {
		return nil, err
	}
	return m.virtualMedia, nil
}

// syncVirtualMedia: inserted when the CD-ROM has a DataVolume volume; the
// image is that DataVolume's HTTP source.
func (m *VirtualMachineResourceManager) syncVirtualMedia(ctx context.Context) error {
	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	// A VM without a CD-ROM disk has an empty drive, not an error.
	dvName, _, err := cdromDataVolume(vm)
	if err != nil || dvName == "" {
		m.virtualMedia.SetVirtualMedia("", false)
		return nil
	}
	imageURL := ""
	dv, err := m.cdiClient.CdiV1beta1().DataVolumes(m.namespace).Get(ctx, dvName, metav1.GetOptions{})
	switch {
	case err == nil:
		if dv.Spec.Source != nil && dv.Spec.Source.HTTP != nil {
			imageURL = dv.Spec.Source.HTTP.URL
		}
	case !apierrors.IsNotFound(err):
		return err
	}
	m.virtualMedia.SetVirtualMedia(imageURL, true)
	return nil
}

// cdromDataVolume returns the CD-ROM's DataVolume ("" if empty) and disk name.
func cdromDataVolume(vm *kubevirtv1.VirtualMachine) (dvName, diskName string, err error) {
	if vm.Spec.Template == nil {
		return "", "", fmt.Errorf("no template found")
	}
	cdromDisk, err := util.GetCdromDisk(vm.Spec.Template.Spec.Domain.Devices.Disks)
	if err != nil {
		return "", "", err
	}
	for _, v := range vm.Spec.Template.Spec.Volumes {
		if v.Name == cdromDisk.Name && v.DataVolume != nil {
			return v.DataVolume.Name, cdromDisk.Name, nil
		}
	}
	return "", cdromDisk.Name, nil
}

// deleteOwnDataVolume deletes the DataVolume name if kubevirtbmc created it
// for this VM; anything else is left alone. A missing one is fine.
func (m *VirtualMachineResourceManager) deleteOwnDataVolume(ctx context.Context, name string) error {
	dv, err := m.cdiClient.CdiV1beta1().DataVolumes(m.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !util.IsVirtualMediaFor(dv, m.name) {
		accesslog.Logger(ctx).Infof("detached DataVolume %s/%s from the CD-ROM; not deleting it: kubevirtbmc did not create it", m.namespace, name)
		return nil
	}
	return m.deleteDataVolume(ctx, name)
}

// deleteDataVolume ignores NotFound.
func (m *VirtualMachineResourceManager) deleteDataVolume(ctx context.Context, name string) error {
	err := m.cdiClient.CdiV1beta1().DataVolumes(m.namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (m *VirtualMachineResourceManager) GetSystemUUID(ctx context.Context) (string, error) {
	if m.systemUUID == "" {
		return "", fmt.Errorf("system UUID not initialized")
	}
	return m.systemUUID, nil
}

func (m *VirtualMachineResourceManager) GetSystemSerial(ctx context.Context) (string, error) {
	if m.systemSerial == "" {
		return "", fmt.Errorf("system serial not initialized")
	}
	return m.systemSerial, nil
}

// EjectMedia is idempotent: an empty drive or a missing DataVolume is not an
// error. It always detaches what the CD-ROM holds, but deletes a DataVolume
// only if kubevirtbmc created it for this VM (LabelVirtualMedia): media a
// user attached is left in place. A leftover kubevirtbmc DataVolume from an
// interrupted eject is removed.
func (m *VirtualMachineResourceManager) EjectMedia(ctx context.Context) error {
	if m.virtualMedia == nil {
		return fmt.Errorf("virtual media not initialized")
	}

	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return err
	}

	dvName, diskName, err := cdromDataVolume(vm)
	if err != nil {
		return err
	}

	if dvName != "" {
		vm.Spec.Template.Spec.Volumes = slices.DeleteFunc(vm.Spec.Template.Spec.Volumes, func(v kubevirtv1.Volume) bool {
			return v.Name == diskName
		})
		if _, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
			Update(ctx, vm, metav1.UpdateOptions{}); err != nil {
			return err
		}
		m.virtualMedia.SetVirtualMedia("", false)
		return m.deleteOwnDataVolume(ctx, dvName)
	}

	// Nothing attached: remove a leftover from an interrupted eject.
	m.virtualMedia.SetVirtualMedia("", false)
	return m.removeOrphanDataVolume(ctx, vm, false)
}

func (m *VirtualMachineResourceManager) InsertMedia(ctx context.Context, imageURL string) error {
	if m.virtualMedia == nil {
		return fmt.Errorf("virtual media not initialized")
	}

	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return err
	}

	attached, cdromDiskName, err := cdromDataVolume(vm)
	if err != nil {
		return err
	}

	// A leftover virtual media DataVolume would block the create below.
	if attached == "" {
		if err := m.removeOrphanDataVolume(ctx, vm, true); err != nil {
			return err
		}
	}

	vmCfg, err := m.vmConfigSource.Resolve(ctx)
	if err != nil {
		return fmt.Errorf("failed to resolve virtual media config: %w", err)
	}
	logrus.Debugf("resolved virtual media config: storageClass=%q volumeMode=%s sizeMarginPercent=%d insecureSkipVerify=%t caBundleConfigMap=%q",
		vmCfg.StorageClass, ptr.Deref(vmCfg.VolumeMode, ""), vmCfg.SizeMarginPercent, vmCfg.InsecureSkipVerify, vmCfg.CABundleConfigMap)

	// The agent sizes the image over its own HTTPS connection, so unlike CDI
	// (which resolves CertConfigMap server-side) it needs the CA bundle bytes.
	var caBundle []byte
	if vmCfg.CABundleConfigMap != "" {
		var cm corev1.ConfigMap
		if err := m.kubeClient.Get(ctx, types.NamespacedName{Namespace: m.namespace, Name: vmCfg.CABundleConfigMap}, &cm); err != nil {
			return fmt.Errorf("failed to get CA bundle ConfigMap %q: %w", vmCfg.CABundleConfigMap, err)
		}
		caBundle = []byte(cm.Data[util.CABundleConfigMapKey])
	}

	imageSize, err := util.GetRemoteFileSize(imageURL, vmCfg.InsecureSkipVerify, caBundle)
	if err != nil {
		return err
	}

	imageSize = util.WithImportMargin(imageSize, vmCfg.SizeMarginPercent)

	// Create DataVolume
	dv := util.ConstructDataVolume(util.DataVolumeOptions{
		Namespace:          m.namespace,
		Name:               m.name,
		VirtualMachine:     m.name,
		URL:                imageURL,
		Size:               imageSize,
		StorageClassName:   vmCfg.StorageClass,
		VolumeMode:         vmCfg.VolumeMode,
		InsecureSkipVerify: vmCfg.InsecureSkipVerify,
		CertConfigMap:      vmCfg.CABundleConfigMap,
	})
	_, err = m.cdiClient.CdiV1beta1().DataVolumes(m.namespace).Create(ctx, dv, metav1.CreateOptions{})
	if err != nil {
		return err
	}

	// Attach DataVolume to VirtualMachine
	volume := kubevirtv1.Volume{
		Name: cdromDiskName,
		VolumeSource: kubevirtv1.VolumeSource{
			DataVolume: &kubevirtv1.DataVolumeSource{
				Name:         dv.Name,
				Hotpluggable: true,
			},
		},
	}
	vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, volume)

	if _, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Update(ctx, vm, metav1.UpdateOptions{}); err != nil {
		return err
	}

	m.virtualMedia.SetVirtualMedia(imageURL, true)

	return nil
}

// removeOrphanDataVolume deletes the VM-named DataVolume if it is unused
// virtual media. forInsert waits for it to go, and errors if the name is
// taken by anything else.
func (m *VirtualMachineResourceManager) removeOrphanDataVolume(ctx context.Context, vm *kubevirtv1.VirtualMachine, forInsert bool) error {
	dvs := m.cdiClient.CdiV1beta1().DataVolumes(m.namespace)
	dv, err := dvs.Get(ctx, m.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !isOrphanVirtualMedia(vm, dv) {
		if forInsert {
			return fmt.Errorf("DataVolume %s/%s exists and is not unused kubevirtbmc virtual media (label %s=%s); cannot insert media under that name", m.namespace, m.name, util.LabelVirtualMedia, m.name)
		}
		return nil
	}
	accesslog.Logger(ctx).Warnf("deleting DataVolume %s/%s, virtual media left over from an earlier insert that the VM no longer uses", m.namespace, m.name)
	if err := m.deleteDataVolume(ctx, m.name); err != nil {
		return err
	}
	if !forInsert {
		return nil
	}
	return wait.PollUntilContextTimeout(ctx, time.Second, orphanDataVolumeTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := dvs.Get(ctx, m.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
}

// isOrphanVirtualMedia: kubevirtbmc created dv as virtual media for vm
// (LabelVirtualMedia), and vm neither uses, owns nor templates it. Only such a
// DataVolume is ever deleted outside an eject: VM disks are often named after
// the VM, and look like media (an HTTP source, bind-immediate).
func isOrphanVirtualMedia(vm *kubevirtv1.VirtualMachine, dv *cdiv1.DataVolume) bool {
	if !util.IsVirtualMediaFor(dv, vm.Name) {
		return false
	}
	if dv.Spec.Source == nil || dv.Spec.Source.HTTP == nil {
		return false
	}
	if _, ok := dv.Annotations[util.AnnStorageBindImmediateRequested]; !ok {
		return false
	}
	for _, ref := range dv.OwnerReferences {
		if ref.UID == vm.UID {
			return false
		}
	}
	for _, t := range vm.Spec.DataVolumeTemplates {
		if t.Name == dv.Name {
			return false
		}
	}
	if vm.Spec.Template != nil {
		for _, v := range vm.Spec.Template.Spec.Volumes {
			if (v.DataVolume != nil && v.DataVolume.Name == dv.Name) ||
				(v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == dv.Name) ||
				(v.Ephemeral != nil && v.Ephemeral.PersistentVolumeClaim != nil && v.Ephemeral.PersistentVolumeClaim.ClaimName == dv.Name) {
				return false
			}
		}
	}
	return true
}

// GetPowerStatus reports the IPMI §28.2 power bit: current system power,
// not readiness or a transitional Redfish state. Paused remains powered on;
// transitional and ambiguous VM states are resolved from the VMI.
func (m *VirtualMachineResourceManager) GetPowerStatus(ctx context.Context) (bool, error) {
	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}

	if alwaysPowerOn(vm) {
		return true, nil
	}

	switch vm.Status.PrintableStatus {
	case kubevirtv1.VirtualMachineStatusRunning,
		kubevirtv1.VirtualMachineStatusPaused,
		kubevirtv1.VirtualMachineStatusMigrating:
		return true, nil
	case kubevirtv1.VirtualMachineStatusStopped:
		// Always already returned above; only RerunOnFailure can still be
		// between two starts. Other strategies stay off without a VMI read.
		if rs, err := vm.RunStrategy(); err != nil || rs != kubevirtv1.RunStrategyRerunOnFailure {
			return false, nil
		}
		vmi, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
			Get(ctx, m.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return vmiRestartExpected(vm, vmi), nil
	}

	vmi, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	if isVMIPaused(vmi) {
		return true, nil
	}
	switch vmi.Status.Phase {
	case kubevirtv1.Running:
		return true, nil
	case kubevirtv1.VmPhaseUnset,
		kubevirtv1.Pending,
		kubevirtv1.Scheduling,
		kubevirtv1.Scheduled,
		kubevirtv1.WaitingForSync,
		kubevirtv1.Succeeded,
		kubevirtv1.Failed:
		return false, nil
	default:
		return false, fmt.Errorf("cannot determine VM power state from VMI phase %q", vmi.Status.Phase)
	}
}

// vmDesiresRunning reports whether the run strategy (Always/RerunOnFailure/
// Manual) intends the VM to be running.
func vmDesiresRunning(vm *kubevirtv1.VirtualMachine) bool {
	rs, err := vm.RunStrategy()
	if err != nil {
		return false
	}
	switch rs {
	case kubevirtv1.RunStrategyAlways,
		kubevirtv1.RunStrategyRerunOnFailure,
		kubevirtv1.RunStrategyManual:
		return true
	default:
		return false
	}
}

// hasPendingStartRequest reports whether a Start request is queued but not
// yet consumed by virt-controller.
func hasPendingStartRequest(requests []kubevirtv1.VirtualMachineStateChangeRequest) bool {
	for _, r := range requests {
		if r.Action == kubevirtv1.StartRequest {
			return true
		}
	}
	return false
}

// hasPendingStopRequest reports whether a Stop request is queued but not
// yet consumed by virt-controller.
func hasPendingStopRequest(requests []kubevirtv1.VirtualMachineStateChangeRequest) bool {
	for _, r := range requests {
		if r.Action == kubevirtv1.StopRequest {
			return true
		}
	}
	return false
}

func (m *VirtualMachineResourceManager) PowerOn(ctx context.Context) error {
	// Try-Then-Verify: call Start first, then check VM real state on
	// failure, avoiding dependency on KubeVirt error strings.
	err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Start(ctx, m.name, &kubevirtv1.StartOptions{})
	if err == nil {
		return nil
	}
	vm, getErr := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if getErr != nil {
		return fmt.Errorf("start failed: %w; verify state also failed: %v", err, getErr)
	}
	rs, rsErr := vm.RunStrategy()
	// KubeVirt rejects Start on a paused VM, so resume it instead, unless it is
	// being stopped: Stop sets Always and Once to Halted without a StopRequest.
	if !hasPendingStopRequest(vm.Status.StateChangeRequests) &&
		rsErr == nil && rs != kubevirtv1.RunStrategyHalted {
		vmi, vmiErr := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
			Get(ctx, m.name, metav1.GetOptions{})
		if vmiErr == nil && vmi.DeletionTimestamp == nil && !vmi.IsFinal() &&
			(isVMIPaused(vmi) || m.hasUnconfirmedPause(vmi)) {
			return m.Resume(ctx)
		}
	}
	// Genuinely running: Ready + run intent + no pending stop. The stop
	// check matters for Manual / RerunOnFailure, where Stop is queued via
	// StateChangeRequests and runStrategy stays set while the VMI stops.
	if vm.Status.Ready && vmDesiresRunning(vm) && !hasPendingStopRequest(vm.Status.StateChangeRequests) {
		return nil
	}
	// A queued StartRequest (KubeVirt: "stop/start already underway") means
	// the first power-on is still in flight — duplicate Start is idempotent.
	if hasPendingStartRequest(vm.Status.StateChangeRequests) &&
		!hasPendingStopRequest(vm.Status.StateChangeRequests) {
		return nil
	}
	// RunStrategyAlways: Stop flips the strategy to Halted before tearing
	// down the VMI, so a Start failure with Always means the VMI is starting.
	if rsErr == nil && rs == kubevirtv1.RunStrategyAlways {
		return nil
	}
	// Manual / RerunOnFailure: the StartRequest may already be consumed
	// while the VMI is still starting (Ready=false) — a non-final VMI means
	// power-on is underway. A final VMI is not: RerunOnFailure rejects
	// start-from-failed.
	if rsErr == nil &&
		(rs == kubevirtv1.RunStrategyManual || rs == kubevirtv1.RunStrategyRerunOnFailure) &&
		!hasPendingStopRequest(vm.Status.StateChangeRequests) {
		vmi, vmiErr := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
			Get(ctx, m.name, metav1.GetOptions{})
		if vmiErr == nil && !vmi.IsFinal() {
			return nil
		}
	}
	// Anything else is transitional — let the protocol layer retry.
	return &ErrRetryable{Err: err}
}

func (m *VirtualMachineResourceManager) PowerOff(ctx context.Context) error {
	err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Stop(ctx, m.name, &kubevirtv1.StopOptions{})
	if err == nil {
		return nil
	}
	vm, getErr := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if getErr != nil {
		return fmt.Errorf("stop failed: %w; verify state also failed: %v", err, getErr)
	}
	// Genuinely off: not Ready AND no pending start. runStrategy can't be
	// trusted here — for Manual / RerunOnFailure it stays set after Stop,
	// and the start check catches the inverse Start→Stop race.
	if !vm.Status.Ready && !hasPendingStartRequest(vm.Status.StateChangeRequests) {
		return nil
	}
	return &ErrRetryable{Err: err}
}

func (m *VirtualMachineResourceManager) ForcePowerOff(ctx context.Context) error {
	err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Stop(ctx, m.name, &kubevirtv1.StopOptions{GracePeriod: ptr.To[int64](0)})
	if err == nil {
		return nil
	}
	vm, getErr := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if getErr != nil {
		return fmt.Errorf("force stop failed: %w; verify state also failed: %v", err, getErr)
	}
	// Same idempotency check as PowerOff.
	if !vm.Status.Ready && !hasPendingStartRequest(vm.Status.StateChangeRequests) {
		return nil
	}
	return &ErrRetryable{Err: err}
}

func (m *VirtualMachineResourceManager) PowerCycle(ctx context.Context) error {
	return m.powerCycle(ctx, false)
}

func (m *VirtualMachineResourceManager) ForcePowerCycle(ctx context.Context) error {
	return m.powerCycle(ctx, true)
}

// powerCycle restarts whenever a non-final VMI exists; an absent or final VMI
// falls back to PowerOn. force sets GracePeriodSeconds=0.
//
// The path taken is recorded onto the access-log line rather than logged
// outright: the caller asked for a reset, so which KubeVirt verb served it only
// matters alongside the outcome of that request.
func (m *VirtualMachineResourceManager) powerCycle(ctx context.Context, force bool) error {
	opts := &kubevirtv1.RestartOptions{}
	if force {
		opts.GracePeriodSeconds = ptr.To[int64](0)
	}

	vmi, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err == nil && !vmi.IsFinal() {
		if vmi.Status.Phase != kubevirtv1.Running {
			accesslog.Record(ctx, logrus.Fields{
				"power_cycle": "restart",
				"vmi_phase":   vmi.Status.Phase,
			})
		}
		return m.restartOrVerify(ctx, opts)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	accesslog.Record(ctx, logrus.Fields{"power_cycle": "power_on"})
	return m.PowerOn(ctx)
}

// restartOrVerify issues Restart and, on failure, classifies the outcome via
// the same Try-Then-Verify pattern as PowerOn/PowerOff.
func (m *VirtualMachineResourceManager) restartOrVerify(ctx context.Context, opts *kubevirtv1.RestartOptions) error {
	err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Restart(ctx, m.name, opts)
	if err == nil {
		return nil
	}
	vm, getErr := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if getErr != nil {
		return fmt.Errorf("restart failed: %w; verify state also failed: %v", err, getErr)
	}
	scrs := vm.Status.StateChangeRequests
	// Full restart already queued — repeated PowerCycle is idempotent.
	if hasPendingStopRequest(scrs) && hasPendingStartRequest(scrs) {
		return nil
	}
	// Partial SCR (soft-off / start in flight) — wait and retry.
	if hasPendingStopRequest(scrs) || hasPendingStartRequest(scrs) {
		return &ErrRetryable{Err: err}
	}
	vmi, vmiErr := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if vmiErr == nil && !vmi.IsFinal() {
		return &ErrRetryable{Err: err}
	}
	// VMI gone between the initial VMI check and Restart: complete the cycle via PowerOn.
	accesslog.Record(ctx, logrus.Fields{"power_cycle": "power_on"})
	return m.PowerOn(ctx)
}

func (m *VirtualMachineResourceManager) Pause(ctx context.Context) error {
	return m.setPaused(ctx, "pause", true, func() error {
		return m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
			Pause(ctx, m.name, &kubevirtv1.PauseOptions{})
	})
}

func (m *VirtualMachineResourceManager) Resume(ctx context.Context) error {
	return m.setPaused(ctx, "resume", false, func() error {
		return m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
			Unpause(ctx, m.name, &kubevirtv1.UnpauseOptions{})
	})
}

// setPaused runs a pause or resume and waits for the VMI Paused condition to
// follow. KubeVirt updates it after responding and checks the next request
// against it, so an opposite request sent too early is rejected on the stale
// condition, which verifyPaused would take for success.
func (m *VirtualMachineResourceManager) setPaused(ctx context.Context, op string, want bool, request func() error) error {
	m.pauseMu.Lock()
	defer m.pauseMu.Unlock()

	if err := m.settlePause(ctx, want); err != nil {
		return &ErrRetryable{Err: fmt.Errorf("%s: previous request not confirmed: %w", op, err)}
	}
	if err := request(); err != nil {
		return m.verifyPaused(ctx, op, want, err)
	}
	vmiUID, err := m.waitForPaused(ctx, want, "")
	switch {
	case err == nil:
		m.unconfirmedPause = nil
		return nil
	case errors.Is(err, ErrNotRunning):
		return fmt.Errorf("%s failed: %w", op, err)
	default:
		m.unconfirmedPause = &pauseRequest{want: want, vmiUID: vmiUID, expires: time.Now().Add(unconfirmedPauseTTL)}
		return &ErrRetryable{Err: fmt.Errorf("%s not confirmed: %w", op, err)}
	}
}

// settlePause waits for an earlier unconfirmed request in the opposite
// direction, whose stale condition would otherwise be mistaken for want.
func (m *VirtualMachineResourceManager) settlePause(ctx context.Context, want bool) error {
	last := m.unconfirmedPause
	if last == nil || last.want == want {
		return nil
	}
	if time.Now().Before(last.expires) {
		_, err := m.waitForPaused(ctx, last.want, last.vmiUID)
		if err != nil && !errors.Is(err, ErrNotRunning) {
			return err
		}
	}
	m.unconfirmedPause = nil
	return nil
}

// hasUnconfirmedPause reports whether vmi may be paused although its condition
// does not say so yet.
func (m *VirtualMachineResourceManager) hasUnconfirmedPause(vmi *kubevirtv1.VirtualMachineInstance) bool {
	m.pauseMu.Lock()
	defer m.pauseMu.Unlock()
	last := m.unconfirmedPause
	return last != nil && last.want && time.Now().Before(last.expires) &&
		(last.vmiUID == "" || last.vmiUID == vmi.UID)
}

// waitForPaused polls until the VMI Paused condition equals want and returns
// the UID of the VMI it last saw. It returns ErrNotRunning once the VMI is
// gone, or replaced when vmiUID is set.
func (m *VirtualMachineResourceManager) waitForPaused(ctx context.Context, want bool, vmiUID types.UID) (types.UID, error) {
	seen := vmiUID
	var getErr error
	err := wait.PollUntilContextTimeout(ctx, pausePollInterval, pauseTimeout, true, func(ctx context.Context) (bool, error) {
		var vmi *kubevirtv1.VirtualMachineInstance
		vmi, getErr = m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
			Get(ctx, m.name, metav1.GetOptions{})
		if apierrors.IsNotFound(getErr) {
			return false, ErrNotRunning
		}
		if getErr != nil {
			return false, nil
		}
		if vmi.IsFinal() || (vmiUID != "" && vmi.UID != vmiUID) {
			return false, ErrNotRunning
		}
		seen = vmi.UID
		return isVMIPaused(vmi) == want, nil
	})
	if err != nil && !errors.Is(err, ErrNotRunning) {
		err = errors.Join(err, getErr)
	}
	return seen, err
}

// verifyPaused classifies a failed pause or resume. KubeVirt rejects both when
// the VMI is already in the requested state, which is success here.
func (m *VirtualMachineResourceManager) verifyPaused(ctx context.Context, op string, want bool, opErr error) error {
	vmi, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%s failed: %w; verify state also failed: %v", op, opErr, err)
	}
	if err != nil || vmi.IsFinal() {
		return m.classifyNotRunning(ctx, op, want, opErr)
	}
	if want && pauseBlockedByProbe(&vmi.Spec) {
		return fmt.Errorf("%s failed: %w: %w", op, ErrPauseUnsupported, opErr)
	}
	if vmi.DeletionTimestamp != nil || vmi.Status.Phase != kubevirtv1.Running {
		return &ErrRetryable{Err: opErr}
	}
	if isVMIPaused(vmi) == want {
		m.unconfirmedPause = nil
		return nil
	}
	return fmt.Errorf("%s failed: %w", op, opErr)
}

// classifyNotRunning tells a stopped VM from one that is starting but has no
// live VMI yet, e.g. while its DataVolumes are provisioned.
func (m *VirtualMachineResourceManager) classifyNotRunning(ctx context.Context, op string, want bool, opErr error) error {
	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("%s failed: %w; verify state also failed: %v", op, opErr, err)
	}
	if want && vm.Spec.Template != nil && pauseBlockedByProbe(&vm.Spec.Template.Spec) {
		return fmt.Errorf("%s failed: %w: %w", op, ErrPauseUnsupported, opErr)
	}
	powerState, err := m.getComputerSystemPowerState(vm, nil)
	if err != nil {
		return fmt.Errorf("%s failed: %w; verify state also failed: %v", op, opErr, err)
	}
	if hasPendingStartRequest(vm.Status.StateChangeRequests) ||
		powerState == server.RESOURCEPOWERSTATE_ON || powerState == server.RESOURCEPOWERSTATE_POWERING_ON {
		return &ErrRetryable{Err: opErr}
	}
	return fmt.Errorf("%s failed: %w: %w", op, ErrNotRunning, opErr)
}

// pauseBlockedByProbe mirrors the KubeVirt check that rejects pausing a VMI.
func pauseBlockedByProbe(spec *kubevirtv1.VirtualMachineInstanceSpec) bool {
	return spec.LivenessProbe != nil && spec.LivenessProbe.GuestAgentPing == nil
}

func isVMIPaused(vmi *kubevirtv1.VirtualMachineInstance) bool {
	for _, condition := range vmi.Status.Conditions {
		if condition.Type == kubevirtv1.VirtualMachineInstancePaused && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// GetBootFlags derives the current boot flags — boot device (lowest bootOrder),
// firmware type, and persistence mode — from the VM template spec and the boot
// override recorded in the state store.
func (m *VirtualMachineResourceManager) GetBootFlags(ctx context.Context) (*BootFlagsState, error) {
	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get VM for boot flags readback: %w", err)
	}
	if vm.Spec.Template == nil {
		return nil, fmt.Errorf("no template found")
	}
	disks := vm.Spec.Template.Spec.Domain.Devices.Disks
	ifaces := vm.Spec.Template.Spec.Domain.Devices.Interfaces
	if len(disks) == 0 && len(ifaces) == 0 {
		return nil, fmt.Errorf("no bootable devices found")
	}

	overrideActive := false
	mode := BootModePersistent
	override, err := m.GetBootOverride(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to check boot override status: %w", err)
	}
	if override != nil {
		overrideActive = true
		if override.Mode == bmcv1.BootOverrideModeOneshot {
			mode = BootModeOneshot
		}
	}

	bootDev, ok := findFirstBootDevice(disks, ifaces)
	if !ok {
		overrideActive = false
	}

	return &BootFlagsState{
		BootDevice:     bootDev,
		Mode:           mode,
		EFIBoot:        !currentFirmwareIsBios(vm),
		OverrideActive: overrideActive,
	}, nil
}

// findFirstBootDevice finds the device with the lowest bootOrder value and
// returns its boot device type (Pxe for interfaces, Hdd for regular disks,
// Cd for CDROM disks). Returns "", false when no bootOrder is set.
func findFirstBootDevice(disks []kubevirtv1.Disk, ifaces []kubevirtv1.Interface) (BootDevice, bool) {
	type candidate struct {
		bootOrder uint
		device    BootDevice
	}
	var first *candidate

	check := func(order *uint, device BootDevice) {
		if order == nil {
			return
		}
		if first == nil || *order < first.bootOrder {
			first = &candidate{bootOrder: *order, device: device}
		}
	}

	for i := range disks {
		isCDRom := disks[i].CDRom != nil
		dev := BootDeviceHdd
		if isCDRom {
			dev = BootDeviceCd
		}
		check(disks[i].BootOrder, dev)
	}
	for i := range ifaces {
		check(ifaces[i].BootOrder, BootDevicePxe)
	}

	if first == nil {
		return "", false
	}
	return first.device, true
}

func (m *VirtualMachineResourceManager) SetBootDevice(ctx context.Context, bootDevice BootDevice, opts *BootOptions) error {
	m.bootOverrides.mu.Lock()
	defer m.bootOverrides.mu.Unlock()

	// Default to persistent when no options provided.
	if opts == nil {
		opts = &BootOptions{Mode: BootModePersistent}
	}

	if opts.Mode == BootModeOneshot {
		if _, err := m.reconcileBootOverrideLocked(ctx); err != nil {
			return fmt.Errorf("failed to reconcile previous boot override: %w", err)
		}
	}

	// Fetch the VM only to discover device indices for patch paths.
	// The actual mutation is done via JSON Patch to avoid full-UPDATE races.
	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return err
	}

	if vm.Spec.Template == nil {
		return fmt.Errorf("no template found")
	}

	disks := vm.Spec.Template.Spec.Domain.Devices.Disks
	ifaces := vm.Spec.Template.Spec.Domain.Devices.Interfaces
	if len(disks) == 0 && len(ifaces) == 0 {
		return fmt.Errorf("no bootable devices found")
	}

	var currentVMIUID string
	if opts.Mode == BootModeOneshot {
		vmi, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
			Get(ctx, m.name, metav1.GetOptions{})
		switch {
		case err == nil:
			currentVMIUID = string(vmi.UID)
		case !apierrors.IsNotFound(err):
			return fmt.Errorf("failed to get VMI while setting boot override: %w", err)
		}
	}

	// Classify disks: CDROM vs regular (Disk, LUN, Floppy)
	var cdromIndices, regularDiskIndices []int
	for i, d := range disks {
		if d.CDRom != nil {
			cdromIndices = append(cdromIndices, i)
		} else {
			regularDiskIndices = append(regularDiskIndices, i)
		}
	}

	// Collect interface indices; no classification needed.
	ifaceIndices := make([]int, len(ifaces))
	for i := range ifaceIndices {
		ifaceIndices[i] = i
	}

	// Order device groups by boot device preference
	var ordered []deviceGroup
	switch bootDevice {
	case BootDevicePxe:
		if len(ifaces) == 0 {
			return fmt.Errorf("no interfaces found for PXE boot")
		}
		ordered = []deviceGroup{
			{"interface", "/spec/template/spec/domain/devices/interfaces", ifaceIndices},
			{"disk", "/spec/template/spec/domain/devices/disks", regularDiskIndices},
			{"disk", "/spec/template/spec/domain/devices/disks", cdromIndices},
		}
	case BootDeviceHdd:
		if len(regularDiskIndices) == 0 {
			return fmt.Errorf("no regular disks found for HDD boot")
		}
		ordered = []deviceGroup{
			{"disk", "/spec/template/spec/domain/devices/disks", regularDiskIndices},
			{"interface", "/spec/template/spec/domain/devices/interfaces", ifaceIndices},
			{"disk", "/spec/template/spec/domain/devices/disks", cdromIndices},
		}
	case BootDeviceCd:
		if len(cdromIndices) == 0 {
			return fmt.Errorf("no CD-ROM found for CD boot")
		}
		ordered = []deviceGroup{
			{"disk", "/spec/template/spec/domain/devices/disks", cdromIndices},
			{"disk", "/spec/template/spec/domain/devices/disks", regularDiskIndices},
			{"interface", "/spec/template/spec/domain/devices/interfaces", ifaceIndices},
		}
	default:
		return nil
	}

	patchOps := buildBootOrderPatch(ordered)

	// KubeVirt accepts template changes on running VMs and marks them
	// RestartRequired when needed.
	firmwareOverridden := false
	if opts.EFIBoot != nil {
		firmwarePatch := BuildFirmwarePatch(vm, *opts.EFIBoot)
		firmwareOverridden = len(firmwarePatch) > 0
		patchOps = append(patchOps, firmwarePatch...)
	}
	patchOps = guardVMUID(vm, patchOps)

	var patchData []byte
	if len(patchOps) > 0 {
		patchData, err = json.Marshal(patchOps)
		if err != nil {
			return fmt.Errorf("failed to marshal JSON patch: %w", err)
		}
	}

	previousOverride, err := m.GetBootOverride(ctx)
	if err != nil {
		return fmt.Errorf("failed to read existing boot override: %w", err)
	}

	stateChanged, err := m.handleBootOrderBackup(ctx, vm, disks, ifaces, opts, currentVMIUID, previousOverride, firmwareOverridden)
	if err != nil {
		return err
	}

	if len(patchData) > 0 {
		if _, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
			Patch(ctx, m.name, types.JSONPatchType, patchData, metav1.PatchOptions{}); err != nil {
			if stateChanged {
				if rollbackErr := m.restoreBootOverrideStateLocked(ctx, previousOverride); rollbackErr != nil {
					return fmt.Errorf("failed to patch VM boot devices: %w; failed to restore boot override state: %v", err, rollbackErr)
				}
			}
			return fmt.Errorf("failed to patch VM boot devices: %w", err)
		}
	}

	m.updateComputerSystemBootState(ctx, bootDevice, opts)
	m.notifyBootOverrideChanged()
	return nil
}

// handleBootOrderBackup saves state before the VM patch so failed persistence
// can never leave changed boot settings without their original backup.
func (m *VirtualMachineResourceManager) handleBootOrderBackup(
	ctx context.Context,
	vm *kubevirtv1.VirtualMachine,
	disks []kubevirtv1.Disk,
	ifaces []kubevirtv1.Interface,
	opts *BootOptions,
	currentVMIUID string,
	existing *bmcv1.BootOverrideStatus,
	firmwareOverridden bool,
) (bool, error) {
	switch opts.Mode {
	case BootModeOneshot:
		// Preserve an existing oneshot backup (issued before the VM
		// rebooted): the boot order captured on the first oneshot is the
		// state to restore. A persistent marker carries no boot order
		// data, so overwrite it with a fresh backup.
		if existing != nil && existing.Mode != bmcv1.BootOverrideModePersistent {
			return m.markFirmwareOverriddenLocked(ctx, existing, firmwareOverridden)
		}

		override := &bmcv1.BootOverrideStatus{
			Mode:               bmcv1.BootOverrideModeOneshot,
			VMUID:              string(vm.UID),
			BootOrders:         make(map[string]uint),
			FirmwareOverridden: firmwareOverridden,
		}

		// A VMI UID change after this backup means the oneshot was consumed.
		override.VMIUID = currentVMIUID

		// Recorded unconditionally: a later oneshot (before reboot) may be
		// the one that changes firmware, and the original value must
		// already be in the backup by then. Unset firmware is KubeVirt's
		// default (Legacy).
		override.OriginalFirmware = currentFirmwareType(vm)
		override.OriginalBootloader = captureBootloader(vm)

		// Zero value = device existed without a bootOrder, distinguishing
		// it from devices added after this backup was saved.
		for _, d := range disks {
			override.BootOrders[diskBackupKey(d)] = bootOrderValue(d.BootOrder)
		}
		for _, iface := range ifaces {
			override.BootOrders[interfaceBackupKey(iface)] = bootOrderValue(iface.BootOrder)
		}

		if err := m.saveBootOverrideLocked(ctx, override); err != nil {
			return false, fmt.Errorf("failed to save boot override: %w", err)
		}
		return true, nil
	case BootModePersistent:
		if err := m.saveBootOverrideLocked(ctx, &bmcv1.BootOverrideStatus{
			Mode:  bmcv1.BootOverrideModePersistent,
			VMUID: string(vm.UID),
		}); err != nil {
			return false, fmt.Errorf("failed to save persistent override marker: %w", err)
		}
		return true, nil
	}
	return false, nil
}

func (m *VirtualMachineResourceManager) markFirmwareOverriddenLocked(
	ctx context.Context,
	override *bmcv1.BootOverrideStatus,
	firmwareOverridden bool,
) (bool, error) {
	if !firmwareOverridden || override == nil ||
		override.Mode != bmcv1.BootOverrideModeOneshot || override.FirmwareOverridden {
		return false, nil
	}
	updated := override.DeepCopy()
	updated.FirmwareOverridden = true
	if err := m.saveBootOverrideLocked(ctx, updated); err != nil {
		return false, fmt.Errorf("failed to save boot override: %w", err)
	}
	return true, nil
}

// updateComputerSystemBootState updates the Redfish ComputerSystem model
// with the boot override mode and optional firmware mode.
func (m *VirtualMachineResourceManager) updateComputerSystemBootState(ctx context.Context, bootDevice BootDevice, opts *BootOptions) {
	if m.computerSystem == nil {
		accesslog.Logger(ctx).Warn("computer system not initialized")
		return
	}

	overrideMode := OverrideModeContinuous
	if opts.Mode == BootModeOneshot {
		overrideMode = OverrideModeOnce
	}
	m.computerSystem.SetBootOverride(bootDevice, overrideMode)

	if opts.EFIBoot != nil {
		if *opts.EFIBoot {
			m.computerSystem.SetFirmwareMode(FirmwareModeUEFI)
		} else {
			m.computerSystem.SetFirmwareMode(FirmwareModeLegacy)
		}
	}
}

func (m *VirtualMachineResourceManager) SetFirmwareMode(ctx context.Context, mode FirmwareMode) error {
	var efi bool
	switch mode {
	case FirmwareModeUEFI:
		efi = true
	case FirmwareModeLegacy:
		efi = false
	default:
		return fmt.Errorf("unsupported firmware mode: %s", mode)
	}

	m.bootOverrides.mu.Lock()
	defer m.bootOverrides.mu.Unlock()

	if _, err := m.reconcileBootOverrideLocked(ctx); err != nil {
		return fmt.Errorf("failed to reconcile previous boot override: %w", err)
	}

	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if vm.Spec.Template == nil {
		return fmt.Errorf("no template found")
	}

	patchOps := BuildFirmwarePatch(vm, efi)
	patchOps = guardVMUID(vm, patchOps)
	if len(patchOps) > 0 {
		patchData, err := json.Marshal(patchOps)
		if err != nil {
			return fmt.Errorf("failed to marshal JSON patch: %w", err)
		}

		previousOverride, err := m.GetBootOverride(ctx)
		if err != nil {
			return fmt.Errorf("failed to read existing boot override: %w", err)
		}
		stateChanged, err := m.markFirmwareOverriddenLocked(ctx, previousOverride, true)
		if err != nil {
			return err
		}

		if _, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
			Patch(ctx, m.name, types.JSONPatchType, patchData, metav1.PatchOptions{}); err != nil {
			if stateChanged {
				if rollbackErr := m.restoreBootOverrideStateLocked(ctx, previousOverride); rollbackErr != nil {
					return fmt.Errorf("failed to patch VM firmware mode: %w; failed to restore boot override state: %v", err, rollbackErr)
				}
			}
			return fmt.Errorf("failed to patch VM firmware mode: %w", err)
		}
	}

	if m.computerSystem == nil {
		accesslog.Logger(ctx).Warn("computer system not initialized")
		return nil
	}
	m.computerSystem.SetFirmwareMode(mode)
	return nil
}

// ClearBootOverrides cancels the current boot override. If a oneshot backup
// exists (the override hasn't been consumed yet), it restores the original boot
// order from the backup. It always clears the stored boot override and resets
// the ComputerSystem boot override state to Disabled.
//
// Note: if the override was persistent (no backup), device bootOrders are left
// as-is since there is no saved "original" state to restore to. The
// ComputerSystem override is still marked Disabled.
func (m *VirtualMachineResourceManager) ClearBootOverrides(ctx context.Context) error {
	m.bootOverrides.mu.Lock()
	defer m.bootOverrides.mu.Unlock()

	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return err
	}

	if vm.Spec.Template == nil {
		return fmt.Errorf("no template found")
	}

	// If a oneshot backup exists, restore the original boot order from it.
	override, err := m.GetBootOverride(ctx)
	if err != nil {
		return fmt.Errorf("failed to read boot override status: %w", err)
	}
	if override != nil && override.VMUID != "" && override.VMUID != string(vm.UID) {
		if err := m.clearBootOverrideLocked(ctx); err != nil {
			return fmt.Errorf("failed to clear boot override for a different VM: %w", err)
		}
		if m.computerSystem != nil {
			m.computerSystem.ClearBootOverride()
		}
		return nil
	}

	var patchOps []map[string]any
	if override != nil {
		patchOps = BuildBootOrderRestorePatch(vm, override)
	}
	patchOps = guardVMUID(vm, patchOps)

	if len(patchOps) > 0 {
		patchData, err := json.Marshal(patchOps)
		if err != nil {
			return fmt.Errorf("failed to marshal JSON patch: %w", err)
		}

		if _, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
			Patch(ctx, m.name, types.JSONPatchType, patchData, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("failed to restore VM boot order: %w", err)
		}
	}

	if err := m.clearBootOverrideLocked(ctx); err != nil {
		return fmt.Errorf("failed to clear boot override status: %w", err)
	}

	if m.computerSystem != nil {
		m.computerSystem.ClearBootOverride()
	}

	return nil
}

// ReconcileBootOverride restores a consumed oneshot and reports whether any
// override remains active. Managed and standalone agents use the same path;
// only their StateStore implementations differ.
func (m *VirtualMachineResourceManager) ReconcileBootOverride(ctx context.Context) (bool, error) {
	m.bootOverrides.mu.Lock()
	defer m.bootOverrides.mu.Unlock()

	return m.reconcileBootOverrideLocked(ctx)
}

func (m *VirtualMachineResourceManager) reconcileBootOverrideLocked(ctx context.Context) (bool, error) {
	override, err := m.GetBootOverride(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to read boot override state: %w", err)
	}
	if override == nil {
		return false, nil
	}

	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if err := m.clearBootOverrideLocked(ctx); err != nil {
			return false, fmt.Errorf("failed to clear stale boot override: %w", err)
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get VM for boot override reconcile: %w", err)
	}

	if override.VMUID == "" {
		// Pre-vmUID records are adopted by the VM that currently holds the name.
		override.VMUID = string(vm.UID)
		if err := m.saveBootOverrideLocked(ctx, override); err != nil {
			return true, fmt.Errorf("failed to adopt legacy boot override: %w", err)
		}
	} else if override.VMUID != string(vm.UID) {
		if err := m.clearBootOverrideLocked(ctx); err != nil {
			return false, fmt.Errorf("failed to clear boot override for replaced VM: %w", err)
		}
		return false, nil
	}
	if override.Mode != bmcv1.BootOverrideModeOneshot {
		return true, nil
	}

	vmi, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return true, fmt.Errorf("failed to get VMI for oneshot restore: %w", err)
	}
	if string(vmi.UID) == override.VMIUID {
		return true, nil
	}
	if vm.Spec.Template == nil {
		return true, fmt.Errorf("no template found")
	}

	patchOps := BuildBootOrderRestorePatch(vm, override)
	patchOps = guardVMUID(vm, patchOps)
	if len(patchOps) > 0 {
		patchData, err := json.Marshal(patchOps)
		if err != nil {
			return false, fmt.Errorf("failed to marshal boot order restore patch: %w", err)
		}
		if _, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
			Patch(ctx, m.name, types.JSONPatchType, patchData, metav1.PatchOptions{}); err != nil {
			return false, fmt.Errorf("failed to patch VM to restore boot order: %w", err)
		}
	}

	if err := m.clearBootOverrideLocked(ctx); err != nil {
		return true, fmt.Errorf("failed to clear boot override: %w", err)
	}
	return false, nil
}

// saveBootOverrideLocked persists the boot override while the coordinator
// mutex is held. The state store is the VirtualMachineBMC CR in managed mode
// and a local file in standalone mode.
// Read-modify-write with conflict retry REPLACES the whole bootOverride value —
// a merge patch would linger stale keys from a previous override (e.g.
// bootOrders surviving a oneshot→persistent overwrite).
func (m *VirtualMachineResourceManager) saveBootOverrideLocked(ctx context.Context, override *bmcv1.BootOverrideStatus) error {
	return m.store.SaveBootOverride(ctx, override)
}

func (m *VirtualMachineResourceManager) restoreBootOverrideStateLocked(ctx context.Context, override *bmcv1.BootOverrideStatus) error {
	if override == nil {
		return m.store.ClearBootOverride(ctx)
	}
	return m.store.SaveBootOverride(ctx, override)
}

// clearBootOverrideLocked removes state while the coordinator mutex is held.
func (m *VirtualMachineResourceManager) clearBootOverrideLocked(ctx context.Context) error {
	if err := m.store.ClearBootOverride(ctx); err != nil {
		return err
	}
	m.notifyBootOverrideChanged()
	return nil
}

func (m *VirtualMachineResourceManager) BootOverrideChanges() <-chan struct{} {
	return m.bootOverrides.changed
}

// WatchBootOverrideSources watches only this manager's VM and VMI. The VM
// watch catches deletion while no VMI exists; VMI events detect oneshot
// consumption.
func (m *VirtualMachineResourceManager) WatchBootOverrideSources(ctx context.Context) (watch.Interface, watch.Interface, error) {
	opts := metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", m.name).String(),
	}
	vmWatch, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).Watch(ctx, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to watch VM: %w", err)
	}
	vmiWatch, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).Watch(ctx, opts)
	if err != nil {
		vmWatch.Stop()
		return nil, nil, fmt.Errorf("failed to watch VMI: %w", err)
	}
	return vmWatch, vmiWatch, nil
}

func (m *VirtualMachineResourceManager) notifyBootOverrideChanged() {
	select {
	case m.bootOverrides.changed <- struct{}{}:
	default:
	}
}

// currentFirmwareType returns the VM firmware bootloader type (Legacy when
// firmware is unset, KubeVirt's default).
func currentFirmwareType(vm *kubevirtv1.VirtualMachine) bmcv1.FirmwareType {
	if currentFirmwareIsBios(vm) {
		return bmcv1.FirmwareTypeLegacy
	}
	return bmcv1.FirmwareTypeUEFI
}

// diskBackupKey / interfaceBackupKey build the BootOrders map keys. The class
// prefix follows the BMC device vocabulary (disk/cdrom/interface) rather than
// the KubeVirt list layout (where CDROMs live in the disks list); it also
// disambiguates same-named devices across the two lists.
func diskBackupKey(d kubevirtv1.Disk) string {
	if d.CDRom != nil {
		return "cdrom:" + d.Name
	}
	return "disk:" + d.Name
}

func interfaceBackupKey(iface kubevirtv1.Interface) string {
	return "interface:" + iface.Name
}

// currentFirmwareIsBios returns true if the VM currently uses Legacy BIOS,
// including KubeVirt's default BIOS when firmware is unset.
func currentFirmwareIsBios(vm *kubevirtv1.VirtualMachine) bool {
	if vm.Spec.Template == nil || vm.Spec.Template.Spec.Domain.Firmware == nil ||
		vm.Spec.Template.Spec.Domain.Firmware.Bootloader == nil {
		return true // KubeVirt default is BIOS
	}
	return vm.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI == nil
}

func captureBootloader(vm *kubevirtv1.VirtualMachine) *bmcv1.BootloaderBackup {
	backup := &bmcv1.BootloaderBackup{}
	if vm.Spec.Template == nil || vm.Spec.Template.Spec.Domain.Firmware == nil ||
		vm.Spec.Template.Spec.Domain.Firmware.Bootloader == nil {
		return backup
	}

	bootloader := vm.Spec.Template.Spec.Domain.Firmware.Bootloader
	if bootloader.BIOS != nil {
		backup.BIOS = &bmcv1.BIOSBootloaderBackup{UseSerial: bootloader.BIOS.UseSerial}
	}
	if bootloader.EFI != nil {
		backup.EFI = &bmcv1.EFIBootloaderBackup{
			SecureBoot: bootloader.EFI.SecureBoot,
			Persistent: bootloader.EFI.Persistent,
		}
	}
	return backup
}

func buildBootloaderRestorePatch(vm *kubevirtv1.VirtualMachine, backup *bmcv1.BootloaderBackup) []map[string]any {
	if reflect.DeepEqual(captureBootloader(vm), backup) {
		return nil
	}

	fwPath := "/spec/template/spec/domain/firmware"
	blPath := fwPath + "/bootloader"
	value := make(map[string]any)
	if backup.BIOS != nil {
		bios := make(map[string]any)
		if backup.BIOS.UseSerial != nil {
			bios["useSerial"] = *backup.BIOS.UseSerial
		}
		value["bios"] = bios
	}
	if backup.EFI != nil {
		efi := make(map[string]any)
		if backup.EFI.SecureBoot != nil {
			efi["secureBoot"] = *backup.EFI.SecureBoot
		}
		if backup.EFI.Persistent != nil {
			efi["persistent"] = *backup.EFI.Persistent
		}
		value["efi"] = efi
	}

	firmware := vm.Spec.Template.Spec.Domain.Firmware
	if len(value) == 0 {
		return []map[string]any{{"op": "remove", "path": blPath}}
	}
	if firmware == nil {
		return []map[string]any{{
			"op":   "add",
			"path": fwPath,
			"value": map[string]any{
				"bootloader": value,
			},
		}}
	}
	if firmware.Bootloader == nil {
		return []map[string]any{{"op": "add", "path": blPath, "value": value}}
	}
	return []map[string]any{{"op": "replace", "path": blPath, "value": value}}
}

// buildFirmwarePatch creates JSON Patch operations to switch the VM firmware
// bootloader between BIOS and EFI.
func BuildFirmwarePatch(vm *kubevirtv1.VirtualMachine, efi bool) []map[string]any {
	fwPath := "/spec/template/spec/domain/firmware"
	blPath := fwPath + "/bootloader"
	efiPath := blPath + "/efi"
	biosPath := blPath + "/bios"

	if vm.Spec.Template.Spec.Domain.Firmware == nil {
		return []map[string]any{
			{
				"op":   "add",
				"path": fwPath,
				"value": map[string]any{
					"bootloader": bootloaderValue(vm, efi),
				},
			},
		}
	}

	if vm.Spec.Template.Spec.Domain.Firmware.Bootloader == nil {
		return []map[string]any{
			{
				"op":    "add",
				"path":  blPath,
				"value": bootloaderValue(vm, efi),
			},
		}
	}

	bootloader := vm.Spec.Template.Spec.Domain.Firmware.Bootloader
	var ops []map[string]any
	if efi {
		if bootloader.EFI == nil {
			ops = append(ops, map[string]any{
				"op":    "add",
				"path":  efiPath,
				"value": efiValue(vm),
			})
		}
		if bootloader.BIOS != nil {
			ops = append(ops, map[string]any{
				"op":   "remove",
				"path": biosPath,
			})
		}
	} else {
		if bootloader.BIOS == nil {
			ops = append(ops, map[string]any{
				"op":    "add",
				"path":  biosPath,
				"value": map[string]any{},
			})
		}
		if bootloader.EFI != nil {
			ops = append(ops, map[string]any{
				"op":   "remove",
				"path": efiPath,
			})
		}
	}
	return ops
}

func bootloaderValue(vm *kubevirtv1.VirtualMachine, efi bool) map[string]any {
	if efi {
		return map[string]any{"efi": efiValue(vm)}
	}
	return map[string]any{"bios": map[string]any{}}
}

func efiValue(vm *kubevirtv1.VirtualMachine) map[string]any {
	return map[string]any{"secureBoot": smmEnabled(vm)}
}

func smmEnabled(vm *kubevirtv1.VirtualMachine) bool {
	if vm.Spec.Template == nil || vm.Spec.Template.Spec.Domain.Features == nil {
		return false
	}
	smm := vm.Spec.Template.Spec.Domain.Features.SMM
	return smm != nil && (smm.Enabled == nil || *smm.Enabled)
}

// deviceGroup represents a group of devices of the same type that share a
// common JSON Patch base path, used to order boot device priorities.
type deviceGroup struct {
	devType  string
	basePath string
	indices  []int
}

// buildBootOrderPatch creates JSON Patch operations that assign sequential
// bootOrder values (starting from 1) to every device index across the ordered
// groups. It uses "add" rather than "replace" because bootOrder may not exist
// yet on the target resource — JSON Patch "add" handles both creation and
// replacement.
func buildBootOrderPatch(ordered []deviceGroup) []map[string]any {
	patchOps := make([]map[string]any, 0)
	var order uint = 1
	for _, grp := range ordered {
		for _, idx := range grp.indices {
			op := map[string]any{
				"op":    "add",
				"path":  fmt.Sprintf("%s/%d/bootOrder", grp.basePath, idx),
				"value": order,
			}
			patchOps = append(patchOps, op)
			order++
		}
	}
	return patchOps
}

func guardVMUID(vm *kubevirtv1.VirtualMachine, patchOps []map[string]any) []map[string]any {
	if len(patchOps) == 0 || vm.UID == "" {
		return patchOps
	}
	return append([]map[string]any{{
		"op":    "test",
		"path":  "/metadata/uid",
		"value": string(vm.UID),
	}}, patchOps...)
}

// BuildBootOrderRestorePatch creates JSON Patch operations that restore boot
// order and firmware state from a BootOverrideStatus backup. Devices added
// after the backup are left untouched; if they occupy a saved bootOrder, the
// old device's conflicting bootOrder is cleared instead.
func BuildBootOrderRestorePatch(vm *kubevirtv1.VirtualMachine, backup *bmcv1.BootOverrideStatus) []map[string]any {
	var patchOps []map[string]any
	addedBootOrders := collectAddedDeviceBootOrders(vm, backup)

	for i, d := range vm.Spec.Template.Spec.Domain.Devices.Disks {
		key := diskBackupKey(d)
		savedOrder, savedDevice := savedBootOrder(backup, key)
		patchOps = append(patchOps, buildBootOrderRestoreOps(
			fmt.Sprintf("/spec/template/spec/domain/devices/disks/%d/bootOrder", i),
			d.BootOrder,
			savedOrder,
			savedDevice,
			addedBootOrders,
		)...)
	}

	for i, iface := range vm.Spec.Template.Spec.Domain.Devices.Interfaces {
		key := interfaceBackupKey(iface)
		savedOrder, savedDevice := savedBootOrder(backup, key)
		patchOps = append(patchOps, buildBootOrderRestoreOps(
			fmt.Sprintf("/spec/template/spec/domain/devices/interfaces/%d/bootOrder", i),
			iface.BootOrder,
			savedOrder,
			savedDevice,
			addedBootOrders,
		)...)
	}

	if backup.FirmwareOverridden && backup.OriginalBootloader != nil {
		patchOps = append(patchOps, buildBootloaderRestorePatch(vm, backup.OriginalBootloader)...)
	} else if backup.OriginalBootloader == nil && backup.OriginalFirmware != "" && currentFirmwareType(vm) != backup.OriginalFirmware {
		// Records without a full snapshot or a firmware override retain the
		// original type-only restore.
		patchOps = append(patchOps, BuildFirmwarePatch(vm, backup.OriginalFirmware == bmcv1.FirmwareTypeUEFI)...)
	}

	return patchOps
}

// bootOrderValue flattens a *uint bootOrder for storage in
// BootOverrideStatus.BootOrders: 0 means "device existed without a bootOrder"
// (bootOrder counts from 1, so 0 is an unambiguous sentinel).
func bootOrderValue(order *uint) uint {
	if order == nil {
		return 0
	}
	return *order
}

// savedBootOrder returns the bootOrder recorded for key in the backup, and
// whether the device existed at backup time. (nil, true) means "existed
// without a bootOrder" (stored as the 0 sentinel).
func savedBootOrder(backup *bmcv1.BootOverrideStatus, key string) (*uint, bool) {
	v, ok := backup.BootOrders[key]
	if !ok || v == 0 {
		return nil, ok
	}
	return util.Ptr(v), true
}

func collectAddedDeviceBootOrders(vm *kubevirtv1.VirtualMachine, backup *bmcv1.BootOverrideStatus) map[uint]bool {
	orders := make(map[uint]bool)
	for _, d := range vm.Spec.Template.Spec.Domain.Devices.Disks {
		if !hasSavedDevice(backup, diskBackupKey(d)) && d.BootOrder != nil {
			orders[*d.BootOrder] = true
		}
	}
	for _, iface := range vm.Spec.Template.Spec.Domain.Devices.Interfaces {
		if !hasSavedDevice(backup, interfaceBackupKey(iface)) && iface.BootOrder != nil {
			orders[*iface.BootOrder] = true
		}
	}
	return orders
}

func hasSavedDevice(backup *bmcv1.BootOverrideStatus, key string) bool {
	_, ok := backup.BootOrders[key]
	return ok
}

func buildBootOrderRestoreOps(path string, currentOrder, savedOrder *uint, savedDevice bool, addedBootOrders map[uint]bool) []map[string]any {
	if !savedDevice {
		return nil
	}
	if savedOrder == nil {
		if currentOrder == nil {
			return nil
		}
		return []map[string]any{{"op": "remove", "path": path}}
	}
	if addedBootOrders[*savedOrder] {
		if currentOrder == nil {
			return nil
		}
		return []map[string]any{{"op": "remove", "path": path}}
	}
	return []map[string]any{{
		"op":    "add",
		"path":  path,
		"value": *savedOrder,
	}}
}

// GetBootOverride reads the boot override from the state store.
// Returns nil (without error) when no override is recorded.
func (m *VirtualMachineResourceManager) GetBootOverride(ctx context.Context) (*bmcv1.BootOverrideStatus, error) {
	return m.store.GetBootOverride(ctx)
}
