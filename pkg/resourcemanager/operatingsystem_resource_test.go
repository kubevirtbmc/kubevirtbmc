package resourcemanager

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubevirtv1 "kubevirt.io/api/core/v1"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"
	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/util"
)

func TestVirtualMachineResourceManager_GetOperatingSystem(t *testing.T) {
	newVMI := func(info kubevirtv1.VirtualMachineInstanceGuestOSInfo) *kubevirtv1.VirtualMachineInstance {
		return &kubevirtv1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
			Status:     kubevirtv1.VirtualMachineInstanceStatus{GuestOSInfo: info},
		}
	}

	testCases := []struct {
		name           string
		vmi            *kubevirtv1.VirtualMachineInstance
		expectedName   string
		expectedKernel server.OperatingSystemV101Kernel
	}{
		{
			name: "guest agent reports complete OS information",
			vmi: newVMI(kubevirtv1.VirtualMachineInstanceGuestOSInfo{
				Name:          "fedora",
				PrettyName:    "Fedora Linux 41",
				KernelRelease: "6.11.0-0.rc5.43.fc41.x86_64",
				KernelVersion: "#1 SMP",
				Machine:       "x86_64",
				Version:       "41",
				VersionID:     "41",
				ID:            "fedora",
			}),
			expectedName: "Fedora Linux 41",
			expectedKernel: server.OperatingSystemV101Kernel{
				Release: util.Ptr("6.11.0-0.rc5.43.fc41.x86_64"),
				Version: util.Ptr("#1 SMP"),
				Machine: util.Ptr("x86_64"),
			},
		},
		{
			name:           "OS name is the fallback when pretty name is empty",
			vmi:            newVMI(kubevirtv1.VirtualMachineInstanceGuestOSInfo{Name: "fedora"}),
			expectedName:   "fedora",
			expectedKernel: server.OperatingSystemV101Kernel{},
		},
		{
			name:           "VMI without guest agent data keeps the base resource",
			vmi:            newVMI(kubevirtv1.VirtualMachineInstanceGuestOSInfo{}),
			expectedName:   "Operating System",
			expectedKernel: server.OperatingSystemV101Kernel{},
		},
		{
			name:           "missing VMI keeps the base resource",
			vmi:            nil,
			expectedName:   "Operating System",
			expectedKernel: server.OperatingSystemV101Kernel{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := []runtime.Object{}
			if tc.vmi != nil {
				objects = append(objects, tc.vmi)
			}
			vmrm := &VirtualMachineResourceManager{
				virtClient: kubevirtfake.NewSimpleClientset(objects...),
				namespace:  testNamespace,
				name:       testVMName,
			}

			got, err := vmrm.GetOperatingSystem(context.Background())
			require.NoError(t, err)
			require.Equal(t, "/redfish/v1/$metadata#OperatingSystem.OperatingSystem", got.OdataContext)
			require.Equal(t, "/redfish/v1/Systems/1/OperatingSystem", got.OdataId)
			require.Equal(t, "#OperatingSystem.v1_0_1.OperatingSystem", got.OdataType)
			require.Equal(t, "1", got.Id)
			require.Equal(t, tc.expectedName, got.Name)
			require.Equal(t, tc.expectedKernel, got.Kernel)
			require.Empty(t, got.Type)
			require.Nil(t, got.UptimeSeconds)
		})
	}
}

func TestVirtualMachineResourceManager_GetOperatingSystemVMIError(t *testing.T) {
	fakeVirtClient := kubevirtfake.NewSimpleClientset()
	injectGetError(t, fakeVirtClient, "virtualmachineinstances")
	vmrm := &VirtualMachineResourceManager{
		virtClient: fakeVirtClient,
		namespace:  testNamespace,
		name:       testVMName,
	}

	_, err := vmrm.GetOperatingSystem(context.Background())
	require.ErrorContains(t, err, "verify get failed")
}
