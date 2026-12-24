package resourcemanager

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"
)

func TestVirtualMachineResourceManager_PauseResume(t *testing.T) {
	testCases := []struct {
		name          string
		resume        bool
		phase         kubevirtv1.VirtualMachineInstancePhase // empty = no VMI
		paused        bool
		opErr         string
		getErr        bool
		wantErr       string
		wantRetryable bool
	}{
		{name: "pause succeeds", phase: kubevirtv1.Running},
		{name: "resume succeeds", resume: true, phase: kubevirtv1.Running, paused: true},
		{name: "pause when already paused", phase: kubevirtv1.Running, paused: true, opErr: "already paused"},
		{name: "resume when not paused", resume: true, phase: kubevirtv1.Running, opErr: "not paused"},
		{name: "pause rejected while running", phase: kubevirtv1.Running, opErr: "has a liveness probe", wantErr: "has a liveness probe"},
		{name: "resume rejected while paused", resume: true, phase: kubevirtv1.Running, paused: true, opErr: "denied", wantErr: "denied"},
		{name: "pause while starting", phase: kubevirtv1.Scheduling, opErr: "not running", wantErr: "not running", wantRetryable: true},
		{name: "resume while starting", resume: true, phase: kubevirtv1.Scheduling, opErr: "not running", wantErr: "not running", wantRetryable: true},
		{name: "pause when stopped", opErr: "not found", wantErr: "VM is not running"},
		{name: "resume when stopped", resume: true, opErr: "not found", wantErr: "VM is not running"},
		{name: "resume when finished", resume: true, phase: kubevirtv1.Succeeded, opErr: "not running", wantErr: "VM is not running"},
		{name: "verify fails", phase: kubevirtv1.Running, opErr: "boom", getErr: true, wantErr: "verify state also failed"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := kubevirtfake.NewSimpleClientset()
			if tc.phase != "" {
				vmi := &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-vm"},
					Status:     kubevirtv1.VirtualMachineInstanceStatus{Phase: tc.phase},
				}
				if tc.paused {
					vmi.Status.Conditions = []kubevirtv1.VirtualMachineInstanceCondition{{
						Type: kubevirtv1.VirtualMachineInstancePaused, Status: corev1.ConditionTrue,
					}}
				}
				client = kubevirtfake.NewSimpleClientset(vmi)
			}
			m := &VirtualMachineResourceManager{namespace: "default", name: "test-vm", virtClient: client}
			subresource, op := "pause", m.Pause
			if tc.resume {
				subresource, op = "unpause", m.Resume
			}
			if tc.opErr != "" {
				client.PrependReactor("put", "virtualmachineinstances", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New(tc.opErr)
				})
			}
			if tc.getErr {
				injectGetError(t, client, "virtualmachineinstances")
			}

			err := op(context.Background())

			require.Equal(t, subresource, client.Actions()[0].GetSubresource())
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			require.Equal(t, tc.wantErr == ErrNotRunning.Error(), errors.Is(err, ErrNotRunning))
			var retryable *ErrRetryable
			require.Equal(t, tc.wantRetryable, errors.As(err, &retryable))
		})
	}
}

func TestVirtualMachineResourceManager_PowerOnPaused(t *testing.T) {
	testCases := []struct {
		name       string
		stopping   bool
		wantResume bool
	}{
		{name: "paused VM is resumed", wantResume: true},
		{name: "paused VM being stopped is not resumed", stopping: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vm := &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-vm"},
				Spec:       kubevirtv1.VirtualMachineSpec{RunStrategy: ptr.To(kubevirtv1.RunStrategyManual)},
			}
			if tc.stopping {
				vm.Status.StateChangeRequests = []kubevirtv1.VirtualMachineStateChangeRequest{{Action: kubevirtv1.StopRequest}}
			}
			vmi := &kubevirtv1.VirtualMachineInstance{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-vm"},
				Status: kubevirtv1.VirtualMachineInstanceStatus{
					Phase: kubevirtv1.Running,
					Conditions: []kubevirtv1.VirtualMachineInstanceCondition{{
						Type: kubevirtv1.VirtualMachineInstancePaused, Status: corev1.ConditionTrue,
					}},
				},
			}
			client := kubevirtfake.NewSimpleClientset(vm, vmi)
			client.PrependReactor("put", "virtualmachines", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("VM is already running")
			})
			m := &VirtualMachineResourceManager{namespace: "default", name: "test-vm", virtClient: client}

			err := m.PowerOn(context.Background())

			resumed := false
			for _, action := range client.Actions() {
				resumed = resumed || action.GetSubresource() == "unpause"
			}
			require.Equal(t, tc.wantResume, resumed)
			require.Equal(t, tc.wantResume, err == nil)
		})
	}
}
