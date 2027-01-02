package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func craftNativeEndCall(m *craftNativeHTTP, ctx context.Context, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/native-page/craft/sessions/end", nil).WithContext(ctx)
	r.SetPathValue("slug", "native-page")
	r.Header.Set("X-Craft-Session", token)
	w := httptest.NewRecorder()
	m.endSession(w, r)
	return w
}

func craftNativeHolderEnded(t *testing.T, body []byte) bool {
	t.Helper()
	var view struct {
		Holder *struct {
			Ended bool `json:"ended"`
		} `json:"holder"`
	}
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	return view.Holder != nil && view.Holder.Ended
}

// The page closed with unsaved work and said so. Whether the next window was
// opened before the signal or after it, the same person takes the lease at
// once at the next generation; nobody else does, and the lease was not freed.
func TestCraftNativeEndedSessionIsReplacedAtOnceByTheSamePerson(t *testing.T) {
	for _, windowFirst := range []bool{true, false} {
		name := "signal first"
		if windowFirst {
			name = "window first"
		}
		t.Run(name, func(t *testing.T) {
			f, m, owner := craftNativeHTTPFixture(t)
			coeditor := craftNativeProposalPerson(t, f, "end-coeditor", f.wsID, "write")
			otherToken, _ := craftNativeIssued(t, m, coeditor)
			oldToken, oldID := craftNativeIssued(t, m, owner)
			if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "acquire", `{}`); w.Code != 200 {
				t.Fatal(w.Code, w.Body)
			}
			scope := craftNativeSessionScope(t, m, oldID)
			craftNativeStreamState(m, oldID, true)
			var newToken string
			if windowFirst {
				newToken, _ = craftNativeIssued(t, m, owner)
				if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`); w.Code != 409 {
					t.Fatal("took a session that had not ended", w.Code, w.Body)
				}
			}
			if w := craftNativeEndCall(m, owner, oldToken); w.Code != 200 {
				t.Fatal("end refused", w.Code, w.Body)
			}
			if !windowFirst {
				newToken, _ = craftNativeIssued(t, m, owner)
			}
			read := craftNativeLeaseCall(m, owner, newToken, "native-page", "read", "")
			if live := craftNativeHolderLive(t, read.Body.Bytes()); live == nil || *live || !craftNativeHolderEnded(t, read.Body.Bytes()) {
				t.Fatalf("the ended session is not reported to its own person: %s", read.Body)
			}
			// The lease was not released: it still shuts everybody else out.
			read = craftNativeLeaseCall(m, coeditor, otherToken, "native-page", "read", "")
			if craftNativeHolderLive(t, read.Body.Bytes()) != nil || craftNativeHolderEnded(t, read.Body.Bytes()) {
				t.Fatalf("the end was shown to another person: %s", read.Body)
			}
			if w := craftNativeLeaseCall(m, coeditor, otherToken, "native-page", "acquire", `{}`); w.Code != 409 {
				t.Fatal("another person took the ended session's lease", w.Code, w.Body)
			}
			took := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`)
			if took.Code != 200 {
				t.Fatal("the same person still waits for the lapse", took.Code, took.Body)
			}
			if mine, generation := craftNativeLeaseGeneration(t, took.Body.Bytes()); !mine || generation != "2" {
				t.Fatalf("the generation did not move: %s", took.Body)
			}
			if err := craftNativeOldWrite(t, m, f, scope, oldID, f.userID, 1); err == nil {
				t.Fatal("the ended session could still write")
			}
		})
	}
}

// A repeated or late signal carries the old token only: the session that came
// after it keeps its admission, its lease and its generation.
func TestCraftNativeLateEndDoesNotReachTheNextSession(t *testing.T) {
	_, m, owner := craftNativeHTTPFixture(t)
	oldToken, _ := craftNativeIssued(t, m, owner)
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if w := craftNativeEndCall(m, owner, oldToken); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	newToken, _ := craftNativeIssued(t, m, owner)
	if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	for range 2 {
		if w := craftNativeEndCall(m, owner, oldToken); w.Code != 403 {
			t.Fatal("a late signal was accepted", w.Code, w.Body)
		}
	}
	if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "renew", `{"generation":"2"}`); w.Code != 200 {
		t.Fatal("a late signal reached the new session", w.Code, w.Body)
	}
	for _, operation := range []string{"renew", "release"} {
		if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", operation, `{"generation":"1"}`); w.Code != 403 {
			t.Fatal("the ended session could still", operation, w.Code, w.Body)
		}
	}
}

