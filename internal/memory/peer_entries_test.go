package memory

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestAddPeerEntriesSkipsLinesTheCardHolds(t *testing.T) {
	card := "# Pavel\n- Prefers tables."
	got, added := AddPeerEntries(card, []string{"Prefers  tables.", "Works in CZK.", "Works in CZK."})
	if got != "# Pavel\n- Prefers tables.\n- Works in CZK.\n" {
		t.Fatalf("card = %q", got)
	}
	if added[0] || !added[1] || added[2] {
		t.Fatalf("added = %v", added)
	}
	got, removed := RemovePeerEntries(got, []string{"Works in CZK.", "Not there."})
	if removed != 1 || got != "# Pavel\n- Prefers tables.\n" {
		t.Fatalf("after remove (%d): %q", removed, got)
	}
}

func TestEditPeerCardWritesUnderTheCapAndRemovesAnEmptyCard(t *testing.T) {
	p := PeerPaths{AgentDir: t.TempDir()}
	content, err := EditPeerCard(t.Context(), p, "u1", "ws1", func(current string) (string, error) {
		next, _ := AddPeerEntries(current, []string{"Prefers tables."})
		return next, nil
	})
	if err != nil || content != "- Prefers tables.\n" {
		t.Fatalf("add: %q %v", content, err)
	}
	if _, err := EditPeerCard(t.Context(), p, "u1", "ws1", func(current string) (string, error) {
		return current + strings.Repeat("x", PeerCapBytes), nil
	}); !errors.Is(err, ErrPeerCardFull) {
		t.Fatalf("over the cap: %v", err)
	}
	content, err = EditPeerCard(t.Context(), p, "u1", "ws1", func(current string) (string, error) {
		next, _ := RemovePeerEntries(current, []string{"Prefers tables."})
		return next, nil
	})
	if err != nil || content != "" {
		t.Fatalf("remove: %q %v", content, err)
	}
	if _, err := os.Stat(p.CardPath(UserSlug("u1", "ws1"))); !os.IsNotExist(err) {
		t.Fatalf("an emptied card stays on disk: %v", err)
	}
}

func TestStatesCredential(t *testing.T) {
	// The credential lines are built at run time so no secret-shaped literal
	// sits in the source for a secret scanner to flag.
	for line, want := range map[string]bool{
		"VPN password is " + strings.Join([]string{"Kr8", "lending", "2026"}, "-"): true,
		"The API key" + ": " + "hunter" + "2":                                      true,
		"Reports go out on Mondays.":                                               false,
		"Reset your password from the portal.":                                     false,
	} {
		if got := StatesCredential(line); got != want {
			t.Errorf("StatesCredential(%q) = %v, want %v", line, got, want)
		}
	}
}
