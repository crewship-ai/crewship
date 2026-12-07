package provider

import (
	"sync"
	"time"
)

// StopReasonNetworkRevoked marks a crew runtime stopped because its network
// access was narrowed. Narrowing applies at once, so it ends live runs.
const StopReasonNetworkRevoked = "network_revoked"

// crewStopNoteTTL is how long after a stop a run that lost its container can
// still be told why.
const crewStopNoteTTL = 2 * time.Minute

type stopNote struct {
	reason string
	at     time.Time
}

var crewStopNotes sync.Map // crew ID -> stopNote

// NoteCrewStop records why Crewship itself is about to stop a crew runtime,
// so a run that ends with its container gone can tell the person why.
func NoteCrewStop(crewID, reason string) {
	crewStopNotes.Store(crewID, stopNote{reason: reason, at: time.Now()})
}

// ForgetCrewStop drops the note when the stop did not happen after all.
func ForgetCrewStop(crewID string) {
	crewStopNotes.Delete(crewID)
}

// CrewStopReason returns why Crewship stopped the crew runtime while a run
// that started at runStarted was live, or "" when it did not. A run started
// after the stop, or a stop older than crewStopNoteTTL, gets no reason, so a
// later failure of a restarted runtime is not blamed on the earlier stop.
func CrewStopReason(crewID string, runStarted time.Time) string {
	v, ok := crewStopNotes.Load(crewID)
	if !ok {
		return ""
	}
	note := v.(stopNote)
	if time.Since(note.at) > crewStopNoteTTL {
		crewStopNotes.CompareAndDelete(crewID, v)
		return ""
	}
	if note.at.Before(runStarted) {
		return ""
	}
	return note.reason
}