// The same person's other tab holds the lease: ending a tab that only reads
// takes nothing from it.
func TestCraftNativeEndLeavesTheOtherTabAlone(t *testing.T) {
	_, m, owner := craftNativeHTTPFixture(t)
	writer, _ := craftNativeIssued(t, m, owner)
	reader, _ := craftNativeIssued(t, m, owner)
	third, _ := craftNativeIssued(t, m, owner)
	if w := craftNativeLeaseCall(m, owner, writer, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if w := craftNativeEndCall(m, owner, reader); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	read := craftNativeLeaseCall(m, owner, third, "native-page", "read", "")
	if craftNativeHolderEnded(t, read.Body.Bytes()) {
		t.Fatalf("the holder is reported ended: %s", read.Body)
	}
	if w := craftNativeLeaseCall(m, owner, third, "native-page", "acquire", `{}`); w.Code != 409 {
		t.Fatal("the working tab lost its lease", w.Code, w.Body)
	}
	if w := craftNativeLeaseCall(m, owner, writer, "native-page", "renew", `{"generation":"1"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
}

// Editing was handed over before the signal arrived: it ends the old session
// and leaves the new holder as it is.
func TestCraftNativeEndAfterHandoffKeepsTheNewHolder(t *testing.T) {
	f, m, owner := craftNativeHTTPFixture(t)
	coeditor := craftNativeProposalPerson(t, f, "end-handoff", f.wsID, "write")
	oldToken, _ := craftNativeIssued(t, m, owner)
	otherToken, _ := craftNativeIssued(t, m, coeditor)
	nextToken, _ := craftNativeIssued(t, m, owner)
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	request := craftNativeLeaseCall(m, coeditor, otherToken, "native-page", "request", `{}`)
	var asked struct {
		ID string `json:"request_id"`
	}
	if err := json.Unmarshal(request.Body.Bytes(), &asked); err != nil || request.Code != 201 {
		t.Fatal(err, request.Code, request.Body)
	}
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "handoff", `{"generation":"1","request_id":"`+asked.ID+`"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if w := craftNativeEndCall(m, owner, oldToken); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if w := craftNativeLeaseCall(m, owner, nextToken, "native-page", "acquire", `{}`); w.Code != 409 {
		t.Fatal("the signal took the lease from its new holder", w.Code, w.Body)
	}
	if w := craftNativeLeaseCall(m, coeditor, otherToken, "native-page", "renew", `{"generation":"2"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
}

// A save still running: the session is not over, and nothing says it is.
func TestCraftNativeEndIsRefusedWhileAWriteIsUnderWay(t *testing.T) {
	_, m, owner := craftNativeHTTPFixture(t)
	oldToken, _ := craftNativeIssued(t, m, owner)
	newToken, _ := craftNativeIssued(t, m, owner)
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	started, finish, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	save := m.whileWriting(func(http.ResponseWriter, *http.Request) { close(started); <-finish })
	go func() {
		defer close(finished)
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set("X-Craft-Session", oldToken)
		save(httptest.NewRecorder(), r)
	}()
	<-started
	if w := craftNativeEndCall(m, owner, oldToken); w.Code != 409 {
		t.Error("ended during a write", w.Code, w.Body)
	}
	read := craftNativeLeaseCall(m, owner, newToken, "native-page", "read", "")
	if craftNativeHolderEnded(t, read.Body.Bytes()) {
		t.Errorf("reported ended during a write: %s", read.Body)
	}
	if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`); w.Code != 409 {
		t.Error("taken during a write", w.Code, w.Body)
	}
	close(finish)
	<-finished
	if w := craftNativeEndCall(m, owner, oldToken); w.Code != 200 {
		t.Fatal("still refused after the write", w.Code, w.Body)
	}
}

// The old page's stream is still open when the signal arrives: it ends too, at
// once and without a tick, and nothing renews the lease any more. The person's
// other window is told without waiting for its heartbeat.
func TestCraftNativeEndClosesTheOldStreamAndWakesTheNextWindow(t *testing.T) {
	f, m, owner := craftNativeHTTPFixture(t)
	oldToken, oldID := craftNativeIssued(t, m, owner)
	newToken, _ := craftNativeIssued(t, m, owner)
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	closed := make(chan struct{})
	old := craftNativeOpenStreamHandler(t, f, owner, oldToken, func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		m.eventsOnTick(w, r, make(chan time.Time))
	})
	if event, _ := old(); event != "lease" {
		t.Fatal(event)
	}
	next := craftNativeSilentStream(t, f, m, owner, newToken)
	if event, _ := next(); event != "lease" {
		t.Fatal(event)
	}
	if w := craftNativeEndCall(m, owner, oldToken); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the ended session's stream is still open")
	}
	event, view := next()
	holder, _ := view["holder"].(map[string]any)
	if event != "lease" || holder["ended"] != true {
		t.Fatalf("the waiting window was not told: %s %v", event, view)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.live[oldID] || m.streamed[oldID] || m.streamStops[oldID] != nil {
		t.Fatal("the ended stream left its state behind")
	}
}

// Without the signal nothing changes: the closed stream alone proves nothing
// and the lease lapses at its time.
func TestCraftNativeMissingEndStillWaitsForTheLapse(t *testing.T) {
	_, m, owner := craftNativeHTTPFixture(t)
	clock := m.clock.(*collaborationAdmissionTestClock)
	oldToken, oldID := craftNativeIssued(t, m, owner)
	newToken, _ := craftNativeIssued(t, m, owner)
	if w := craftNativeLeaseCall(m, owner, oldToken, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	craftNativeStreamState(m, oldID, false)
	read := craftNativeLeaseCall(m, owner, newToken, "native-page", "read", "")
	if craftNativeHolderEnded(t, read.Body.Bytes()) {
		t.Fatalf("a closed stream is reported as an end: %s", read.Body)
	}
	if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`); w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	clock.now += 16 * time.Second
	if w := craftNativeLeaseCall(m, owner, newToken, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
}

// Only the session's own person with its own token ends it. A request without a
// token, with a made-up one, by somebody else who holds the token, or for
// another page is refused, and the session goes on as if nothing had come.
func TestCraftNativeEndNeedsItsOwnTokenAndPerson(t *testing.T) {
	f, m, owner := craftNativeHTTPFixture(t)
	coeditor := craftNativeProposalPerson(t, f, "end-stranger", f.wsID, "write")
	token, id := craftNativeIssued(t, m, owner)
	if w := craftNativeLeaseCall(m, owner, token, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	end := func(ctx context.Context, slug string, header http.Header) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/"+slug+"/craft/sessions/end", nil).WithContext(ctx)
		r.SetPathValue("slug", slug)
		r.Header = header
		w := httptest.NewRecorder()
		m.endSession(w, r)
		return w
	}
	own := http.Header{"X-Craft-Session": {token}}
	for _, refused := range []struct {
		name   string
		ctx    context.Context
		slug   string
		header http.Header
	}{
		{"no token", owner, "native-page", http.Header{}},
		{"empty token", owner, "native-page", http.Header{"X-Craft-Session": {""}}},
		{"public session id instead of the token", owner, "native-page", http.Header{"X-Craft-Session": {id}}},
		{"another person with the token", coeditor, "native-page", own},
		{"nobody signed in", context.Background(), "native-page", own},
		{"another page", owner, "no-such-page", own},
	} {
		w := end(refused.ctx, refused.slug, refused.header)
		if w.Code < 400 || w.Code >= 500 {
			t.Errorf("%s: %d %s", refused.name, w.Code, w.Body)
		}
		if w := craftNativeLeaseCall(m, owner, token, "native-page", "renew", `{"generation":"1"}`); w.Code != 200 {
			t.Fatalf("%s ended the session: %d %s", refused.name, w.Code, w.Body)
		}
	}
	if w := end(owner, "native-page", own); w.Code != 200 {
		t.Fatal("its own signal was refused", w.Code, w.Body)
	}
}
