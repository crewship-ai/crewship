package harbormaster

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/crewship-ai/crewship/internal/jitter"
	"github.com/crewship-ai/crewship/internal/journal"
)

// GateInput bundles the per-call context for Gate so the signature stays
// readable as we add fields. Mode is the only piece that controls flow:
// ModeNone short-circuits (rules ignored), ModeAsync enqueues and
// returns immediately, ModeSync blocks until decision/timeout.
type GateInput struct {
	// RequestID is an optional host-reserved ID for a durable source operation.
	RequestID string
	Mode      Mode
	Tool      string
	// Args is hashed verbatim (key and value, see HashArgs) both to look
	// up reward history here and to record it in AfterDecide — so it must
	// hold only values stable across repeated, unrelated calls of the same
	// shape. A per-invocation value (a prompt, a path, a timestamp) makes
	// every call its own cohort and silently defeats auto-tuning (#2234).
	// It is also the input the rule Evaluator matches against.
	Args map[string]any
	// Correlation is trusted host provenance, never rule or reward input.
	Correlation map[string]any
	// Review is caller-supplied context for a human deciding the request
	// (e.g. a scrubbed prompt preview). It rides alongside Args in the
	// stored payload under the "review" key but is deliberately excluded
	// from both rule evaluation and the reward fingerprint — unlike Args,
	// it may carry per-invocation text.
	Review      map[string]any
	WorkspaceID string
	CrewID      string
	AgentID     string
	MissionID   string
	RequestedBy string
	// TimeoutSecs overrides the default 1h timeout when > 0.
	TimeoutSecs int
	// PollInterval lets tests speed up the sync loop. Defaults to 1s.
	PollInterval time.Duration
}

