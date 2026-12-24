/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1beta1

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition type constant.
const (
	ConditionReady                   = "ServiceReady"
	ConditionNotReady                = "ServiceNotReady"
	ConditionVirtualMachineAvailable = "VirtualMachineAvailable"
	ConditionSecretAvailable         = "SecretAvailable"
	ConditionNetworkAttached         = "NetworkAttached"
	VirtualMachineBMCNameLabel       = "kubevirt.io/virtualmachinebmc-name"
	VMNameLabel                      = "kubevirt.io/vm-name"
)

// AnnotationDataVolumeSizeMargin pads the inserted-media DataVolume's size by this many percent; absent/invalid defaults to 0.
const AnnotationDataVolumeSizeMargin = "bmc.kubevirt.io/datavolume-size-margin"

// VirtualMachineBMCSpec defines the desired state of VirtualMachineBMC.
type VirtualMachineBMCSpec struct {
	// BMC Service configuration
	// +optional
	Service *BMCServiceSpec `json:"service,omitempty"`

	// Reference to the Secret containing IPMI/Redfish credentials
	// +Required
	AuthSecretRef *corev1.LocalObjectReference `json:"authSecretRef"`

	// Reference to the VM to manage
	// +Required
	VirtualMachineRef *corev1.LocalObjectReference `json:"virtualMachineRef"`

	// IPMI configures the IPMI simulator.
	// +optional
	IPMI *IPMISpec `json:"ipmi,omitempty"`

	// Redfish configures Redfish-specific behavior.
	// +optional
	Redfish *RedfishSpec `json:"redfish,omitempty"`

	// NetworkRef is a NetworkAttachmentDefinition ("name" or "namespace/name")
	// attached to the virtBMC Pod as an extra Multus network. Changing it
	// restarts the virtBMC Pod.
	// +optional
	// +kubebuilder:validation:MaxLength=317
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?/)?[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	NetworkRef string `json:"networkRef,omitempty"`
}

// NetworkRefNamespacedName splits NetworkRef into namespace and name.
func (s VirtualMachineBMCSpec) NetworkRefNamespacedName(defaultNamespace string) (namespace, name string, ok bool) {
	if s.NetworkRef == "" {
		return "", "", false
	}
	if ns, n, found := strings.Cut(s.NetworkRef, "/"); found {
		return ns, n, true
	}
	return defaultNamespace, s.NetworkRef, true
}

// VirtualMediaStorageClassName returns the configured StorageClass for the DataVolume
// created on virtual media insert, or nil if unset at any level.
func (s VirtualMachineBMCSpec) VirtualMediaStorageClassName() *string {
	if s.Redfish == nil || s.Redfish.VirtualMedia == nil || s.Redfish.VirtualMedia.Storage == nil {
		return nil
	}
	return s.Redfish.VirtualMedia.Storage.StorageClassName
}

// VirtualMediaVolumeMode returns the configured volume mode for the DataVolume
// created on virtual media insert, or nil if unset at any level.
func (s VirtualMachineBMCSpec) VirtualMediaVolumeMode() *corev1.PersistentVolumeMode {
	if s.Redfish == nil || s.Redfish.VirtualMedia == nil || s.Redfish.VirtualMedia.Storage == nil {
		return nil
	}
	return s.Redfish.VirtualMedia.Storage.VolumeMode
}

// RedfishVirtualMediaTLS returns the configured TLS behavior for fetching virtual
// media images over https, or nil if unset at any level.
func (s VirtualMachineBMCSpec) RedfishVirtualMediaTLS() *VirtualMediaTLSSpec {
	if s.Redfish == nil || s.Redfish.VirtualMedia == nil {
		return nil
	}
	return s.Redfish.VirtualMedia.TLS
}

// RedfishSpec configures Redfish-specific behavior.
type RedfishSpec struct {
	// VirtualMedia configures the DataVolume created on virtual media insert and TLS behavior when
	// fetching virtual media images over https.
	// +optional
	VirtualMedia *VirtualMediaSpec `json:"virtualMedia,omitempty"`
}

// VirtualMediaSpec configures virtual media insertion.
type VirtualMediaSpec struct {
	// Storage configures the storage backing the DataVolume.
	// +optional
	Storage *VirtualMediaStorageSpec `json:"storage,omitempty"`

	// TLS configures TLS behavior when fetching virtual media images over https.
	// +optional
	TLS *VirtualMediaTLSSpec `json:"tls,omitempty"`
}

