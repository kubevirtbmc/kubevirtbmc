package resourcemanager

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdifake "kubevirt.io/client-go/containerizeddataimporter/fake"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/util"
)

func testDataVolume(name, capacity string, usePVC bool) *cdiv1.DataVolume {
	dv := &cdiv1.DataVolume{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name}}
	requests := corev1.ResourceList{corev1.ResourceStorage: k8sresource.MustParse(capacity)}
	if usePVC {
		dv.Spec.PVC = &corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{Requests: requests},
		}
	} else {
		dv.Spec.Storage = &cdiv1.StorageSpec{
			Resources: corev1.VolumeResourceRequirements{Requests: requests},
		}
	}
	return dv
}

func testBlockDataVolume(name, capacity string) *cdiv1.DataVolume {
	dv := testDataVolume(name, capacity, true)
	dv.Spec.PVC.VolumeMode = util.Ptr(corev1.PersistentVolumeBlock)
	return dv
}

func testStorageVM(
	disks []kubevirtv1.Disk,
	volumes []kubevirtv1.Volume,
	templates ...*cdiv1.DataVolume,
) *kubevirtv1.VirtualMachine {
	vm := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
		Spec: kubevirtv1.VirtualMachineSpec{
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				Spec: kubevirtv1.VirtualMachineInstanceSpec{
					Domain:  kubevirtv1.DomainSpec{Devices: kubevirtv1.Devices{Disks: disks}},
					Volumes: volumes,
				},
			},
		},
	}
	for _, template := range templates {
		vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, kubevirtv1.DataVolumeTemplateSpec{
			ObjectMeta: template.ObjectMeta,
			Spec:       template.Spec,
		})
	}
	return vm
}

func testStorageVMI(
	disks []kubevirtv1.Disk,
	volumes []kubevirtv1.Volume,
	statuses []kubevirtv1.VolumeStatus,
) *kubevirtv1.VirtualMachineInstance {
	return &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
		Spec: kubevirtv1.VirtualMachineInstanceSpec{
			Domain:  kubevirtv1.DomainSpec{Devices: kubevirtv1.Devices{Disks: disks}},
			Volumes: volumes,
		},
		Status: kubevirtv1.VirtualMachineInstanceStatus{VolumeStatus: statuses},
	}
}

func enabledDeviceStatus() server.ResourceStatus {
	return server.ResourceStatus{State: server.RESOURCESTATE_ENABLED}
}

