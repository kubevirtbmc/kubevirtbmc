package resourcemanager

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/util"
)

func TestNewComputerSystemReportsVMIdentity(t *testing.T) {
	name := "test-namespace/test-vm"
	uuid := "5d307ca9-b3ef-428c-8861-06e72d69f223"
	serial := "e4686d2c-6e8d-4335-b8fd-81bee22f4815"
	cs := NewComputerSystem("1", name, uuid, serial, server.RESOURCEPOWERSTATE_OFF).ComputerSystem()
	require.Equal(t, name, cs.Name)
	require.Equal(t, uuid, cs.UUID)
	require.NotNil(t, cs.SerialNumber)
	require.Equal(t, serial, *cs.SerialNumber)
}

func TestComputerSystemHardwareSummaryProcessor(t *testing.T) {
	testCases := []struct {
		name     string
		domain   *kubevirtv1.DomainSpec
		expected server.ComputerSystemV1220ProcessorSummary
	}{
		{
			name: "explicit topology and model",
			domain: &kubevirtv1.DomainSpec{CPU: &kubevirtv1.CPU{
				Sockets: 2,
				Cores:   3,
				Threads: 2,
				Model:   "host-passthrough",
			}},
			expected: server.ComputerSystemV1220ProcessorSummary{
				Status:                server.ResourceStatus{},
				Count:                 util.Ptr(int64(2)),
				CoreCount:             util.Ptr(int64(6)),
				LogicalProcessorCount: util.Ptr(int64(12)),
				ThreadingEnabled:      true,
				Model:                 util.Ptr("host-passthrough"),
			},
		},
		{
			name:   "partial topology uses one for omitted fields",
			domain: &kubevirtv1.DomainSpec{CPU: &kubevirtv1.CPU{Sockets: 2}},
			expected: server.ComputerSystemV1220ProcessorSummary{
				Status:                server.ResourceStatus{},
				Count:                 util.Ptr(int64(2)),
				CoreCount:             util.Ptr(int64(2)),
				LogicalProcessorCount: util.Ptr(int64(2)),
			},
		},
		{
			name:   "empty topology defaults to one processor",
			domain: &kubevirtv1.DomainSpec{},
			expected: server.ComputerSystemV1220ProcessorSummary{
				Status:                server.ResourceStatus{},
				Count:                 util.Ptr(int64(1)),
				CoreCount:             util.Ptr(int64(1)),
				LogicalProcessorCount: util.Ptr(int64(1)),
			},
		},
		{
			name: "empty topology uses CPU request as sockets",
			domain: &kubevirtv1.DomainSpec{Resources: kubevirtv1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: k8sresource.MustParse("3")},
			}},
			expected: server.ComputerSystemV1220ProcessorSummary{
				Status:                server.ResourceStatus{},
				Count:                 util.Ptr(int64(3)),
				CoreCount:             util.Ptr(int64(3)),
				LogicalProcessorCount: util.Ptr(int64(3)),
			},
		},
		{
			name: "empty topology prefers CPU limit over request",
			domain: &kubevirtv1.DomainSpec{Resources: kubevirtv1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: k8sresource.MustParse("3")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: k8sresource.MustParse("4")},
			}},
			expected: server.ComputerSystemV1220ProcessorSummary{
				Status:                server.ResourceStatus{},
				Count:                 util.Ptr(int64(4)),
				CoreCount:             util.Ptr(int64(4)),
				LogicalProcessorCount: util.Ptr(int64(4)),
			},
		},
		{
			name:     "unknown domain omits processor details",
			domain:   nil,
			expected: server.ComputerSystemV1220ProcessorSummary{Status: server.ResourceStatus{}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := NewComputerSystem("1", "test", "", "", server.RESOURCEPOWERSTATE_OFF)
			adapter.SetHardwareSummary(tc.domain)
			require.Equal(t, tc.expected, adapter.ComputerSystem().ProcessorSummary)
		})
	}
}

