package resourcemanager

import (
	"errors"
	"fmt"

	"github.com/bougou/go-ipmi/pkg/types"
)

// ErrNotRunning marks an operation that needs a running VM.
var ErrNotRunning = errors.New("VM is not running")

// ErrPauseUnsupported marks a VM whose configuration makes KubeVirt refuse
// every pause.
var ErrPauseUnsupported = errors.New("KubeVirt cannot pause a VM with a liveness probe other than guestAgentPing")

// ErrRetryable marks a KubeVirt operation that failed only due to a
// transitional VM state (e.g. VMI still cleaning up) and may succeed on
// retry. Protocol layers detect it via errors.As: go-ipmi extracts
// CodeNodeBusy (0xC0) through As, Redfish maps it to an HTTP iLO response.
type ErrRetryable struct{ Err error }

func (e *ErrRetryable) Error() string {
	return fmt.Sprintf("retryable: %v", e.Err)
}

func (e *ErrRetryable) Unwrap() error {
	return e.Err
}

// As exposes [types.CodeNodeBusy] (0xC0) to errors.As so go-ipmi's
// chassis handler reports "node busy, retry later" (IPMI spec §5.2 Table 5-2).
func (e *ErrRetryable) As(target any) bool {
	if cc, ok := target.(*types.CompletionCode); ok {
		*cc = types.CodeNodeBusy
		return true
	}
	return false
}
