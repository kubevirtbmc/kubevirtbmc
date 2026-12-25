package resourcemanager

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
		probe         *kubevirtv1.Probe
		deleting      bool
		vmStatus      kubevirtv1.VirtualMachinePrintableStatus
	}{
		{name: "pause succeeds", phase: kubevirtv1.Running, paused: true},
		{name: "resume succeeds", resume: true, phase: kubevirtv1.Running},
		{name: "pause not confirmed", phase: kubevirtv1.Running, wantErr: "pause not confirmed", wantRetryable: true},
		{name: "resume not confirmed", resume: true, phase: kubevirtv1.Running, paused: true, wantErr: "resume not confirmed", wantRetryable: true},
		{name: "VM finishes before pause is confirmed", phase: kubevirtv1.Succeeded, wantErr: "VM is not running"},
		{name: "pause when already paused", phase: kubevirtv1.Running, paused: true, opErr: "already paused"},
		{name: "resume when not paused", resume: true, phase: kubevirtv1.Running, opErr: "not paused"},
		{name: "pause rejected while running", phase: kubevirtv1.Running, opErr: "denied", wantErr: "denied"},
		{name: "pause with an unsupported liveness probe", phase: kubevirtv1.Running, probe: &kubevirtv1.Probe{}, opErr: "forbidden", wantErr: ErrPauseUnsupported.Error()},
		{name: "pause a stopped VM with an unsupported liveness probe", probe: &kubevirtv1.Probe{}, opErr: "not found", wantErr: ErrPauseUnsupported.Error()},
		{name: "pause denied with a guest agent probe", phase: kubevirtv1.Running, probe: &kubevirtv1.Probe{Handler: kubevirtv1.Handler{GuestAgentPing: &kubevirtv1.GuestAgentPing{}}}, opErr: "forbidden", wantErr: "forbidden"},
		{name: "resume ignores the liveness probe", resume: true, phase: kubevirtv1.Running, probe: &kubevirtv1.Probe{}, opErr: "not paused"},
		{name: "pause while being deleted", phase: kubevirtv1.Running, paused: true, deleting: true, opErr: "denied", wantErr: "denied", wantRetryable: true},
		{name: "pause while provisioning without a VMI", vmStatus: kubevirtv1.VirtualMachineStatusStarting, opErr: "not found", wantErr: "not found", wantRetryable: true},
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
			vm := &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-vm"},
				Spec: kubevirtv1.VirtualMachineSpec{
					RunStrategy: ptr.To(kubevirtv1.RunStrategyManual),
					Template:    &kubevirtv1.VirtualMachineInstanceTemplateSpec{Spec: kubevirtv1.VirtualMachineInstanceSpec{LivenessProbe: tc.probe}},
				},
				Status: kubevirtv1.VirtualMachineStatus{PrintableStatus: tc.vmStatus},
			}
			client := kubevirtfake.NewSimpleClientset(vm)
			if tc.phase != "" {
				vmi := &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-vm"},
					Spec:       kubevirtv1.VirtualMachineInstanceSpec{LivenessProbe: tc.probe},
					Status:     kubevirtv1.VirtualMachineInstanceStatus{Phase: tc.phase},
				}
				if tc.deleting {
					vmi.DeletionTimestamp = ptr.To(metav1.Now())
				}
				if tc.paused {
					vmi.Status.Conditions = []kubevirtv1.VirtualMachineInstanceCondition{{
						Type: kubevirtv1.VirtualMachineInstancePaused, Status: corev1.ConditionTrue,
					}}
				}
				client = kubevirtfake.NewSimpleClientset(vm, vmi)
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

			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			err := op(ctx)

			require.Equal(t, subresource, client.Actions()[0].GetSubresource())
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			require.Equal(t, tc.wantErr == ErrNotRunning.Error(), errors.Is(err, ErrNotRunning))
			require.Equal(t, tc.wantErr == ErrPauseUnsupported.Error(), errors.Is(err, ErrPauseUnsupported))
			var retryable *ErrRetryable
			require.Equal(t, tc.wantRetryable, errors.As(err, &retryable))
		})
	}
}

