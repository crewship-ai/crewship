package provider

import (
	"testing"
	"time"
)

func TestCrewStopReason(t *testing.T) {
	before := time.Now().Add(-time.Second)
	if got := CrewStopReason("crew-none", before); got != "" {
		t.Fatalf("unnoted crew: %q", got)
	}
	NoteCrewStop("crew-a", StopReasonNetworkRevoked)
	if got := CrewStopReason("crew-a", before); got != StopReasonNetworkRevoked {
		t.Fatalf("run live during the stop: %q", got)
	}
	if got := CrewStopReason("crew-a", time.Now().Add(time.Second)); got != "" {
		t.Fatalf("run started after the stop must not get its reason: %q", got)
	}
	ForgetCrewStop("crew-a")
	if got := CrewStopReason("crew-a", before); got != "" {
		t.Fatalf("forgotten stop: %q", got)
	}
	crewStopNotes.Store("crew-b", stopNote{reason: StopReasonNetworkRevoked, at: time.Now().Add(-crewStopNoteTTL - time.Second)})
	if got := CrewStopReason("crew-b", time.Now().Add(-time.Hour)); got != "" {
		t.Fatalf("expired note: %q", got)
	}
	if _, ok := crewStopNotes.Load("crew-b"); ok {
		t.Fatal("an expired note must be dropped")
	}
}