func TestComputerSystemHardwareSummaryMemory(t *testing.T) {
	testCases := []struct {
		name        string
		domain      *kubevirtv1.DomainSpec
		expectedGiB *float32
	}{
		{
			name: "guest memory takes precedence over requests",
			domain: &kubevirtv1.DomainSpec{
				Memory: &kubevirtv1.Memory{Guest: util.Ptr(k8sresource.MustParse("1536Mi"))},
				Resources: kubevirtv1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceMemory: k8sresource.MustParse("2Gi")},
				},
			},
			expectedGiB: util.Ptr(float32(1.5)),
		},
		{
			name: "memory request is the guest default",
			domain: &kubevirtv1.DomainSpec{Resources: kubevirtv1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: k8sresource.MustParse("2Gi")},
			}},
			expectedGiB: util.Ptr(float32(2)),
		},
		{
			name: "memory limit is the fallback after requests",
			domain: &kubevirtv1.DomainSpec{Resources: kubevirtv1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceMemory: k8sresource.MustParse("1G")},
			}},
			expectedGiB: util.Ptr(float32(0.9313226)),
		},
		{
			name: "zero memory request falls back to limit",
			domain: &kubevirtv1.DomainSpec{Resources: kubevirtv1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: k8sresource.MustParse("0")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: k8sresource.MustParse("2Gi")},
			}},
			expectedGiB: util.Ptr(float32(2)),
		},
		{
			name: "hugepage size is the final fallback",
			domain: &kubevirtv1.DomainSpec{Memory: &kubevirtv1.Memory{
				Hugepages: &kubevirtv1.Hugepages{PageSize: "2Gi"},
			}},
			expectedGiB: util.Ptr(float32(2)),
		},
		{
			name: "zero request and limit fall back to hugepages",
			domain: &kubevirtv1.DomainSpec{
				Memory: &kubevirtv1.Memory{Hugepages: &kubevirtv1.Hugepages{PageSize: "2Gi"}},
				Resources: kubevirtv1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceMemory: k8sresource.MustParse("0")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: k8sresource.MustParse("0")},
				},
			},
			expectedGiB: util.Ptr(float32(2)),
		},
		{
			name: "invalid hugepage size omits unknown memory",
			domain: &kubevirtv1.DomainSpec{Memory: &kubevirtv1.Memory{
				Hugepages: &kubevirtv1.Hugepages{PageSize: "invalid"},
			}},
			expectedGiB: nil,
		},
		{
			name:        "unknown domain omits memory size",
			domain:      nil,
			expectedGiB: nil,
		},
		{
			name:        "domain without memory configuration omits memory size",
			domain:      &kubevirtv1.DomainSpec{},
			expectedGiB: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := NewComputerSystem("1", "test", "", "", server.RESOURCEPOWERSTATE_OFF)
			adapter.SetHardwareSummary(tc.domain)
			actual := adapter.ComputerSystem().MemorySummary.TotalSystemMemoryGiB
			if tc.expectedGiB == nil {
				require.Nil(t, actual)
			} else {
				require.NotNil(t, actual)
				require.Equal(t, *tc.expectedGiB, *actual)
			}
		})
	}

	adapter := NewComputerSystem("1", "test", "", "", server.RESOURCEPOWERSTATE_OFF)
	adapter.SetHardwareSummary(&kubevirtv1.DomainSpec{
		Memory: &kubevirtv1.Memory{Guest: util.Ptr(k8sresource.MustParse("2Gi"))},
	})
	data, err := json.Marshal(adapter.ComputerSystem())
	require.NoError(t, err)
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &body))
	var memorySummary map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body["MemorySummary"], &memorySummary))
	require.JSONEq(t, "2", string(memorySummary["TotalSystemMemoryGiB"]))
	var memory map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body["Memory"], &memory))
	require.NotContains(t, memory, "TotalSystemMemoryGiB")
}

func TestBootDeviceToRedfishTarget(t *testing.T) {
	require.Equal(t, server.COMPUTERSYSTEMBOOTSOURCE_HDD, BootDeviceToRedfishTarget(BootDeviceHdd))
	require.Equal(t, server.COMPUTERSYSTEMBOOTSOURCE_PXE, BootDeviceToRedfishTarget(BootDevicePxe))
	require.Equal(t, server.COMPUTERSYSTEMBOOTSOURCE_CD, BootDeviceToRedfishTarget(BootDeviceCd))
	// "" (no device carries a bootOrder) must render as None, not the zero
	// value — the latter is omitempty-dropped from the JSON response.
	require.Equal(t, server.COMPUTERSYSTEMBOOTSOURCE_NONE, BootDeviceToRedfishTarget(""))
}
