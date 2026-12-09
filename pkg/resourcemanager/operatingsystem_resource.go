package resourcemanager

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/util"
)

func newOperatingSystem(info kubevirtv1.VirtualMachineInstanceGuestOSInfo) *server.OperatingSystemV101OperatingSystem {
	operatingSystem := &server.OperatingSystemV101OperatingSystem{
		OdataContext: "/redfish/v1/$metadata#OperatingSystem.OperatingSystem",
		OdataId:      fmt.Sprintf("/redfish/v1/Systems/%s/OperatingSystem", defaultComputerSystemId),
		OdataType:    "#OperatingSystem.v1_0_1.OperatingSystem",
		Name:         "Operating System",
		Id:           defaultComputerSystemId,
	}

	switch {
	case info.PrettyName != "":
		operatingSystem.Name = info.PrettyName
	case info.Name != "":
		operatingSystem.Name = info.Name
	}
	if info.KernelRelease != "" {
		operatingSystem.Kernel.Release = util.Ptr(info.KernelRelease)
	}
	if info.KernelVersion != "" {
		operatingSystem.Kernel.Version = util.Ptr(info.KernelVersion)
	}
	if info.Machine != "" {
		operatingSystem.Kernel.Machine = util.Ptr(info.Machine)
	}
	return operatingSystem
}

func (m *VirtualMachineResourceManager) GetOperatingSystem(ctx context.Context) (*server.OperatingSystemV101OperatingSystem, error) {
	vmi, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return newOperatingSystem(kubevirtv1.VirtualMachineInstanceGuestOSInfo{}), nil
	}
	if err != nil {
		return nil, err
	}
	return newOperatingSystem(vmi.Status.GuestOSInfo), nil
}
