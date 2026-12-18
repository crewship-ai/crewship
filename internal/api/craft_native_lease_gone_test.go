package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// craftNativeStreamState puts a session's event stream in the state the
// stream handler leaves it in: open (live) or ended after it was open.
func craftNativeStreamState(m *craftNativeHTTP, id string, open bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.streamed[id] = true
	if open {
		m.live[id] = true
	} else {
		delete(m.live, id)
	}
}

func craftNativeHolderLive(t *testing.T, body []byte) *bool {
	t.Helper()
	var view struct {
		Holder *struct {
			Live *bool `json:"live"`
		} `json:"holder"`
	}
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	if view.Holder == nil {
		t.Fatal("no holder")
	}
	return view.Holder.Live
}

func craftNativeLeaseGeneration(t *testing.T, body []byte) (bool, string) {
	t.Helper()
	var view struct {
		Mine       bool   `json:"mine"`
		Generation string `json:"generation"`
	}
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	return view.Mine, view.Generation
}

// craftNativeOldWrite runs the write fence a save of the old session runs.
func craftNativeOldWrite(t *testing.T, m *craftNativeHTTP, f *pagesTransferRig, scope mooring.EditLeaseScope, sessionID, userID string, generation int64) error {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	return m.leases.CheckWrite(t.Context(), tx, mooring.EditLease{Scope: scope, Holder: mooring.EditLeasePrincipal{ActorID: "user:" + userID, SessionID: sessionID}, Generation: generation})
}

func craftNativeSessionScope(t *testing.T, m *craftNativeHTTP, id string) mooring.EditLeaseScope {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.sessionsByID[id]
	if entry == nil {
		t.Fatal("session not registered")
	}
	return entry.scope
}