func TestVirtualMachineResourceManager_PowerOnPaused(t *testing.T) {
	testCases := []struct {
		name        string
		runStrategy kubevirtv1.VirtualMachineRunStrategy
		stopping    bool
		wantResume  bool
	}{
		{name: "paused VM is resumed", runStrategy: kubevirtv1.RunStrategyManual, wantResume: true},
		{name: "paused Always VM is resumed", runStrategy: kubevirtv1.RunStrategyAlways, wantResume: true},
		{name: "paused Once VM is resumed", runStrategy: kubevirtv1.RunStrategyOnce, wantResume: true},
		{name: "queued stop is not resumed", runStrategy: kubevirtv1.RunStrategyManual, stopping: true},
		// Stop turns both Always and Once into Halted.
		{name: "stopped Always or Once VM is not resumed", runStrategy: kubevirtv1.RunStrategyHalted},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vm := &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-vm"},
				Spec:       kubevirtv1.VirtualMachineSpec{RunStrategy: ptr.To(tc.runStrategy)},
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
			client.PrependReactor("put", "virtualmachineinstances", func(k8stesting.Action) (bool, runtime.Object, error) {
				vmi.Status.Conditions = nil
				return true, nil, client.Tracker().Update(kubevirtv1.SchemeGroupVersion.WithResource("virtualmachineinstances"), vmi, "default")
			})
			m := &VirtualMachineResourceManager{namespace: "default", name: "test-vm", virtClient: client}

			err := m.PowerOn(context.Background())

			resumed := false
			for _, action := range client.Actions() {
				resumed = resumed || action.GetSubresource() == "unpause"
			}
			require.Equal(t, tc.wantResume, resumed)
			if tc.wantResume {
				require.NoError(t, err)
				return
			}
			var retryable *ErrRetryable
			require.ErrorAs(t, err, &retryable)
		})
	}
}

// KubeVirt answers pause and unpause before it updates the Paused condition,
// and validates the next request against that condition.
func TestVirtualMachineResourceManager_PauseResumeBackToBack(t *testing.T) {
	for _, startPaused := range []bool{false, true} {
		t.Run(fmt.Sprintf("startPaused=%t", startPaused), func(t *testing.T) {
			guestPaused, reported, staleReads := startPaused, startPaused, 0
			client := kubevirtfake.NewSimpleClientset()
			client.PrependReactor("get", "virtualmachineinstances", func(k8stesting.Action) (bool, runtime.Object, error) {
				if staleReads > 0 {
					staleReads--
				} else {
					reported = guestPaused
				}
				vmi := &kubevirtv1.VirtualMachineInstance{Status: kubevirtv1.VirtualMachineInstanceStatus{Phase: kubevirtv1.Running}}
				if reported {
					vmi.Status.Conditions = []kubevirtv1.VirtualMachineInstanceCondition{{
						Type: kubevirtv1.VirtualMachineInstancePaused, Status: corev1.ConditionTrue,
					}}
				}
				return true, vmi, nil
			})
			client.PrependReactor("put", "virtualmachineinstances", func(action k8stesting.Action) (bool, runtime.Object, error) {
				pause := action.GetSubresource() == "pause"
				if reported == pause {
					return true, nil, apierrors.NewConflict(kubevirtv1.Resource("virtualmachineinstances"), "test-vm", errors.New("already in that state"))
				}
				guestPaused, staleReads = pause, 2
				return true, nil, nil
			})
			m := &VirtualMachineResourceManager{namespace: "default", name: "test-vm", virtClient: client}
			first, second := m.Pause, m.Resume
			if startPaused {
				first, second = second, first
			}

			require.NoError(t, first(context.Background()))
			require.NoError(t, second(context.Background()))
			require.Equal(t, startPaused, guestPaused)
		})
	}
}