func TestVirtualMachineResourceManager_GetSimpleStorage(t *testing.T) {
	testCases := []struct {
		name            string
		vm              *kubevirtv1.VirtualMachine
		dataVolumes     []runtime.Object
		expectedDevices []server.SimpleStorageV131Device
	}{
		{
			name: "projects disks in spec order with known capacities",
			vm: testStorageVM(
				[]kubevirtv1.Disk{
					{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}},
					{Name: "install-cd", DiskDevice: kubevirtv1.DiskDevice{CDRom: &kubevirtv1.CDRomTarget{}}},
					{Name: "lun", DiskDevice: kubevirtv1.DiskDevice{LUN: &kubevirtv1.LunTarget{}}},
					{Name: "usb", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{Bus: kubevirtv1.DiskBusUSB}}},
					{Name: "scratch", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}},
				},
				[]kubevirtv1.Volume{
					{Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}}},
					{Name: "lun", VolumeSource: kubevirtv1.VolumeSource{PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{}}},
					{Name: "scratch", VolumeSource: kubevirtv1.VolumeSource{EmptyDisk: &kubevirtv1.EmptyDiskSource{Capacity: k8sresource.MustParse("512Mi")}}},
				},
			),
			dataVolumes: []runtime.Object{testDataVolume("rootdisk", "10Gi", false)},
			expectedDevices: []server.SimpleStorageV131Device{
				{Name: "rootdisk", CapacityBytes: util.Ptr(int64(10737418240)), Status: enabledDeviceStatus()},
				{Name: "lun", Status: enabledDeviceStatus()},
				{Name: "usb"},
				{Name: "scratch", CapacityBytes: util.Ptr(int64(536870912)), Status: enabledDeviceStatus()},
			},
		},
		{
			name: "falls back to DataVolumeTemplate storage requests",
			vm: testStorageVM(
				[]kubevirtv1.Disk{{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}},
				[]kubevirtv1.Volume{{Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}}}},
				testDataVolume("rootdisk", "10Gi", false),
			),
			expectedDevices: []server.SimpleStorageV131Device{{Name: "rootdisk", CapacityBytes: util.Ptr(int64(10737418240))}},
		},
		{
			name: "omits DataVolumeTemplate PVC requests with filesystem volume mode",
			vm: testStorageVM(
				[]kubevirtv1.Disk{{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}},
				[]kubevirtv1.Volume{{Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}}}},
				testDataVolume("rootdisk", "7Gi", true),
			),
			expectedDevices: []server.SimpleStorageV131Device{{Name: "rootdisk"}},
		},
		{
			name: "reports DataVolumeTemplate PVC requests with block volume mode",
			vm: testStorageVM(
				[]kubevirtv1.Disk{{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}},
				[]kubevirtv1.Volume{{Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}}}},
				testBlockDataVolume("rootdisk", "7Gi"),
			),
			expectedDevices: []server.SimpleStorageV131Device{{Name: "rootdisk", CapacityBytes: util.Ptr(int64(7516192768))}},
		},
		{
			name: "missing DataVolume without a template omits capacity",
			vm: testStorageVM(
				[]kubevirtv1.Disk{{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}},
				[]kubevirtv1.Volume{{Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}}}},
			),
			expectedDevices: []server.SimpleStorageV131Device{{Name: "rootdisk"}},
		},
		{
			name:            "VM without disks returns an empty device list",
			vm:              testStorageVM(nil, nil),
			expectedDevices: []server.SimpleStorageV131Device{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vmrm := &VirtualMachineResourceManager{
				virtClient: kubevirtfake.NewSimpleClientset(tc.vm),
				cdiClient:  cdifake.NewSimpleClientset(tc.dataVolumes...),
				namespace:  testNamespace,
				name:       testVMName,
			}

			got, err := vmrm.GetSimpleStorage(context.Background())
			require.NoError(t, err)
			require.Equal(t, "/redfish/v1/$metadata#SimpleStorage.SimpleStorage", got.OdataContext)
			require.Equal(t, "/redfish/v1/Systems/1/SimpleStorage/1", got.OdataId)
			require.Equal(t, "#SimpleStorage.v1_3_1.SimpleStorage", got.OdataType)
			require.Equal(t, "1", got.Id)
			require.Equal(t, "Simple Storage", got.Name)
			require.Equal(t, tc.expectedDevices, got.Devices)
		})
	}
}

func TestVirtualMachineResourceManager_GetSimpleStorageUsesEffectiveVMIDevices(t *testing.T) {
	vm := testStorageVM(nil, nil)
	rootDisk := kubevirtv1.Disk{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}
	scratchDisk := kubevirtv1.Disk{Name: "scratch", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}
	volumes := []kubevirtv1.Volume{
		{Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}}},
		{Name: "scratch", VolumeSource: kubevirtv1.VolumeSource{EmptyDisk: &kubevirtv1.EmptyDiskSource{Capacity: k8sresource.MustParse("16Mi")}}},
	}
	vmi := testStorageVMI([]kubevirtv1.Disk{rootDisk, scratchDisk}, volumes, nil)
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm, vmi),
		cdiClient:  cdifake.NewSimpleClientset(testDataVolume("rootdisk", "10Gi", false)),
		namespace:  testNamespace,
		name:       testVMName,
	}

	got, err := vmrm.GetSimpleStorage(context.Background())
	require.NoError(t, err)
	require.Equal(t, []server.SimpleStorageV131Device{
		{Name: "rootdisk", CapacityBytes: util.Ptr(int64(10737418240)), Status: enabledDeviceStatus()},
		{Name: "scratch", CapacityBytes: util.Ptr(int64(16777216)), Status: enabledDeviceStatus()},
	}, got.Devices)
}

