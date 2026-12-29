package ws

import (
	"errors"
	"fmt"
	"testing"
)

// Whoever asked for a stop learns what became of it, never a bare "no".
func TestStopOutcomeNamesWhatHappened(t *testing.T) {
	for _, tc := range []struct {
		err       error
		cancelled bool
		reason    string
	}{
		{ErrRunCancelled, true, ""},
		{errors.Join(ErrRunCancelled, ErrCommandMayFinish), true, "command_may_finish"},
		{ErrCommandMayFinish, false, "run_ended_without_cancellation"},
		{fmt.Errorf("build: %w", ErrCrewProvisioning), false, "run_ended_without_cancellation"},
		{fmt.Errorf("run: %w", ErrStopRefused), false, "stop_refused"},
		{ErrStopUnsupported, false, "stop_unsupported"},
		{ErrStopUnconfirmed, false, "stop_unconfirmed"},
		{errors.New("other"), false, "run_ended_without_cancellation"},
		{nil, false, "run_ended_without_cancellation"},
	} {
		if cancelled, reason := stopOutcome(tc.err); cancelled != tc.cancelled || reason != tc.reason {
			t.Errorf("stopOutcome(%v) = %v %q, want %v %q", tc.err, cancelled, reason, tc.cancelled, tc.reason)
		}
	}
}