// VirtualMediaTLSSpec configures TLS behavior when fetching virtual media images over https.
type VirtualMediaTLSSpec struct {
	// InsecureSkipVerify disables TLS certificate verification when fetching a virtual media image over https.
	// +optional
	InsecureSkipVerify *bool `json:"insecureSkipVerify,omitempty"`

	// CABundleConfigMapRef references a ConfigMap, in the same namespace as the VirtualMachineBMC, containing a
	// CA bundle (key "ca.pem") trusted when fetching a virtual media image over https.
	// +optional
	CABundleConfigMapRef *corev1.LocalObjectReference `json:"caBundleConfigMapRef,omitempty"`
}

// VirtualMediaStorageSpec configures the DataVolume's storage.
type VirtualMediaStorageSpec struct {
	// StorageClassName is the StorageClass for the DataVolume created on virtual media insert; unset
	// falls back to the cluster default.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`

	// VolumeMode is the volume mode for the DataVolume created on virtual media insert; unset keeps
	// today's behavior (Filesystem, CDI's own default). Block requests a raw block device instead,
	// which has no filesystem overhead and so isn't subject to the StorageClass's CDI
	// filesystemOverhead setting — useful when that setting can't accommodate an exact-size image.
	// +optional
	// +kubebuilder:validation:Enum=Filesystem;Block
	VolumeMode *corev1.PersistentVolumeMode `json:"volumeMode,omitempty"`
}

// Service configuration for the BMC service.
type BMCServiceSpec struct {
	// Type of service
	// +kubebuilder:default=ClusterIP
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	Type corev1.ServiceType `json:"type,omitempty"`

	// Additional labels to apply to the service
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations to apply to the service
	Annotations map[string]string `json:"annotations,omitempty"`
}