func TestVirtualMachineResourceManager_GetSimpleStorageAppliesVolumeDiskDefaults(t *testing.T) {
	vm := testStorageVM(nil, []kubevirtv1.Volume{
		{Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{ContainerDisk: &kubevirtv1.ContainerDiskSource{Image: "test/rootdisk"}}},
		{Name: "shared", VolumeSource: kubevirtv1.VolumeSource{EmptyDisk: &kubevirtv1.EmptyDiskSource{Capacity: k8sresource.MustParse("16Mi")}}},
	})
	vm.Spec.Template.Spec.Domain.Devices.Filesystems = []kubevirtv1.Filesystem{{Name: "shared"}}
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm),
		cdiClient:  cdifake.NewSimpleClientset(),
		namespace:  testNamespace,
		name:       testVMName,
	}

	got, err := vmrm.GetSimpleStorage(context.Background())
	require.NoError(t, err)
	require.Equal(t, []server.SimpleStorageV131Device{{Name: "rootdisk", Status: enabledDeviceStatus()}}, got.Devices)
}

func TestVirtualMachineResourceManager_GetSimpleStorageUsesExpandedBlockCapacity(t *testing.T) {
	disk := kubevirtv1.Disk{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}
	volumes := []kubevirtv1.Volume{{
		Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}},
	}}
	vm := testStorageVM([]kubevirtv1.Disk{disk}, volumes)
	vmi := testStorageVMI([]kubevirtv1.Disk{disk}, volumes, []kubevirtv1.VolumeStatus{{
		Name: "rootdisk",
		PersistentVolumeClaimInfo: &kubevirtv1.PersistentVolumeClaimInfo{
			VolumeMode: util.Ptr(corev1.PersistentVolumeBlock),
			Capacity:   corev1.ResourceList{corev1.ResourceStorage: k8sresource.MustParse("20Gi")},
		},
	}})
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm, vmi),
		cdiClient:  cdifake.NewSimpleClientset(testDataVolume("rootdisk", "10Gi", false)),
		namespace:  testNamespace,
		name:       testVMName,
	}

	got, err := vmrm.GetSimpleStorage(context.Background())
	require.NoError(t, err)
	require.Equal(t, []server.SimpleStorageV131Device{{Name: "rootdisk", CapacityBytes: util.Ptr(int64(21474836480)), Status: enabledDeviceStatus()}}, got.Devices)
}

func TestVirtualMachineResourceManager_GetSimpleStorageCapacityFallbacks(t *testing.T) {
	disk := kubevirtv1.Disk{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}
	volumes := []kubevirtv1.Volume{{
		Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}},
	}}
	testCases := []struct {
		name             string
		volumeMode       *corev1.PersistentVolumeMode
		statusCapacity   corev1.ResourceList
		expectedCapacity *int64
	}{
		{
			name:             "filesystem VMI capacity falls back to DataVolume request",
			volumeMode:       util.Ptr(corev1.PersistentVolumeFilesystem),
			statusCapacity:   corev1.ResourceList{corev1.ResourceStorage: k8sresource.MustParse("20Gi")},
			expectedCapacity: util.Ptr(int64(10737418240)),
		},
		{
			name:             "missing VMI capacity falls back to DataVolume request",
			volumeMode:       util.Ptr(corev1.PersistentVolumeBlock),
			statusCapacity:   corev1.ResourceList{},
			expectedCapacity: util.Ptr(int64(10737418240)),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vm := testStorageVM([]kubevirtv1.Disk{disk}, volumes)
			vmi := testStorageVMI([]kubevirtv1.Disk{disk}, volumes, []kubevirtv1.VolumeStatus{{
				Name: "rootdisk",
				PersistentVolumeClaimInfo: &kubevirtv1.PersistentVolumeClaimInfo{
					VolumeMode: tc.volumeMode,
					Capacity:   tc.statusCapacity,
				},
			}})
			vmrm := &VirtualMachineResourceManager{
				virtClient: kubevirtfake.NewSimpleClientset(vm, vmi),
				cdiClient:  cdifake.NewSimpleClientset(testDataVolume("rootdisk", "10Gi", false)),
				namespace:  testNamespace,
				name:       testVMName,
			}

			got, err := vmrm.GetSimpleStorage(context.Background())
			require.NoError(t, err)
			require.Equal(t, []server.SimpleStorageV131Device{{Name: "rootdisk", CapacityBytes: tc.expectedCapacity, Status: enabledDeviceStatus()}}, got.Devices)
		})
	}
}

