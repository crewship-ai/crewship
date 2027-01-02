package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/runauthority"
)

// ErrInvokingUserNotMember stops human-triggered work after membership
// revocation. It is only the membership floor: role, capability, Page action
// and future resource grants still need their own execution-time policies.
var ErrInvokingUserNotMember = errors.New("routine invoking user is no longer a workspace member")

// authorityCheckTimeout bounds the reads that decide whether a routine may go
// on. It is as long as the database itself waits for a lock: with two seconds a
// busy server ended the run for good although nobody had lost a right. A check
// that does not answer still refuses, and a cancelled run ends the wait at once.
const authorityCheckTimeout = 30 * time.Second

// checkInvokingUser uses the persisted trigger identity, including deferred,
// resumed and nested runs. No cached authorization is carried across waits.
// Unattended triggers additionally retain the live human author account gate.
// Bare test executors may omit memberCheck; production always wires it.
// Revocation stops subsequent dispatches, not an already running operation.
func (e *Executor) checkInvokingUser(ctx context.Context, in RunInput) error {
	if in.Mode == ModeDryRun {
		return nil
	}
	if in.ChatOriginID != "" {
		if e.store == nil || e.store.db == nil {
			return runauthority.ErrUnavailable
		}
		if _, err := runauthority.ValidateOriginReceipt(ctx, e.store.db, in.ChatOriginID, in.WorkspaceID); err != nil {
			return err
		}
	}
	if in.InvokingUserID == "" && in.InvocationAuthority == "" {
		if unattendedAccountTrigger(in.TriggeredVia) && e.invocationCheck != nil {
			return e.invocationCheck(ctx, in)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, authorityCheckTimeout)
	defer cancel()
	if in.InvocationAuthority != "" && e.invocationCheck == nil {
		return ErrInvocationAuthorityRevoked
	}
	if e.invocationCheck != nil {
		if err := e.invocationCheck(ctx, in); err != nil {
			return err
		}
	}
	if e.memberCheck == nil {
		return nil
	}
	member, err := e.memberCheck(ctx, in.WorkspaceID, in.InvokingUserID)
	if err != nil {
		return fmt.Errorf("routine invoking user membership check: %w", err)
	}
	if !member {
		return ErrInvokingUserNotMember
	}
	return nil
}