// A chat-opened document that is opened again gets a new admission. The same
// person's earlier editor whose stream only closed (a short network drop, or a
// closed panel that did not release) keeps the lease until it lapses; then an
// ordinary acquire takes it at the next generation. A live one stays busy
// throughout, and another person never takes it.
func TestCraftNativeLeaseSamePersonWaitsForClosedStreamToLapse(t *testing.T) {
	f, m, owner := craftNativeHTTPFixture(t)
	clock := m.clock.(*collaborationAdmissionTestClock)
	coeditor := craftNativeProposalPerson(t, f, "gone-coeditor", f.wsID, "write")
	oldToken, oldID := craftNativeIssued(t, m, owner)
	newToken, _ := craftNativeIssued(t, m, owner)
	otherToken, _ := craftNativeIssued(t, m, coeditor)
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal("first acquire", w.Code, w.Body)
	}
	scope := craftNativeSessionScope(t, m, oldID)

	// Still opening: no stream yet, so nothing proves it ended.
	if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`); w.Code != 409 {
		t.Fatal("took a session that never connected its stream", w.Code, w.Body)
	}
	read := craftNativeLeaseCall(m, owner, newToken, "native-page", "read", "")
	if live := craftNativeHolderLive(t, read.Body.Bytes()); live == nil || !*live {
		t.Fatalf("connecting session not reported live: %s", read.Body)
	}

	craftNativeStreamState(m, oldID, true)
	if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`); w.Code != 409 {
		t.Fatal("took a live session of the same person", w.Code, w.Body)
	}
	read = craftNativeLeaseCall(m, owner, newToken, "native-page", "read", "")
	if live := craftNativeHolderLive(t, read.Body.Bytes()); live == nil || !*live {
		t.Fatalf("live session not reported live: %s", read.Body)
	}

	// S4: the old editor's stream closes for a moment. The second machine
	// sees it as not connected but cannot take over before the lease lapses.
	craftNativeStreamState(m, oldID, false)
	read = craftNativeLeaseCall(m, owner, newToken, "native-page", "read", "")
	if live := craftNativeHolderLive(t, read.Body.Bytes()); live == nil || *live {
		t.Fatalf("closed stream not reported: %s", read.Body)
	}
	clock.now += 14 * time.Second
	if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`); w.Code != 409 {
		t.Fatal("took over a briefly disconnected session before its lease lapsed", w.Code, w.Body)
	}
	// Another person sees no liveness and never takes the lease early.
	read = craftNativeLeaseCall(m, coeditor, otherToken, "native-page", "read", "")
	if live := craftNativeHolderLive(t, read.Body.Bytes()); live != nil {
		t.Fatalf("liveness shown to another person: %s", read.Body)
	}
	if w := craftNativeLeaseCall(m, coeditor, otherToken, "native-page", "acquire", `{}`); w.Code != 409 {
		t.Fatal("another person took a disconnected session's lease", w.Code, w.Body)
	}
	if err := craftNativeOldWrite(t, m, f, scope, oldID, f.userID, 1); err != nil {
		t.Fatal("the briefly disconnected holder lost its write before expiry:", err)
	}

	// Without its stream nothing renews it: at expires_at it lapses and the
	// ordinary acquire takes it at the next generation.
	clock.now += 2 * time.Second
	took := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`)
	if took.Code != 200 {
		t.Fatal("lapsed lease not acquired", took.Code, took.Body)
	}
	if mine, generation := craftNativeLeaseGeneration(t, took.Body.Bytes()); !mine || generation != "2" {
		t.Fatalf("acquire after expiry did not move the generation: %s", took.Body)
	}
	// The old session's generation is fenced out: write, renewal, release.
	if err := craftNativeOldWrite(t, m, f, scope, oldID, f.userID, 1); err == nil {
		t.Fatal("old session wrote after the lease moved on")
	}
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "renew", `{"generation":"1"}`); w.Code != 409 {
		t.Fatal("old session renewed after the takeover", w.Code, w.Body)
	}
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "release", `{"generation":"1"}`); w.Code != 409 {
		t.Fatal("old session released the new holder", w.Code, w.Body)
	}
	if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "renew", `{"generation":"2"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
}

// A holder whose admission ended (deleted, expired, or from an earlier boot)
// is provably gone: the same person takes the lease at once, at the next
// generation, without waiting for expiry.
func TestCraftNativeLeaseSamePersonReplacesRetiredAdmissionAtOnce(t *testing.T) {
	for _, retire := range []struct {
		name string
		do   func(m *craftNativeHTTP, id string)
	}{
		{"deleted", func(m *craftNativeHTTP, id string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(m.sessionsByID, id)
		}},
		{"expired", func(m *craftNativeHTTP, id string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			_, now, _ := m.clock.Now()
			m.sessionsByID[id].deadline = now
		}},
		{"earlier boot", func(m *craftNativeHTTP, id string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.sessionsByID[id].boot = "an-earlier-boot"
		}},
	} {
		t.Run(retire.name, func(t *testing.T) {
			f, m, owner := craftNativeHTTPFixture(t)
			coeditor := craftNativeProposalPerson(t, f, "retired-coeditor", f.wsID, "write")
			oldToken, oldID := craftNativeIssued(t, m, owner)
			newToken, _ := craftNativeIssued(t, m, owner)
			otherToken, _ := craftNativeIssued(t, m, coeditor)
			if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "acquire", `{}`); w.Code != 200 {
				t.Fatal("first acquire", w.Code, w.Body)
			}
			scope := craftNativeSessionScope(t, m, oldID)
			craftNativeStreamState(m, oldID, false)
			retire.do(m, oldID)
			if w := craftNativeLeaseCall(m, coeditor, otherToken, "native-page", "acquire", `{}`); w.Code != 409 {
				t.Fatal("another person took a retired session's lease", w.Code, w.Body)
			}
			took := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`)
			if took.Code != 200 {
				t.Fatal("retired admission not replaced at once", took.Code, took.Body)
			}
			if mine, generation := craftNativeLeaseGeneration(t, took.Body.Bytes()); !mine || generation != "2" {
				t.Fatalf("takeover did not move the generation: %s", took.Body)
			}
			if err := craftNativeOldWrite(t, m, f, scope, oldID, f.userID, 1); err == nil {
				t.Fatal("retired session wrote after the takeover")
			}
		})
	}
}
