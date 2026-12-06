package provider

import (
	"sync"
	"time"
)

// StopReasonNetworkRevoked marks a crew runtime stopped because its network
// access was narrowed. Narrowing applies at once, so it ends live runs.
const StopReasonNetworkRevoked = "network_revoked"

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

// RecentCrewStop returns the reason noted for the crew within the window,
// or "" when Crewship did not stop it on purpose recently.
func RecentCrewStop(crewID string, within time.Duration) string {
	v, ok := crewStopNotes.Load(crewID)
	if !ok {
		return ""
	}
	note := v.(stopNote)
	if time.Since(note.at) > within {
		crewStopNotes.CompareAndDelete(crewID, v)
		return ""
	}
	return note.reason
}