func TestVirtualMachineResourceManager_GetSimpleStorageIgnoresFinalVMI(t *testing.T) {
	newDisk := kubevirtv1.Disk{Name: "new-disk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}
	oldDisk := kubevirtv1.Disk{Name: "old-disk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}
	newVolume := kubevirtv1.Volume{
		Name: "new-disk", VolumeSource: kubevirtv1.VolumeSource{EmptyDisk: &kubevirtv1.EmptyDiskSource{Capacity: k8sresource.MustParse("16Mi")}},
	}
	oldVolume := kubevirtv1.Volume{
		Name: "old-disk", VolumeSource: kubevirtv1.VolumeSource{EmptyDisk: &kubevirtv1.EmptyDiskSource{Capacity: k8sresource.MustParse("8Mi")}},
	}
	vm := testStorageVM([]kubevirtv1.Disk{newDisk}, []kubevirtv1.Volume{newVolume})
	vmi := testStorageVMI([]kubevirtv1.Disk{oldDisk}, []kubevirtv1.Volume{oldVolume}, nil)
	vmi.Status.Phase = kubevirtv1.Succeeded
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm, vmi),
		cdiClient:  cdifake.NewSimpleClientset(),
		namespace:  testNamespace,
		name:       testVMName,
	}

	got, err := vmrm.GetSimpleStorage(context.Background())
	require.NoError(t, err)
	require.Equal(t, []server.SimpleStorageV131Device{{Name: "new-disk", CapacityBytes: util.Ptr(int64(16777216)), Status: enabledDeviceStatus()}}, got.Devices)
}

func TestVirtualMachineResourceManager_GetSimpleStorageCapacityForImplicitDirectBlockPVC(t *testing.T) {
	volume := kubevirtv1.Volume{
		Name: "block", VolumeSource: kubevirtv1.VolumeSource{
			PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
		},
	}
	disk := kubevirtv1.Disk{Name: "block", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{Bus: kubevirtv1.DiskBusVirtio}}}
	vm := testStorageVM(nil, []kubevirtv1.Volume{volume})
	vmi := testStorageVMI([]kubevirtv1.Disk{disk}, []kubevirtv1.Volume{volume}, []kubevirtv1.VolumeStatus{{
		Name: "block",
		PersistentVolumeClaimInfo: &kubevirtv1.PersistentVolumeClaimInfo{
			VolumeMode: util.Ptr(corev1.PersistentVolumeBlock),
			Capacity:   corev1.ResourceList{corev1.ResourceStorage: k8sresource.MustParse("20Gi")},
		},
	}})
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm, vmi),
		cdiClient:  cdifake.NewSimpleClientset(),
		namespace:  testNamespace,
		name:       testVMName,
	}

	got, err := vmrm.GetSimpleStorage(context.Background())
	require.NoError(t, err)
	require.Equal(t, []server.SimpleStorageV131Device{{Name: "block", CapacityBytes: util.Ptr(int64(21474836480)), Status: enabledDeviceStatus()}}, got.Devices)
}

func TestVirtualMachineResourceManager_GetSimpleStorageUsesFinalCapacityForSameClaim(t *testing.T) {
	disk := kubevirtv1.Disk{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}
	volume := kubevirtv1.Volume{
		Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}},
	}
	vm := testStorageVM([]kubevirtv1.Disk{disk}, []kubevirtv1.Volume{volume})
	vmi := testStorageVMI([]kubevirtv1.Disk{disk}, []kubevirtv1.Volume{volume}, []kubevirtv1.VolumeStatus{{
		Name: "rootdisk",
		PersistentVolumeClaimInfo: &kubevirtv1.PersistentVolumeClaimInfo{
			ClaimName:  "rootdisk",
			VolumeMode: util.Ptr(corev1.PersistentVolumeBlock),
			Capacity:   corev1.ResourceList{corev1.ResourceStorage: k8sresource.MustParse("20Gi")},
		},
	}})
	vmi.Status.Phase = kubevirtv1.Succeeded
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm, vmi),
		cdiClient:  cdifake.NewSimpleClientset(testDataVolume("rootdisk", "10Gi", false)),
		namespace:  testNamespace,
		name:       testVMName,
	}

	got, err := vmrm.GetSimpleStorage(context.Background())
	require.NoError(t, err)
	require.Equal(t, []server.SimpleStorageV131Device{{Name: "rootdisk", CapacityBytes: util.Ptr(int64(21474836480)), Status: enabledDeviceStatus()}}, got.Devices)
}