// A request KubeVirt accepted but did not confirm in time must not let the
// opposite request succeed on the stale condition.
func TestVirtualMachineResourceManager_UnconfirmedPause(t *testing.T) {
	const vmiUID = types.UID("first")
	testCases := []struct {
		name       string
		powerOn    bool
		confirmed  bool // KubeVirt reports the pause before the second request
		restarted  bool // the VMI is replaced before the second request
		expired    bool
		wantResume bool
		wantErr    bool
	}{
		{name: "resume before the pause is confirmed", wantErr: true},
		{name: "resume once the pause is confirmed", confirmed: true, wantResume: true},
		{name: "power on before the pause is confirmed", powerOn: true, wantErr: true},
		{name: "power on once the pause is confirmed", powerOn: true, confirmed: true, wantResume: true},
		{name: "resume after a restart", restarted: true, wantResume: true},
		{name: "resume after the record expired", expired: true, wantResume: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vm := &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-vm"},
				Spec:       kubevirtv1.VirtualMachineSpec{RunStrategy: ptr.To(kubevirtv1.RunStrategyManual)},
			}
			vmi := &kubevirtv1.VirtualMachineInstance{
				ObjectMeta: metav1.ObjectMeta{UID: vmiUID},
				Status:     kubevirtv1.VirtualMachineInstanceStatus{Phase: kubevirtv1.Running},
			}
			paused := []kubevirtv1.VirtualMachineInstanceCondition{{
				Type: kubevirtv1.VirtualMachineInstancePaused, Status: corev1.ConditionTrue,
			}}
			resumed := false
			client := kubevirtfake.NewSimpleClientset(vm)
			client.PrependReactor("put", "virtualmachines", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("VM is already running")
			})
			client.PrependReactor("get", "virtualmachineinstances", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, vmi.DeepCopy(), nil
			})
			client.PrependReactor("put", "virtualmachineinstances", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.GetSubresource() == "unpause" {
					resumed = true
					vmi.Status.Conditions = nil
				}
				return true, nil, nil
			})
			m := &VirtualMachineResourceManager{namespace: "default", name: "test-vm", virtClient: client}
			run := func(op func(context.Context) error) error {
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				return op(ctx)
			}

			var retryable *ErrRetryable
			require.ErrorAs(t, run(m.Pause), &retryable)

			switch {
			case tc.confirmed:
				vmi.Status.Conditions = paused
			case tc.restarted:
				vmi.UID = "second"
			case tc.expired:
				m.unconfirmedPause.expires = time.Now()
			}
			op := m.Resume
			if tc.powerOn {
				op = m.PowerOn
			}
			err := run(op)

			require.Equal(t, tc.wantResume, resumed)
			if tc.wantErr {
				require.ErrorAs(t, err, &retryable)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestVirtualMachineResourceManager_PauseUnsupported(t *testing.T) {
	probed := kubevirtv1.VirtualMachineInstanceSpec{LivenessProbe: &kubevirtv1.Probe{}}
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("running=%t", running), func(t *testing.T) {
			vm := &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-vm"},
				Spec:       kubevirtv1.VirtualMachineSpec{Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{Spec: probed}},
			}
			objects := []runtime.Object{vm}
			if running {
				// The running VMI decides, not a template edited since.
				vm.Spec.Template.Spec.LivenessProbe = nil
				objects = append(objects, &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: vm.ObjectMeta, Spec: probed,
					Status: kubevirtv1.VirtualMachineInstanceStatus{Phase: kubevirtv1.Running},
				})
			}
			m := &VirtualMachineResourceManager{
				namespace: "default", name: "test-vm", virtClient: kubevirtfake.NewSimpleClientset(objects...),
				computerSystem: NewComputerSystem("1", "default/test-vm", "", "", ""),
			}

			system, err := m.GetComputerSystem(context.Background())
			require.NoError(t, err)
			require.True(t, system.(*ComputerSystemAdapter).PauseUnsupported())
		})
	}
}