// IPMISpec defines the IPMI-specific configuration.
type IPMISpec struct {
	// Enabled toggles the IPMI simulator.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// BootOverrideMode is the persistence mode of a boot override.
// +kubebuilder:validation:Enum=Oneshot;Persistent
type BootOverrideMode string

const (
	// BootOverrideModeOneshot boots from the override target once, then the
	// original boot state captured in the backup is restored.
	BootOverrideModeOneshot BootOverrideMode = "Oneshot"
	// BootOverrideModePersistent boots from the override target on every boot
	// until cleared. No backup data is recorded.
	BootOverrideModePersistent BootOverrideMode = "Persistent"
)

// FirmwareType identifies a VM firmware bootloader type. Values match the
// Redfish BootSourceOverrideMode vocabulary.
// +kubebuilder:validation:Enum=Legacy;UEFI
type FirmwareType string

const (
	// FirmwareTypeLegacy is legacy PC-compatible BIOS (also KubeVirt's default
	// when no firmware is configured).
	FirmwareTypeLegacy FirmwareType = "Legacy"
	// FirmwareTypeUEFI is UEFI.
	FirmwareTypeUEFI FirmwareType = "UEFI"
)

// BootloaderBackup captures the bootloader settings restored after a oneshot
// override. A non-nil empty value records an unset bootloader.
type BootloaderBackup struct {
	// +optional
	BIOS *BIOSBootloaderBackup `json:"bios,omitempty"`
	// +optional
	EFI *EFIBootloaderBackup `json:"efi,omitempty"`
}

// BIOSBootloaderBackup captures optional BIOS bootloader settings.
type BIOSBootloaderBackup struct {
	// +optional
	UseSerial *bool `json:"useSerial,omitempty"`
}

// EFIBootloaderBackup captures optional EFI bootloader settings.
type EFIBootloaderBackup struct {
	// +optional
	SecureBoot *bool `json:"secureBoot,omitempty"`
	// +optional
	Persistent *bool `json:"persistent,omitempty"`
}

// BootOverrideStatus records the currently active boot override driven through
// the BMC (IPMI Set System Boot Options / Redfish Boot). The virtbmc agent
// persists it either in this CR status or in a standalone state file and
// restores the captured boot state after a oneshot override is consumed.
type BootOverrideStatus struct {
	Mode BootOverrideMode `json:"mode"`

	// VMUID scopes this state to one VirtualMachine object so a deleted VM's
	// backup is never applied to a different VM recreated with the same name.
	// Records written before this field existed are adopted by stamping the
	// current VM UID, then reconciled normally.
	// +optional
	VMUID string `json:"vmUID,omitempty"`

	// VMIUID is the UID of the VMI generation current when a oneshot override
	// was issued. A UID change means the oneshot boot was consumed.
	// +optional
	VMIUID string `json:"vmiUID,omitempty"`

	// BootOrders captures every bootable device present when the oneshot was
	// issued, keyed "<class>:<name>" where class is "disk", "cdrom" or
	// "interface" (matching the BMC device vocabulary) and name is the
	// KubeVirt device name (devices.disks[].name / devices.interfaces[].name).
	// A zero value means the device existed but had no bootOrder (bootOrder
	// counts from 1), which distinguishes it from devices added after the
	// backup was taken.
	// +optional
	BootOrders map[string]uint `json:"bootOrders,omitempty"`

	// OriginalBootloader records the complete VM bootloader when the oneshot
	// backup was taken, including unset optional fields. It is restored only
	// when FirmwareOverridden is set.
	// +optional
	OriginalBootloader *BootloaderBackup `json:"originalBootloader,omitempty"`

	// FirmwareOverridden records whether any oneshot request applied a firmware
	// patch. Target-only overrides leave later firmware edits untouched.
	// +optional
	FirmwareOverridden bool `json:"firmwareOverridden,omitempty"`

	// OriginalFirmware records the VM firmware bootloader type when the
	// oneshot backup was taken. It is the restoration fallback for records
	// written before OriginalBootloader existed.
	// +optional
	OriginalFirmware FirmwareType `json:"originalFirmware,omitempty"`
}

// VirtualMachineBMCStatus defines the observed state of VirtualMachineBMC.
type VirtualMachineBMCStatus struct {
	// IP address assigned to the LoadBalancer Type BMC service
	LoadBalancerIP string `json:"loadBalancerIP,omitempty"`

	// IP address assigned to the ClusterIP Type BMC service
	ClusterIP string `json:"clusterIP,omitempty"`

	// List of current conditions (e.g., Ready)
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// BootOverride is the currently active boot override, nil when the system
	// boots per its normal boot order.
	// +optional
	BootOverride *BootOverrideStatus `json:"bootOverride,omitempty"`

	// Network is the attached spec.networkRef network, as reported by Multus.
	// +optional
	Network *NetworkStatus `json:"network,omitempty"`
}

// NetworkStatus describes the extra network attached to the virtBMC Pod.
type NetworkStatus struct {
	// Name is the NetworkAttachmentDefinition as "namespace/name".
	Name string `json:"name"`

	// Interface is the interface name inside the Pod.
	// +optional
	Interface string `json:"interface,omitempty"`

	// IPs assigned on this network.
	// +optional
	IPs []string `json:"ips,omitempty"`

	// MAC address of the interface.
	// +optional
	MAC string `json:"mac,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=vmbmc;vmbmcs
// +kubebuilder:printcolumn:name="VIRTUALMACHINE",type="string",JSONPath=`.spec.virtualMachineRef.name`
// +kubebuilder:printcolumn:name="SECRET",type="string",JSONPath=`.spec.authSecretRef.name`
// +kubebuilder:printcolumn:name="CLUSTERIP",type="string",JSONPath=`.status.clusterIP`
// +kubebuilder:printcolumn:name="SERVICEREADY",type="string",JSONPath=`.status.conditions[?(@.type=='ServiceReady')].status`
// +kubebuilder:printcolumn:name="NETWORK",type="string",JSONPath=`.spec.networkRef`,priority=1
// +kubebuilder:printcolumn:name="NETWORKIP",type="string",JSONPath=`.status.network.ips[0]`,priority=1

// VirtualMachineBMC is the Schema for the virtualmachinebmcs API
type VirtualMachineBMC struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VirtualMachineBMCSpec   `json:"spec,omitempty"`
	Status VirtualMachineBMCStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VirtualMachineBMCList contains a list of VirtualMachineBMC
type VirtualMachineBMCList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VirtualMachineBMC `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VirtualMachineBMC{}, &VirtualMachineBMCList{})
}
