package resourcemanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// UpdateBootOverride changes the override duration, and optionally the
// firmware, while keeping the current boot order. SetBootDevice would rebuild
// the order and could swap devices of the same type.
func (m *VirtualMachineResourceManager) UpdateBootOverride(ctx context.Context, opts *BootOptions) error {
	m.bootOverrides.mu.Lock()
	defer m.bootOverrides.mu.Unlock()

	// Restore a consumed oneshot first, or its temporary boot order would be
	// kept as the current one.
	if _, err := m.reconcileBootOverrideLocked(ctx); err != nil {
		return fmt.Errorf("failed to reconcile previous boot override: %w", err)
	}

	vm, err := m.virtClient.KubevirtV1().VirtualMachines(m.namespace).
		Get(ctx, m.name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if vm.Spec.Template == nil {
		return errors.New("no template found")
	}

	disks := vm.Spec.Template.Spec.Domain.Devices.Disks
	ifaces := vm.Spec.Template.Spec.Domain.Devices.Interfaces
	bootDevice, ok := findFirstBootDevice(disks, ifaces)
	if !ok {
		return errors.New("current boot source override target is unavailable")
	}

	var currentVMIUID string
	if opts.Mode == BootModeOneshot {
		vmi, err := m.virtClient.KubevirtV1().VirtualMachineInstances(m.namespace).
			Get(ctx, m.name, metav1.GetOptions{})
		switch {
		case err == nil:
			currentVMIUID = string(vmi.UID)
		case !apierrors.IsNotFound(err):
			return fmt.Errorf("failed to get VMI while updating boot override: %w", err)
		}
	}

	var patchData []byte
	if opts.EFIBoot != nil {
		if patchOps := guardVMUID(vm, BuildFirmwarePatch(vm, *opts.EFIBoot)); len(patchOps) > 0 {
			patchData, err = json.Marshal(patchOps)
			if err != nil {
				return fmt.Errorf("failed to marshal JSON patch: %w", err)
			}
		}
	}

	previousOverride, err := m.GetBootOverride(ctx)
	if err != nil {
		return fmt.Errorf("failed to read existing boot override: %w", err)
	}
	stateChanged, err := m.handleBootOrderBackup(
		ctx, vm, disks, ifaces, opts, currentVMIUID, previousOverride, len(patchData) > 0)
	if err != nil {
		return err
	}

	if len(patchData) > 0 {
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

	m.updateComputerSystemBootState(ctx, bootDevice, opts)
	m.notifyBootOverrideChanged()
	return nil
}
