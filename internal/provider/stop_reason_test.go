package provider

import (
	"testing"
	"time"
)

func TestRecentCrewStop(t *testing.T) {
	if got := RecentCrewStop("crew-none", time.Minute); got != "" {
		t.Fatalf("unnoted crew: %q", got)
	}
	NoteCrewStop("crew-a", StopReasonNetworkRevoked)
	if got := RecentCrewStop("crew-a", time.Minute); got != StopReasonNetworkRevoked {
		t.Fatalf("noted crew: %q", got)
	}
	if got := RecentCrewStop("crew-a", 0); got != "" {
		t.Fatalf("expired note: %q", got)
	}
}
