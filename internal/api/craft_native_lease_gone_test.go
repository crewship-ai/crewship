package api

import (
	"encoding/json"
	"testing"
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

// A chat-opened document that is opened again gets a new admission. The same
// person's earlier editor whose stream ended is replaced at the next
// generation; a live one is a real conflict and stays busy; another person
// never takes it.
func TestCraftNativeLeaseSamePersonReplacesOnlyEndedSession(t *testing.T) {
	f, m, owner := craftNativeHTTPFixture(t)
	coeditor := craftNativeProposalPerson(t, f, "gone-coeditor", f.wsID, "write")
	oldToken, oldID := craftNativeIssued(t, m, owner)
	newToken, _ := craftNativeIssued(t, m, owner)
	otherToken, _ := craftNativeIssued(t, m, coeditor)
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal("first acquire", w.Code, w.Body)
	}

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

	craftNativeStreamState(m, oldID, false)
	// Another person sees no liveness and never takes the lease.
	read = craftNativeLeaseCall(m, coeditor, otherToken, "native-page", "read", "")
	if live := craftNativeHolderLive(t, read.Body.Bytes()); live != nil {
		t.Fatalf("liveness shown to another person: %s", read.Body)
	}
	if w := craftNativeLeaseCall(m, coeditor, otherToken, "native-page", "acquire", `{}`); w.Code != 409 {
		t.Fatal("another person took an ended session's lease", w.Code, w.Body)
	}

	read = craftNativeLeaseCall(m, owner, newToken, "native-page", "read", "")
	if live := craftNativeHolderLive(t, read.Body.Bytes()); live == nil || *live {
		t.Fatalf("ended session not reported as ended: %s", read.Body)
	}
	took := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`)
	if took.Code != 200 {
		t.Fatal("ended session not replaced", took.Code, took.Body)
	}
	var view struct {
		Mine       bool   `json:"mine"`
		Generation string `json:"generation"`
	}
	if err := json.Unmarshal(took.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Mine || view.Generation != "2" {
		t.Fatalf("takeover did not move the generation: %s", took.Body)
	}
	// The old session's generation is fenced out.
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
