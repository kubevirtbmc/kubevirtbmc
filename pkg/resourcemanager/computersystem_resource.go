package resourcemanager

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/util"
)

type ComputerSystemInterface interface {
	OdataInterface

	Id() string
	Clone() ComputerSystemInterface
	GetPowerState() server.ResourcePowerState
	SetPowerState(powerState server.ResourcePowerState)
	SetHardwareSummary(domain *kubevirtv1.DomainSpec)
	SetPauseUnsupported(bool)
	SetBootOverride(BootDevice, OverrideMode)
	SetFirmwareMode(FirmwareMode)
	ClearBootOverride()
}

var (
	overrideModeToRedfish = map[OverrideMode]server.ComputerSystemV1220BootSourceOverrideEnabled{
		OverrideModeDisabled:   server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_DISABLED,
		OverrideModeOnce:       server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_ONCE,
		OverrideModeContinuous: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_CONTINUOUS,
	}
	firmwareModeToRedfish = map[FirmwareMode]server.ComputerSystemV1220BootSourceOverrideMode{
		FirmwareModeLegacy: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_LEGACY,
		FirmwareModeUEFI:   server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
	}
)

// BootDeviceToRedfishTarget maps a BootDevice to the Redfish BootSource enum.
// An underivable device ("" when no device carries a bootOrder) renders as
// None: the DMTF schema marks the property omitempty, so mapping to the zero
// value would silently drop BootSourceOverrideTarget from the response
// instead of stating that no override target exists.
func BootDeviceToRedfishTarget(d BootDevice) server.ComputerSystemBootSource {
	if target, ok := bootSourceMap[d]; ok {
		return target
	}
	return server.COMPUTERSYSTEMBOOTSOURCE_NONE
}

// EFIBootToRedfishMode maps the EFI firmware flag to the Redfish override mode.
func EFIBootToRedfishMode(efi bool) server.ComputerSystemV1220BootSourceOverrideMode {
	if efi {
		return server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI
	}
	return server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_LEGACY
}

type ComputerSystemAdapter struct {
	computerSystem   *server.ComputerSystemV1220ComputerSystem
	pauseUnsupported bool
}

// NewComputerSystem builds the Redfish ComputerSystem from the VM identity:
// name is "<namespace>/<name>", uuid and serial are the SMBIOS values.
func NewComputerSystem(id, name, uuid, serial string, powerState server.ResourcePowerState) *ComputerSystemAdapter {
	generatedComputerSystem := &server.ComputerSystemV1220ComputerSystem{
		OdataContext: "/redfish/v1/$metadata#ComputerSystem.ComputerSystem",
		OdataId:      fmt.Sprintf("/redfish/v1/Systems/%s", id),
		OdataType:    "#ComputerSystem.v1_22_0.ComputerSystem",
		Description:  "Computer System",
		Name:         name,
		Id:           id,
		UUID:         uuid,
		AssetTag:     util.Ptr(""),
		IndicatorLED: server.COMPUTERSYSTEMV1220INDICATORLED_UNKNOWN,
		Manufacturer: util.Ptr("KubeVirt"),
		Model:        util.Ptr("KubeVirt"),
		PartNumber:   util.Ptr(""),
		SerialNumber: util.Ptr(serial),
		SKU:          util.Ptr(""),
		Status:       server.ResourceStatus{},
		SystemType:   server.COMPUTERSYSTEMV1220SYSTEMTYPE_VIRTUAL,
		Links:        server.ComputerSystemV1220Links{},
		PowerState:   powerState,
		Actions: server.ComputerSystemV1220Actions{
			ComputerSystemReset: server.ComputerSystemV1220Reset{
				Target: fmt.Sprintf("/redfish/v1/Systems/%s/Actions/ComputerSystem.Reset", id),
				Title:  "Reset",
			},
		},
		Boot: server.ComputerSystemV1220Boot{
			BootSourceOverrideEnabled: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_DISABLED,
			BootSourceOverrideMode:    server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_LEGACY,
			BootSourceOverrideTarget:  server.COMPUTERSYSTEMBOOTSOURCE_HDD,
		},
		OperatingSystem: server.OdataV4IdRef{
			OdataId: fmt.Sprintf("/redfish/v1/Systems/%s/OperatingSystem", id),
		},
		// The VirtualMedia service is provided by the manager: the spec
		// defines the collection only under /redfish/v1/Managers/{id}, and
		// per the ComputerSystem CSDL this link points at the collection
		// this system uses. A system-local .../VirtualMedia URI does not
		// exist in the spec and would dangle.
		VirtualMedia: server.OdataV4IdRef{
			OdataId: "/redfish/v1/Managers/BMC/VirtualMedia",
		},
		HostWatchdogTimer: server.ComputerSystemV1220WatchdogTimer{
			FunctionEnabled: util.Ptr(false),
		},
		MemorySummary: server.ComputerSystemV1220MemorySummary{
			Status: server.ResourceStatus{},
		},
		NetworkInterfaces: server.OdataV4IdRef{
			OdataId: fmt.Sprintf("/redfish/v1/Systems/%s/NetworkInterfaces", id),
		},
		ProcessorSummary: server.ComputerSystemV1220ProcessorSummary{
			Status: server.ResourceStatus{},
		},
		SimpleStorage: server.OdataV4IdRef{
			OdataId: fmt.Sprintf("/redfish/v1/Systems/%s/SimpleStorage", id),
		},
		Storage: server.OdataV4IdRef{
			OdataId: fmt.Sprintf("/redfish/v1/Systems/%s/Storage", id),
		},
	}

	return &ComputerSystemAdapter{computerSystem: generatedComputerSystem}
}

