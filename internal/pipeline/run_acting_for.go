package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/runauthority"
)

// Whom a run's work is for, as the host states it to the routes and runs it
// starts (docs/specs/pages.md §7.1d). A chat origin travels beside it and names
// a person of its own; empty means that person is the whole answer.
const (
	// ActingForUnattended: a schedule or a webhook started a routine a person
	// wrote. Nobody asked for this run.
	ActingForUnattended = "unattended"
	// ActingForUnknown: somebody is behind the run whom the host cannot name, or
	// more people than it can carry. It holds whatever the chat origin says.
	ActingForUnknown    = "unknown"
	actingForUserPrefix = "user:"
)

// ActingForUser is the person an acting-for statement names, or "".
func ActingForUser(actingFor string) string {
	if id, ok := strings.CutPrefix(actingFor, actingForUserPrefix); ok {
		return id
	}
	return ""
}

// actingFor is what stateActingFor settled for the run. A draft run never gets
// there: it has no stored version, only the person testing it.
func actingFor(in RunInput) string {
	if in.actingFor != nil {
		return *in.actingFor
	}
	if in.InvokingUserID != "" {
		return actingForUserPrefix + in.InvokingUserID
	}
	return ActingForUnknown
}

// stateActingFor settles who is behind the run, once, when its version is known.
// given is the chat origin the run arrived with, before bindRunOrigin adopted
// the routine's own.
func (e *Executor) stateActingFor(ctx context.Context, in *RunInput, p *Pipeline, given string) {
	s := e.whoIsBehind(ctx, *in, p, given)
	in.actingFor = &s
}

func (e *Executor) whoIsBehind(ctx context.Context, in RunInput, p *Pipeline, given string) string {
	starter := ""
	if in.caller != nil {
		starter = actingFor(*in.caller)
	} else if in.InvokingUserID != "" {
		starter = actingForUserPrefix + in.InvokingUserID
	} else if in.InvocationAuthority != "" {
		starter = ActingForUnknown // the person has been erased since
	}

	if in.resume && p.selectedAuthorType == "" {
		// The routine changed while the run waited, so neither the author of
		// what it runs nor that version's chat can be read any more.
		if in.InvocationSourceRunID == "" && ActingForUser(starter) != "" {
			return starter
		}
		return ActingForUnknown
	}
	own, err := e.routineOrigin(ctx, in.PinnedVersion, p)
	if err != nil || !e.originCounted(ctx, in, own, given) {
		return ActingForUnknown
	}
	if starter == "" {
		starter = e.unnamedStarter(ctx, in, own, given)
	}
	// Nobody is behind the run only if somebody accountable wrote it.
	if starter == ActingForUnattended && own == "" && p.selectedAuthorType != "user" && p.selectedAuthorType != "imported" {
		return ActingForUnknown
	}
	return starter
}

// unnamedStarter is who started a top-level run that names no person.
func (e *Executor) unnamedStarter(ctx context.Context, in RunInput, own, given string) string {
	switch {
	case in.TriggeredVia == TriggeredViaSchedule && in.TriggeredByID != "":
		return e.scheduleStarter(ctx, in)
	case in.TriggeredVia == TriggeredViaWebhook && in.TriggeredByID != "":
		return ActingForUnattended
	case given != "" && (!in.resume || in.InvocationSourceRunID != "" || given != own):
		return "" // started from that chat
	}
	return ActingForUnknown
}

// scheduleStarter: a schedule with a chat runs for the person of that chat. One
// a person saved runs for nobody, from the first occurrence after the save; an
// occurrence already due then was somebody else's. Any other schedule has a
// person behind it whom nothing names.
func (e *Executor) scheduleStarter(ctx context.Context, in RunInput) string {
	var kind, origin, setAt string
	if err := e.store.db.QueryRowContext(ctx, `SELECT COALESCE(creator_kind,''),COALESCE(chat_origin_id,''),COALESCE(creator_set_at,'')
		FROM pipeline_schedules WHERE id=? AND workspace_id=?`, in.TriggeredByID, in.WorkspaceID).Scan(&kind, &origin, &setAt); err != nil {
		return ActingForUnknown
	}
	if origin != "" && origin == in.ChatOriginID {
		return ""
	}
	saved, err := time.Parse(time.RFC3339Nano, setAt) // tsformat:allow: comparing two stored instants; nothing is written
	if kind != ScheduleCreatorHuman || err != nil || in.DueAt == nil || saved.After(*in.DueAt) {
		return ActingForUnknown
	}
	return ActingForUnattended
}

// originCounted reports whether the person of the routine's own chat is among
// the people the run carries: the one of its chat origin and the one who started
// it. A run carries one origin, so a second person's would otherwise be lost.
func (e *Executor) originCounted(ctx context.Context, in RunInput, own, given string) bool {
	if own == "" || given == "" || own == given {
		return true
	}
	second, err := runauthority.ValidateOriginReceipt(ctx, e.store.db, own, in.WorkspaceID)
	if err != nil {
		return false
	}
	if second.HumanAuthority.UserID == in.InvokingUserID {
		return true
	}
	first, err := runauthority.ValidateOriginReceipt(ctx, e.store.db, given, in.WorkspaceID)
	return err == nil && first.HumanAuthority.UserID == second.HumanAuthority.UserID
}

// routineOrigin is the chat the version that runs was saved from, "" for none.
func (e *Executor) routineOrigin(ctx context.Context, pin *int, p *Pipeline) (string, error) {
	query, args := `SELECT COALESCE(chat_origin_id,'') FROM pipelines WHERE id=?`, []any{p.ID}
	if pin != nil {
		query, args = `SELECT COALESCE(chat_origin_id,'') FROM pipeline_versions WHERE pipeline_id=? AND version=?`, []any{p.ID, *pin}
	}
	var origin string
	err := e.store.db.QueryRowContext(ctx, query, args...).Scan(&origin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return origin, err
}
