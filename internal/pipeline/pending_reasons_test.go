package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPendingReasonClassificationPersists(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{"capacity", ErrConcurrencyLimitReached, "routine_capacity"},
		{"interrupted", context.Canceled, "retry_backoff"},
		{"missing", ErrPinnedVersionNotFound, "version_missing"},
		{"inactive", ErrRoutineNotActive, "routine_inactive"},
		{"other workspace's crew", ErrAuthorCrewUnknown, "dispatch_failed"},
		{"failure", errors.New("private diagnostic"), "dispatch_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := enqueueDue(t, 1)
			d := NewPendingRunDispatcher(s, rejectedPendingExecutor{tc.err}, nil)
			d.fireOne(t.Context(), PendingRun{ID: "pa"})
			got, err := s.Get(t.Context(), "w", "pa")
			if err != nil {
				t.Fatal(err)
			}
			if got == nil {
				t.Fatal("missing receipt")
			}
			if got.ReasonCode != tc.reason {
				t.Fatalf("reason=%q want %q", got.ReasonCode, tc.reason)
			}
			if errors.Is(tc.err, ErrAuthorCrewUnknown) && (got.Status != "failed" || !strings.Contains(got.LastError, "crew is not in this workspace")) {
				t.Fatalf("status %q, reason text %q", got.Status, got.LastError)
			}
		})
	}
}

func TestPendingExpiryDoesNotInventCapacity(t *testing.T) {
	for _, code := range []string{"unknown", "routine_capacity"} {
		t.Run(code, func(t *testing.T) {
			s := NewPendingRunStore(newPendingDB(t))
			past := time.Now().Add(-time.Minute)
			if _, _, err := s.Enqueue(t.Context(), PendingRun{ID: "expired", WorkspaceID: "w", PipelineID: "p", PipelineSlug: "p", FireAt: past, ExpiresAt: &past, ReasonCode: code}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ExpireDue(t.Context(), time.Now()); err != nil {
				t.Fatal(err)
			}
			row, err := s.Get(t.Context(), "w", "expired")
			if err != nil {
				t.Fatal(err)
			}
			want := "expired"
			if code == "routine_capacity" {
				want = "capacity_expired"
			}
			if row.ReasonCode != want {
				t.Fatalf("got %+v", row)
			}
		})
	}
}

func TestPendingInterruptedExhaustionDoesNotInventCapacity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		expiry bool
		code   string
	}{
		{"interrupted expiry", context.Canceled, true, "expired"},
		{"capacity expiry", ErrConcurrencyLimitReached, true, "capacity_expired"},
		{"interrupted attempts", context.Canceled, false, "dispatch_failed"},
		{"capacity attempts", ErrConcurrencyLimitReached, false, "routine_capacity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := enqueueDue(t, 1)
			if !tc.expiry {
				if _, err := s.db.ExecContext(t.Context(), `UPDATE pending_runs SET dispatch_attempts=9`); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			claim, err := s.ClaimDue(t.Context(), "pa", now)
			if err != nil || claim == nil {
				t.Fatalf("claim=%+v err=%v", claim, err)
			}
			if tc.expiry {
				expired := now.Add(-time.Second)
				claim.ExpiresAt = &expired
			}
			d := NewPendingRunDispatcher(s, rejectedPendingExecutor{tc.err}, nil)
			d.recordDispatchError(t.Context(), *claim, tc.err)
			row, err := s.Get(t.Context(), "w", "pa")
			if err != nil {
				t.Fatal(err)
			}
			if row.ReasonCode != tc.code {
				t.Fatalf("receipt=%+v want code %s", row, tc.code)
			}
			if errors.Is(tc.err, context.Canceled) && strings.Contains(strings.ToLower(row.LastError), "capacity") {
				t.Fatalf("invented capacity: %+v", row)
			}
		})
	}
}
