package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

type sheetApplyFailurePhase string

const (
	sheetApplyPlan     sheetApplyFailurePhase = "plan"
	sheetApplyOpen     sheetApplyFailurePhase = "open"
	sheetApplyWrite    sheetApplyFailurePhase = "write"
	sheetApplySnapshot sheetApplyFailurePhase = "snapshot"
	sheetApplyVerify   sheetApplyFailurePhase = "verify"
)

type sheetApplyPhaseError struct {
	phase sheetApplyFailurePhase
	cause string
	err   error
}

func (e *sheetApplyPhaseError) Error() string { return e.err.Error() }
func (e *sheetApplyPhaseError) Unwrap() error { return e.err }

func sheetApplyPhase(ctx context.Context, phase sheetApplyFailurePhase, err error) error {
	var classified *sheetApplyPhaseError
	if errors.As(err, &classified) {
		return err
	}
	return &sheetApplyPhaseError{phase: phase, cause: sheetApplyFailureCause(ctx, err), err: err}
}

// Preserve the legacy generic error after extracting a closed cause. Engine
// refusal text may include workbook data and must not reach other callers.
func sheetApplyEngineFailure(ctx context.Context, phase sheetApplyFailurePhase, err error) error {
	return &sheetApplyPhaseError{phase: phase, cause: sheetApplyFailureCause(ctx, err), err: ErrCraftNativeAgentEngine}
}

func sheetApplyFailureCause(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, craftsession.ErrInvalidOutput):
		return "invalid_output"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, craftsession.ErrLost), errors.Is(err, craftsession.ErrDiscarded):
		return "lost"
	default:
		return "refused"
	}
}

type sheetApplyFailureContextKey struct{}

// The failure receipt contains only server-derived identity and closed labels.
// It is separate from a saved receipt and never used as proof of publication.
type sheetApplyFailureReceipt struct {
	Phase       sheetApplyFailurePhase `json:"phase"`
	Cause       string                 `json:"cause"`
	RunID       string                 `json:"run_id"`
	PageID      string                 `json:"page_id"`
	BaseVersion int64                  `json:"base_version"`
}

func sheetApplyFailure(ctx context.Context, e *craftNativeAgentEntry, base int64, err error) *sheetApplyFailureReceipt {
	var detail *sheetApplyPhaseError
	if e.chat == nil || !errors.As(err, &detail) {
		return nil
	}
	receipt := &sheetApplyFailureReceipt{detail.phase, detail.cause, e.chat.authority.RunID, e.grant.Scope.ArtifactID, base}
	slog.WarnContext(ctx, "Sheet apply engine failure", "phase", receipt.Phase, "cause", receipt.Cause,
		"run_id", receipt.RunID, "page_id", receipt.PageID, "base_version", receipt.BaseVersion)
	return receipt
}

func captureSheetApplyFailure(ctx context.Context, e *craftNativeAgentEntry, input craftNativeAgentToolRequest, err error) {
	if out, ok := ctx.Value(sheetApplyFailureContextKey{}).(**sheetApplyFailureReceipt); ok {
		base, _ := strconv.ParseInt(input.BaseVersion, 10, 64)
		if e.tool != nil {
			if attempt := e.tool.requests[input.RequestID]; attempt != nil {
				base = attempt.base
			}
		}
		*out = sheetApplyFailure(ctx, e, base, err)
	}
}

func (r *sheetApplyFailureReceipt) encode() []byte {
	if r == nil {
		return nil
	}
	body, _ := json.Marshal(r)
	return body
}