func (a *ComputerSystemAdapter) Id() string {
	return a.computerSystem.Id
}

func (a *ComputerSystemAdapter) Clone() ComputerSystemInterface {
	snapshot := *a.computerSystem
	return &ComputerSystemAdapter{computerSystem: &snapshot, pauseUnsupported: a.pauseUnsupported}
}

func (a *ComputerSystemAdapter) OdataId() string {
	return a.computerSystem.OdataId
}

func (a *ComputerSystemAdapter) Manage(resource OdataInterface) error {
	panic("implement me")
}

func (a *ComputerSystemAdapter) ManagedBy(resource OdataInterface) error {
	a.computerSystem.Links.ManagedBy = append(a.computerSystem.Links.ManagedBy, server.OdataV4IdRef{
		OdataId: resource.OdataId(),
	})

	return nil
}

func (a *ComputerSystemAdapter) ComputerSystem() *server.ComputerSystemV1220ComputerSystem {
	return a.computerSystem
}

func (a *ComputerSystemAdapter) GetPowerState() server.ResourcePowerState {
	return a.computerSystem.PowerState
}

func (a *ComputerSystemAdapter) SetPowerState(powerState server.ResourcePowerState) {
	a.computerSystem.PowerState = powerState
}

// PauseUnsupported reports whether KubeVirt refuses to pause this VM.
func (a *ComputerSystemAdapter) PauseUnsupported() bool {
	return a.pauseUnsupported
}

func (a *ComputerSystemAdapter) SetPauseUnsupported(unsupported bool) {
	a.pauseUnsupported = unsupported
}

func (a *ComputerSystemAdapter) SetHardwareSummary(domain *kubevirtv1.DomainSpec) {
	a.computerSystem.ProcessorSummary = processorSummary(domain)
	a.computerSystem.MemorySummary = memorySummary(domain)
}

func processorSummary(domain *kubevirtv1.DomainSpec) server.ComputerSystemV1220ProcessorSummary {
	summary := server.ComputerSystemV1220ProcessorSummary{Status: server.ResourceStatus{}}
	if domain == nil {
		return summary
	}

	sockets, cores, threads := uint32(1), uint32(1), uint32(1)
	cpu := domain.CPU
	if cpu != nil {
		if cpu.Sockets != 0 {
			sockets = cpu.Sockets
		}
		if cpu.Cores != 0 {
			cores = cpu.Cores
		}
		if cpu.Threads != 0 {
			threads = cpu.Threads
		}
	}

	// Match KubeVirt's runtime topology fallback: a wholly unset topology
	// derives sockets from CPU limits before requests.
	if cpu == nil || (cpu.Sockets == 0 && cpu.Cores == 0 && cpu.Threads == 0) {
		if limit, ok := domain.Resources.Limits[corev1.ResourceCPU]; ok {
			sockets = uint32(limit.Value())
		} else if request, ok := domain.Resources.Requests[corev1.ResourceCPU]; ok {
			sockets = uint32(request.Value())
		}
	}

	socketCount := int64(sockets)
	coreCount := socketCount * int64(cores)
	summary.Count = util.Ptr(socketCount)
	summary.CoreCount = util.Ptr(coreCount)
	summary.LogicalProcessorCount = util.Ptr(coreCount * int64(threads))
	summary.ThreadingEnabled = threads > 1
	if cpu != nil && cpu.Model != "" {
		summary.Model = util.Ptr(cpu.Model)
	}
	return summary
}

func memorySummary(domain *kubevirtv1.DomainSpec) server.ComputerSystemV1220MemorySummary {
	summary := server.ComputerSystemV1220MemorySummary{Status: server.ResourceStatus{}}
	if domain == nil {
		return summary
	}

	var quantity *k8sresource.Quantity
	switch {
	case domain.Memory != nil && domain.Memory.Guest != nil:
		quantity = domain.Memory.Guest
	case !domain.Resources.Requests.Memory().IsZero():
		quantity = domain.Resources.Requests.Memory()
	case !domain.Resources.Limits.Memory().IsZero():
		quantity = domain.Resources.Limits.Memory()
	case domain.Memory != nil && domain.Memory.Hugepages != nil:
		size, err := k8sresource.ParseQuantity(domain.Memory.Hugepages.PageSize)
		if err != nil {
			return summary
		}
		quantity = &size
	}
	if quantity != nil {
		summary.TotalSystemMemoryGiB = util.Ptr(float32(quantity.Value()) / (1 << 30))
	}
	return summary
}

func (a *ComputerSystemAdapter) SetBootOverride(device BootDevice, mode OverrideMode) {
	a.computerSystem.Boot.BootSourceOverrideTarget = bootSourceMap[device]
	a.computerSystem.Boot.BootSourceOverrideEnabled = overrideModeToRedfish[mode]
}

func (a *ComputerSystemAdapter) SetFirmwareMode(mode FirmwareMode) {
	a.computerSystem.Boot.BootSourceOverrideMode = firmwareModeToRedfish[mode]
}

func (a *ComputerSystemAdapter) ClearBootOverride() {
	a.computerSystem.Boot.BootSourceOverrideEnabled = server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_DISABLED
}
