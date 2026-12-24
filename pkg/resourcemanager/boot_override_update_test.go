package resourcemanager

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	kubevirtv1 "kubevirt.io/api/core/v1"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"

	bmcv1 "kubevirt.io/kubevirtbmc/api/bmc/v1beta1"
	"kubevirt.io/kubevirtbmc/pkg/builder"
	"kubevirt.io/kubevirtbmc/pkg/util"
)

// newBootOverrideFixture returns a VM whose disks are listed in a different
// order than they boot in.
func newBootOverrideFixture(override *bmcv1.BootOverrideStatus) (
	*VirtualMachineResourceManager, *kubevirtfake.Clientset, *failingStateStore,
) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("data", util.Ptr[uint](2)).
		WithDisk("system", util.Ptr[uint](1)).
		Build()
	vm.UID = types.UID("vm-uid")
	vmi := &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{
		Namespace: testNamespace,
		Name:      testVMName,
		UID:       types.UID("vmi-current"),
	}}
	virtClient := kubevirtfake.NewSimpleClientset(vm, vmi)
	store := &failingStateStore{override: override}
	return &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}, virtClient, store
}

func requireDiskBootOrders(t *testing.T, virtClient *kubevirtfake.Clientset, data, system uint) *kubevirtv1.VirtualMachine {
	t.Helper()
	vm, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	disks := vm.Spec.Template.Spec.Domain.Devices.Disks
	require.Equal(t, util.Ptr(data), disks[0].BootOrder)
	require.Equal(t, util.Ptr(system), disks[1].BootOrder)
	return vm
}

func activeOneshot() *bmcv1.BootOverrideStatus {
	return &bmcv1.BootOverrideStatus{
		Mode:             bmcv1.BootOverrideModeOneshot,
		VMUID:            "vm-uid",
		VMIUID:           "vmi-current",
		OriginalFirmware: bmcv1.FirmwareTypeLegacy,
		BootOrders:       map[string]uint{"disk:data": 1, "disk:system": 2},
	}
}

func TestVirtualMachineResourceManager_UpdateBootOverrideKeepsBootOrder(t *testing.T) {
	persistent := &bmcv1.BootOverrideStatus{Mode: bmcv1.BootOverrideModePersistent, VMUID: "vm-uid"}
	testCases := []struct {
		name         string
		override     *bmcv1.BootOverrideStatus
		opts         *BootOptions
		wantMode     bmcv1.BootOverrideMode
		wantFirmware bmcv1.FirmwareType
	}{
		{"once to continuous", activeOneshot(), &BootOptions{Mode: BootModePersistent},
			bmcv1.BootOverrideModePersistent, bmcv1.FirmwareTypeLegacy},
		{"once to continuous with firmware", activeOneshot(), &BootOptions{Mode: BootModePersistent, EFIBoot: util.Ptr(true)},
			bmcv1.BootOverrideModePersistent, bmcv1.FirmwareTypeUEFI},
		{"continuous to once", persistent, &BootOptions{Mode: BootModeOneshot},
			bmcv1.BootOverrideModeOneshot, bmcv1.FirmwareTypeLegacy},
		{"once with firmware and no active override", nil, &BootOptions{Mode: BootModeOneshot, EFIBoot: util.Ptr(true)},
			bmcv1.BootOverrideModeOneshot, bmcv1.FirmwareTypeUEFI},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vmrm, virtClient, store := newBootOverrideFixture(tc.override)

			require.NoError(t, vmrm.UpdateBootOverride(context.Background(), tc.opts))

			vm := requireDiskBootOrders(t, virtClient, 2, 1)
			require.Equal(t, tc.wantFirmware, currentFirmwareType(vm))
			require.Equal(t, tc.wantMode, store.override.Mode)
			if tc.wantMode == bmcv1.BootOverrideModeOneshot {
				require.Equal(t, "vmi-current", store.override.VMIUID)
				require.Equal(t, map[string]uint{"disk:data": 2, "disk:system": 1}, store.override.BootOrders)
				require.Equal(t, tc.opts.EFIBoot != nil, store.override.FirmwareOverridden)
			}
		})
	}
}

// A oneshot that was already consumed must be restored first. Otherwise its
// temporary boot order would become permanent.
func TestVirtualMachineResourceManager_UpdateBootOverrideRestoresConsumedOneshot(t *testing.T) {
	override := activeOneshot()
	override.VMIUID = "vmi-old"
	vmrm, virtClient, store := newBootOverrideFixture(override)

	require.NoError(t, vmrm.UpdateBootOverride(context.Background(), &BootOptions{Mode: BootModePersistent}))

	requireDiskBootOrders(t, virtClient, 1, 2)
	require.Equal(t, bmcv1.BootOverrideModePersistent, store.override.Mode)
}

func TestVirtualMachineResourceManager_UpdateBootOverrideRollsBackOnPatchFailure(t *testing.T) {
	override := activeOneshot()
	vmrm, virtClient, store := newBootOverrideFixture(override)
	patchErr := errors.New("patch failed")
	virtClient.PrependReactor("patch", "virtualmachines", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, patchErr
	})

	err := vmrm.UpdateBootOverride(context.Background(), &BootOptions{Mode: BootModePersistent, EFIBoot: util.Ptr(true)})

	require.ErrorIs(t, err, patchErr)
	require.Equal(t, activeOneshot(), store.override)
}

func TestVirtualMachineResourceManager_UpdateBootOverrideWithoutCurrentTarget(t *testing.T) {
	vmrm, _, store := newBootOverrideFixture(nil)
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithDisk("root", nil).Build()
	vmrm.virtClient = kubevirtfake.NewSimpleClientset(vm)

	err := vmrm.UpdateBootOverride(context.Background(), &BootOptions{Mode: BootModeOneshot, EFIBoot: util.Ptr(true)})

	require.ErrorContains(t, err, "current boot source override target is unavailable")
	require.Nil(t, store.override)
}
