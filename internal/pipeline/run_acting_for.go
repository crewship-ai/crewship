package pipeline

import "strings"

// Whom a run's work is for, as the host states it to the routes and runs it
// starts (docs/specs/pages.md §7.1d). Empty means the host cannot say.
const (
	// ActingForUnattended: a schedule or a webhook started a routine a person
	// wrote. Nobody asked for this run.
	ActingForUnattended = "unattended"
	actingForUserPrefix = "user:"
)

// ActingForUser is the person an acting-for statement names, or "".
func ActingForUser(actingFor string) string {
	if id, ok := strings.CutPrefix(actingFor, actingForUserPrefix); ok {
		return id
	}
	return ""
}

// actingFor states who started the run. A called routine answers for whoever
// started the routine that called it.
//
// A chat origin is carried separately and names a person on its own. Without
// one, a routine an agent saved cannot be called unattended: the person whose
// chat it was saved from is unknown, not absent.
func actingFor(in RunInput) string {
	if in.InvokingUserID != "" {
		return actingForUserPrefix + in.InvokingUserID
	}
	if in.InvocationAuthority != "" || in.pipeline == nil || in.pipeline.AuthoredVia == AuthoredViaAgent {
		return ""
	}
	if in.caller != nil {
		return actingFor(*in.caller)
	}
	if (in.TriggeredVia == TriggeredViaSchedule || in.TriggeredVia == TriggeredViaWebhook) && in.TriggeredByID != "" {
		return ActingForUnattended
	}
	return ""
}