func TestVirtualMachineResourceManager_GetSimpleStorageDoesNotUseFinalCapacityForReplacement(t *testing.T) {
	disk := kubevirtv1.Disk{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}
	oldVolume := kubevirtv1.Volume{
		Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "old-disk"}},
	}
	newVolume := kubevirtv1.Volume{
		Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "new-disk"}},
	}
	vm := testStorageVM([]kubevirtv1.Disk{disk}, []kubevirtv1.Volume{newVolume})
	vmi := testStorageVMI([]kubevirtv1.Disk{disk}, []kubevirtv1.Volume{oldVolume}, []kubevirtv1.VolumeStatus{{
		Name: "rootdisk",
		PersistentVolumeClaimInfo: &kubevirtv1.PersistentVolumeClaimInfo{
			ClaimName:  "old-disk",
			VolumeMode: util.Ptr(corev1.PersistentVolumeBlock),
			Capacity:   corev1.ResourceList{corev1.ResourceStorage: k8sresource.MustParse("20Gi")},
		},
	}})
	vmi.Status.Phase = kubevirtv1.Succeeded
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm, vmi),
		cdiClient:  cdifake.NewSimpleClientset(testDataVolume("new-disk", "5Gi", false)),
		namespace:  testNamespace,
		name:       testVMName,
	}

	got, err := vmrm.GetSimpleStorage(context.Background())
	require.NoError(t, err)
	require.Equal(t, []server.SimpleStorageV131Device{{Name: "rootdisk", CapacityBytes: util.Ptr(int64(5368709120)), Status: enabledDeviceStatus()}}, got.Devices)
}

func TestVirtualMachineResourceManager_GetSimpleStorageDeviceStates(t *testing.T) {
	disks := []kubevirtv1.Disk{
		{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}},
		{Name: "cdrom", DiskDevice: kubevirtv1.DiskDevice{CDRom: &kubevirtv1.CDRomTarget{}}},
		{Name: "missing", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}},
	}
	volumes := []kubevirtv1.Volume{
		{Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}}},
		{Name: "cdrom", VolumeSource: kubevirtv1.VolumeSource{EmptyDisk: &kubevirtv1.EmptyDiskSource{Capacity: k8sresource.MustParse("1Gi")}}},
		{Name: "missing", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "missing"}}},
	}
	vm := testStorageVM(disks, volumes)
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm),
		cdiClient:  cdifake.NewSimpleClientset(testDataVolume("rootdisk", "10Gi", false)),
		namespace:  testNamespace,
		name:       testVMName,
	}

	got, err := vmrm.GetSimpleStorage(context.Background())
	require.NoError(t, err)
	require.Equal(t, []server.SimpleStorageV131Device{
		{
			Name:          "rootdisk",
			CapacityBytes: util.Ptr(int64(10737418240)),
			Status:        enabledDeviceStatus(),
		},
		{Name: "missing"},
	}, got.Devices)
	for _, device := range got.Devices {
		require.NotEqual(t, "cdrom", device.Name)
	}
}

func TestVirtualMachineResourceManager_GetSimpleStorageDataVolumeError(t *testing.T) {
	vm := testStorageVM(
		[]kubevirtv1.Disk{{Name: "rootdisk", DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}}}},
		[]kubevirtv1.Volume{{Name: "rootdisk", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "rootdisk"}}}},
	)
	fakeCdiClient := cdifake.NewSimpleClientset()
	fakeCdiClient.PrependReactor("get", "datavolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("DataVolume get failed")
	})
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm),
		cdiClient:  fakeCdiClient,
		namespace:  testNamespace,
		name:       testVMName,
	}

	_, err := vmrm.GetSimpleStorage(context.Background())
	require.ErrorContains(t, err, "DataVolume get failed")
}
