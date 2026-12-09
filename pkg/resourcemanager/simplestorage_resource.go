package resourcemanager

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
)

const defaultSimpleStorageId = "1"

func dataVolumeCapacity(spec cdiv1.DataVolumeSpec) *int64 {
	var requests corev1.ResourceList
	switch {
	case spec.Storage != nil:
		requests = spec.Storage.Resources.Requests
	case spec.PVC != nil:
		if spec.PVC.VolumeMode == nil || *spec.PVC.VolumeMode == corev1.PersistentVolumeFilesystem {
			return nil
		}
		requests = spec.PVC.Resources.Requests
	default:
		return nil
	}
	quantity, ok := requests[corev1.ResourceStorage]
	if !ok {
		return nil
	}
	value := quantity.Value()
	return &value
}

func volumeClaimName(volume *kubevirtv1.Volume) string {
	if volume.DataVolume != nil {
		return volume.DataVolume.Name
	}
	if volume.PersistentVolumeClaim != nil {
		return volume.PersistentVolumeClaim.ClaimName
	}
	return ""
}

func (m *VirtualMachineResourceManager) volumeCapacity(
	ctx context.Context,
	vm *kubevirtv1.VirtualMachine,
	vmi *kubevirtv1.VirtualMachineInstance,
	volume *kubevirtv1.Volume,
) (*int64, bool, error) {
	if volume.EmptyDisk != nil {
		value := volume.EmptyDisk.Capacity.Value()
		return &value, true, nil
	}

	if vmi != nil {
		for _, status := range vmi.Status.VolumeStatus {
			if status.Name != volume.Name || status.PersistentVolumeClaimInfo == nil {
				continue
			}
			info := status.PersistentVolumeClaimInfo
			if vmi.IsFinal() && (info.ClaimName == "" || info.ClaimName != volumeClaimName(volume)) {
				continue
			}
			if info.VolumeMode == nil || *info.VolumeMode != corev1.PersistentVolumeBlock {
				continue
			}
			if quantity, ok := info.Capacity[corev1.ResourceStorage]; ok {
				value := quantity.Value()
				return &value, true, nil
			}
		}
	}

	if volume.DataVolume == nil {
		return nil, true, nil
	}

	name := volume.DataVolume.Name
	dv, err := m.cdiClient.CdiV1beta1().DataVolumes(m.namespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return dataVolumeCapacity(dv.Spec), true, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, false, err
	}
	for _, template := range vm.Spec.DataVolumeTemplates {
		if template.Name == name {
			return dataVolumeCapacity(template.Spec), false, nil
		}
	}
	return nil, false, nil
}

// setDefaultVolumeDisk mirrors KubeVirt's default: a volume without a disk or
// filesystem declaration is attached as a disk.
func setDefaultVolumeDisk(spec *kubevirtv1.VirtualMachineInstanceSpec) {
	diskAndFilesystemNames := make(map[string]struct{})
	for _, disk := range spec.Domain.Devices.Disks {
		diskAndFilesystemNames[disk.Name] = struct{}{}
	}
	for _, filesystem := range spec.Domain.Devices.Filesystems {
		diskAndFilesystemNames[filesystem.Name] = struct{}{}
	}
	for _, volume := range spec.Volumes {
		if _, found := diskAndFilesystemNames[volume.Name]; !found {
			spec.Domain.Devices.Disks = append(spec.Domain.Devices.Disks, kubevirtv1.Disk{Name: volume.Name})
		}
	}
}

func (m *VirtualMachineResourceManager) GetSimpleStorage(ctx context.Context) (*server.SimpleStorageV131SimpleStorage, error) {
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

	var spec *kubevirtv1.VirtualMachineInstanceSpec
	switch {
	case vmi != nil && !vmi.IsFinal():
		spec = &vmi.Spec
	case vm.Spec.Template != nil:
		specCopy := vm.Spec.Template.Spec.DeepCopy()
		setDefaultVolumeDisk(specCopy)
		spec = specCopy
	}

	devices := make([]server.SimpleStorageV131Device, 0)
	if spec != nil {
		volumes := make(map[string]kubevirtv1.Volume, len(spec.Volumes))
		for _, volume := range spec.Volumes {
			volumes[volume.Name] = volume
		}
		for _, disk := range spec.Domain.Devices.Disks {
			if disk.CDRom != nil {
				continue
			}
			device := server.SimpleStorageV131Device{Name: disk.Name}
			if volume, ok := volumes[disk.Name]; ok {
				capacity, available, err := m.volumeCapacity(ctx, vm, vmi, &volume)
				if err != nil {
					return nil, err
				}
				device.CapacityBytes = capacity
				if available {
					device.Status.State = server.RESOURCESTATE_ENABLED
				}
			}
			devices = append(devices, device)
		}
	}

	return &server.SimpleStorageV131SimpleStorage{
		OdataContext: "/redfish/v1/$metadata#SimpleStorage.SimpleStorage",
		OdataId:      fmt.Sprintf("/redfish/v1/Systems/%s/SimpleStorage/%s", defaultComputerSystemId, defaultSimpleStorageId),
		OdataType:    "#SimpleStorage.v1_3_1.SimpleStorage",
		Id:           defaultSimpleStorageId,
		Name:         "Simple Storage",
		Devices:      devices,
	}, nil
}