// Gate is the package's main entry point. It checks the rules, optionally
// enqueues an approval, and returns a Decision describing what the caller
// should do next.
//
// Behaviour by Mode:
//   - ModeNone: returns Decision{NotGated:true, Approved:true} without
//     consulting rules. Used for trusted callers that opt out entirely.
//   - ModeAsync: if a rule matches, enqueue and return Pending=true. The
//     caller continues the agent loop and humans see the request in the UI;
//     the eventual decision is the auditable record, not a flow gate.
//   - ModeSync: if a rule matches, enqueue and poll the row until the
//     status leaves 'pending'. The poll respects ctx.Done(). On timeout
//     (server-side via SweepTimeouts OR client-side via TimeoutSecs) the
//     caller sees TimedOut=true.
//
// When no rule matches, Gate returns NotGated=true and Approved=true so
// callers can use a single boolean check (`if dec.Approved { ... }`).
func Gate(ctx context.Context, db *sql.DB, j journal.Emitter, eval *Evaluator, in GateInput) (decision Decision, gateErr error) {
	// Capture the effective mode after tuning on every return path.
	defer func() { decision.EffectiveMode = in.Mode }()
	if in.Mode == ModeNone || eval == nil {
		return Decision{NotGated: true, Approved: true}, nil
	}

	required, reason, kind := eval.Evaluate(ctx, in.Tool, in.Args)
	if !required {
		return Decision{NotGated: true, Approved: true}, nil
	}

	// Auto-tune the mode from reward history. If the operator has
	// approved this same-shape call many times in a row, Sync→Async
	// stops blocking the agent on something humans rubber-stamp. If
	// they've denied it repeatedly, Async→Sync starts actually
	// blocking instead of logging and running anyway. AdjustMode
	// needs a quorum (half the window) so a single denial doesn't
	// flip behaviour. Errors degrade gracefully — on DB failure we
	// fall back to the requested mode.
	originalMode := in.Mode
	if adjusted, reason, err := AdjustMode(ctx, db, in.WorkspaceID, in.Tool, in.Args, in.Mode); err == nil && adjusted != originalMode {
		in.Mode = adjusted
		EmitAutoTuned(ctx, j, in.WorkspaceID, in.CrewID, in.AgentID, in.MissionID,
			in.Tool, originalMode, adjusted, reason)
	}

	payload := map[string]any{
		"tool":      in.Tool,
		"args":      in.Args,
		"gate_mode": in.Mode.String(),
	}
	// review is a sibling of args, not nested under it, so a stored row
	// still says exactly what call was gated (args) alongside the extra
	// context a human used to decide (review) — and so extractToolArgs,
	// which reads payload["args"] back out for RecordOutcome, never sees
	// it. Omitted entirely when the caller has none, so the payload shape
	// for every other tool is unchanged.
	if len(in.Review) > 0 {
		payload["review"] = in.Review
	}
	if len(in.Correlation) > 0 {
		payload["correlation"] = in.Correlation
	}
	req := Request{
		ID:          in.RequestID,
		WorkspaceID: in.WorkspaceID,
		CrewID:      in.CrewID,
		AgentID:     in.AgentID,
		MissionID:   in.MissionID,
		RequestedBy: in.RequestedBy,
		Kind:        kind,
		Reason:      reason,
		Payload:     payload,
		TimeoutSecs: in.TimeoutSecs,
	}
	id, err := Enqueue(ctx, db, j, req)
	if err != nil {
		return Decision{}, fmt.Errorf("harbormaster: gate enqueue: %w", err)
	}

	if in.Mode == ModeAsync {
		return Decision{
			Pending:   true,
			RequestID: id,
			Status:    StatusPending,
			Reason:    reason,
			Kind:      kind,
		}, nil
	}

	// ModeSync: poll until decided or timed out.
	interval := in.PollInterval
	if interval <= 0 {
		interval = time.Second
	}

	// Prepare the lookup statement once; every poll re-binds the same SQL.
	// timeout_at is no longer selected here — the client-side deadline
	// handles the timeout transition, and reading the row value just
	// left an unused Scan target (CodeRabbit flagged).
	const pollSQL = `SELECT status, decided_by, decision_comment
		FROM approvals_queue WHERE id = ?`
	stmt, err := db.PrepareContext(ctx, pollSQL)
	if err != nil {
		return Decision{}, fmt.Errorf("harbormaster: prepare poll: %w", err)
	}
	defer stmt.Close()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Local hard deadline so the gate caller fails even if SweepTimeouts
	// is not running (unit tests, for instance).
	var deadline <-chan time.Time
	if in.TimeoutSecs > 0 {
		deadline = time.After(time.Duration(in.TimeoutSecs) * time.Second)
	} else {
		deadline = time.After(time.Duration(defaultTimeoutSecs) * time.Second)
	}

	check := func() (Decision, bool, error) {
		var (
			status             string
			decidedBy, comment sql.NullString
		)
		err := stmt.QueryRowContext(ctx, id).Scan(&status, &decidedBy, &comment)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				// Row vanished — treat as denied so the agent fails closed.
				return Decision{Denied: true, Status: StatusDenied, RequestID: id, Reason: reason, Kind: kind}, true, nil
			}
			return Decision{}, false, fmt.Errorf("harbormaster: poll: %w", err)
		}
		st := Status(status)
		switch st {
		case StatusApproved:
			return Decision{Approved: true, Status: st, RequestID: id, DecidedBy: decidedBy.String, Comment: comment.String, Reason: reason, Kind: kind}, true, nil
		case StatusDenied:
			return Decision{Denied: true, Status: st, RequestID: id, DecidedBy: decidedBy.String, Comment: comment.String, Reason: reason, Kind: kind}, true, nil
		case StatusTimeout:
			return Decision{TimedOut: true, Status: st, RequestID: id, Reason: reason, Kind: kind}, true, nil
		case StatusCancelled:
			return Decision{Denied: true, Status: st, RequestID: id, Comment: comment.String, Reason: reason, Kind: kind}, true, nil
		}
		return Decision{}, false, nil
	}

	// Fast first poll so a same-process auto-approver is not penalized by
	// the ticker interval.
	if dec, done, err := check(); err != nil {
		return Decision{}, err
	} else if done {
		return dec, nil
	}

	for {
		select {
		case <-ctx.Done():
			return Decision{}, ctx.Err()
		case <-deadline:
			// Flip the row to timeout so subsequent reads are consistent
			// with the audit log. Two correctness concerns beyond the
			// happy path:
			//
			//   1. Race with a last-second decide: if the UPDATE
			//      affects 0 rows someone already approved or denied,
			//      so re-check and return THEIR decision instead of
			//      misreporting a timeout for a successful call.
			//   2. DB/journal stall: the original Background context
			//      was unbounded, so a stuck DB could make Gate hang
			//      past the deadline indefinitely. Cap it at 2s so
			//      the caller gets a decision in bounded time; the
			//      sweeper picks up the flip on its next tick.
			bgCtx, bgCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer bgCancel()
			res, execErr := db.ExecContext(bgCtx,
				`UPDATE approvals_queue SET status = 'timeout', decided_at = ?
				 WHERE id = ? AND status = 'pending'`,
				time.Now().UTC().Format(timeFmt), id)
			if execErr != nil {
				slog.Debug("harbormaster: gate timeout update failed", "id", id, "kind", kind, "err", execErr)
			}
			if execErr == nil && res != nil {
				if n, _ := res.RowsAffected(); n == 0 {
					// Someone decided between the last poll and this
					// deadline fire; return their decision rather
					// than corrupting the audit trail with a false
					// timeout emit.
					if dec, done, err := check(); err == nil && done {
						return dec, nil
					}
				}
			}
			if j != nil {
				if _, err := j.Emit(bgCtx, journal.Entry{
					WorkspaceID: in.WorkspaceID,
					CrewID:      in.CrewID,
					AgentID:     in.AgentID,
					MissionID:   in.MissionID,
					Type:        journal.EntryApprovalTimeout,
					Severity:    journal.SeverityWarn,
					ActorType:   journal.ActorSystem,
					ActorID:     "harbormaster",
					Summary:     fmt.Sprintf("approval timed out (sync gate): %s", reason),
					Payload:     map[string]any{"approval_id": id, "kind": string(kind)},
					Refs:        map[string]any{"approval_id": id},
				}); err != nil {
					slog.Debug("harbormaster: gate timeout emit failed", "id", id, "kind", kind, "err", err)
				}
			}
			return Decision{TimedOut: true, Status: StatusTimeout, RequestID: id, Reason: reason, Kind: kind}, nil
		case <-ticker.C:
			if dec, done, err := check(); err != nil {
				return Decision{}, err
			} else if done {
				return dec, nil
			}
		}
	}
}

// StartTimeoutSweeper runs SweepTimeouts on an interval until ctx is
// cancelled. Returns immediately; the goroutine exits on ctx.Done().
// Intended to be wired up once at process start.
func StartTimeoutSweeper(ctx context.Context, db *sql.DB, j journal.Emitter, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	go func() {
		// Spread this loop's phase from the other sweepers started at boot (#1891).
		if !jitter.Startup(ctx, interval) {
			return
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				// Log sweep failures so an operator notices if the
				// DB becomes unreachable or the update loop wedges;
				// transient errors are expected so debug level is
				// fine, an oncall wants to grep for this string.
				if _, err := SweepTimeouts(ctx, db, j); err != nil {
					slog.Debug("harbormaster: sweep error", "err", err)
				}
			}
		}
	}()
}
