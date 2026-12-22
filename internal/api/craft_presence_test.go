package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func craftPresenceCall(t *testing.T, m *craftNativeHTTP, hub *documentPresenceHub, ctx context.Context, body string) (int, craftPresenceResponse) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/native-page/craft/presence", strings.NewReader(body)).WithContext(ctx)
	r.SetPathValue("slug", "native-page")
	w := httptest.NewRecorder()
	m.presence(hub)(w, r)
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("presence reply cacheable: %q", got)
	}
	var out craftPresenceResponse
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, out
}

const craftPresenceTab = `{"client":"tab-00000001"}`

// Everyone who may read the document sees who is here and who edits. Only a
// reader of the latest version learns its number.
func TestCraftPresenceNamesPeopleTheEditorAndTheVersion(t *testing.T) {
	f, m, _, owner, _, _, _ := craftNativeDocumentsFixture(t)
	hub := newDocumentPresenceHub()
	reader := craftNativePreviewPeer(t, f, "read")
	mustExec(t, f.db, `UPDATE users SET full_name='Olga Owner' WHERE id=?`, f.userID)
	mustExec(t, f.db, `UPDATE users SET full_name='Rory Reader' WHERE id='native-preview-read'`)

	code, mine := craftPresenceCall(t, m, hub, owner, craftPresenceTab)
	if code != 200 || len(mine.Peers) != 0 || !mine.Editing || mine.Version != "1" {
		t.Fatalf("owner alone: %d %+v", code, mine)
	}
	code, seen := craftPresenceCall(t, m, hub, reader, craftPresenceTab)
	if code != 200 || seen.Editing || seen.Version != "" || len(seen.Peers) != 1 {
		t.Fatalf("reader: %d %+v", code, seen)
	}
	if p := seen.Peers[0]; p.Name != "Olga Owner" || p.Kind != "human" || !p.Editing || p.UserID != f.userID {
		t.Fatalf("editor not named: %+v", p)
	}
	if _, mine = craftPresenceCall(t, m, hub, owner, craftPresenceTab); len(mine.Peers) != 1 || mine.Peers[0].Name != "Rory Reader" || mine.Peers[0].Editing {
		t.Fatalf("reader not listed: %+v", mine)
	}
	// Leaving removes the tab. The open editor still holds the lease and stays named.
	craftPresenceCall(t, m, hub, owner, `{"client":"tab-00000001","leave":true}`)
	if _, seen = craftPresenceCall(t, m, hub, reader, craftPresenceTab); len(seen.Peers) != 1 || !seen.Peers[0].Editing || seen.Peers[0].Name != "Olga Owner" {
		t.Fatalf("holder without a heartbeat: %+v", seen)
	}
}

func TestCraftPresenceShowsAnAgentHolder(t *testing.T) {
	f, m, owner := craftNativeHTTPFixture(t)
	hub := newDocumentPresenceHub()
	reader := craftNativePreviewPeer(t, f, "read")
	mustExec(t, f.db, `INSERT INTO mooring_edit_leases(page_id,workspace_id,actor_id,session_id,generation,boot_id,expires_ns) VALUES('native-page',?,'agent:presence-agent','native-agent:run',1,'native-http-boot',?)`, f.wsID, int64(time.Minute))
	for _, ctx := range []context.Context{owner, reader} {
		_, seen := craftPresenceCall(t, m, hub, ctx, `{"client":"tab-00000001"}`)
		var agents int
		for _, p := range seen.Peers {
			if p.Kind == "agent" && p.Editing && p.Name == "Agent" {
				agents++
			}
		}
		if agents != 1 || seen.Editing {
			t.Fatalf("agent not shown: %+v", seen)
		}
	}
	mustExec(t, f.db, `UPDATE mooring_edit_leases SET expires_ns=1 WHERE page_id='native-page'`)
	if _, seen := craftPresenceCall(t, m, hub, reader, craftPresenceTab); len(seen.Peers) != 1 || seen.Peers[0].Kind != "human" || seen.Peers[0].Editing {
		t.Fatalf("a lapsed lease still edits: %+v", seen)
	}
}

// Losing access removes the person from the list and from the versions.
func TestCraftPresenceEndsWithAccess(t *testing.T) {
	f, m, _, owner, _, _, _ := craftNativeDocumentsFixture(t)
	hub := newDocumentPresenceHub()
	writer := craftNativePreviewPeer(t, f, "write")
	if code, seen := craftPresenceCall(t, m, hub, writer, craftPresenceTab); code != 200 || seen.Version != "1" {
		t.Fatalf("writer: %d %+v", code, seen)
	}
	if _, seen := craftPresenceCall(t, m, hub, owner, craftPresenceTab); len(seen.Peers) != 1 {
		t.Fatalf("writer not listed: %+v", seen)
	}
	mustExec(t, f.db, `DELETE FROM page_grants WHERE page_id='native-page' AND subject_id='native-preview-write'`)
	if code, seen := craftPresenceCall(t, m, hub, writer, craftPresenceTab); code != 404 || len(seen.Peers) != 0 || seen.Version != "" {
		t.Fatalf("revoked writer still served: %d %+v", code, seen)
	}
	if _, seen := craftPresenceCall(t, m, hub, owner, craftPresenceTab); len(seen.Peers) != 0 {
		t.Fatalf("revoked writer still listed: %+v", seen)
	}
}

// A database that does not answer is not an ended access: the caller is asked to
// come back, learns nothing, and is not removed.
func TestCraftPresenceAsksAgainWhenTheDatabaseDoesNotAnswer(t *testing.T) {
	f, m, owner := craftNativeHTTPFixture(t)
	hub := newDocumentPresenceHub()
	writer := craftNativePreviewPeer(t, f, "write")
	if code, _ := craftPresenceCall(t, m, hub, writer, craftPresenceTab); code != 200 {
		t.Fatal(code)
	}
	mustExec(t, f.db, `ALTER TABLE mooring_edit_leases RENAME TO mooring_edit_leases_away`)
	if code, seen := craftPresenceCall(t, m, hub, writer, craftPresenceTab); code != 503 || len(seen.Peers) != 0 {
		t.Fatalf("a failed read: %d %+v", code, seen)
	}
	mustExec(t, f.db, `ALTER TABLE mooring_edit_leases_away RENAME TO mooring_edit_leases`)
	if code, seen := craftPresenceCall(t, m, hub, owner, craftPresenceTab); code != 200 || len(seen.Peers) != 1 {
		t.Fatalf("the writer was removed: %d %+v", code, seen)
	}
	ended, cancel := context.WithCancel(writer)
	cancel()
	if code, _ := craftPresenceCall(t, m, hub, ended, craftPresenceTab); code != 503 {
		t.Fatalf("an interrupted read: %d", code)
	}
}

func TestCraftPresenceRefusesPrivateOutputAndBadInput(t *testing.T) {
	f, m, owner := craftNativeHTTPFixture(t)
	hub := newDocumentPresenceHub()
	for _, body := range []string{``, `{}`, `{"client":"short"}`, `{"client":"tab-00000001","name":"Someone"}`, craftPresenceTab + `{}`} {
		if code, _ := craftPresenceCall(t, m, hub, owner, body); code != 400 {
			t.Errorf("%q: %d", body, code)
		}
	}
	writer := craftNativePreviewPeer(t, f, "write")
	mustExec(t, f.db, `UPDATE pages SET private_audience=1 WHERE id='native-page'`)
	if code, _ := craftPresenceCall(t, m, hub, writer, craftPresenceTab); code != 404 {
		t.Fatalf("private output shows presence to another person: %d", code)
	}
	if code, _ := craftPresenceCall(t, m, hub, owner, craftPresenceTab); code != 200 {
		t.Fatalf("custodian refused: %d", code)
	}
	m.enabled = false
	if code, _ := craftPresenceCall(t, m, hub, owner, craftPresenceTab); code != 503 {
		t.Fatalf("disabled: %d", code)
	}
}

// craftNativeSilentStream never ticks, so a frame after the first one can only
// come from a wake.
func craftNativeSilentStream(t *testing.T, f *pagesTransferRig, m *craftNativeHTTP, ctx context.Context, token string) func() (string, map[string]any) {
	t.Helper()
	return craftNativeOpenStreamHandler(t, f, ctx, token, func(w http.ResponseWriter, r *http.Request) {
		m.eventsOnTick(w, r, make(chan time.Time))
	})
}

func TestCraftNativeHumanSaveWakesOtherEditors(t *testing.T) {
	f, m, d, ctx, token, _, body := craftNativeDocumentsFixture(t)
	other, _ := craftNativeIssued(t, m, ctx)
	next := craftNativeSilentStream(t, f, m, ctx, other)
	if event, _ := next(); event != "lease" {
		t.Fatal(event)
	}
	if w := craftNativeDocumentCall(t, d, ctx, token, "save", body); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if event, _ := next(); event != "lease" {
		t.Fatalf("a saved version did not wake the reader: %s", event)
	}
}

// craftNativeWakeAfterRevocation ends the person's sessions and then wakes
// their silent stream: only the end may follow, never another live frame.
func craftNativeWakeAfterRevocation(t *testing.T, f *pagesTransferRig, m *craftNativeHTTP, ctx context.Context, token, user string, scope mooring.EditLeaseScope, first string) {
	t.Helper()
	ended := make(chan struct{})
	next := craftNativeOpenStreamHandler(t, f, ctx, token, func(w http.ResponseWriter, r *http.Request) {
		defer close(ended)
		r.SetPathValue("slug", "@"+scope.ArtifactID)
		m.eventsOnTick(w, r, make(chan time.Time))
	})
	if event, _ := next(); event != first {
		t.Fatalf("first frame: %s", event)
	}
	mustExec(t, f.db, `UPDATE user_sessions SET revoked_at='2026-10-27T00:00:00Z' WHERE user_id=?`, user)
	m.agentVersions.signal(scope)
	if event, data := next(); event != "session_retired" || data["delivery"] != "stopped" {
		t.Fatalf("a wake after the revocation delivered %s %v", event, data)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream stayed open after the revocation")
	}
}

func TestCraftNativeWakeAfterRevocationDeliversNothingLive(t *testing.T) {
	t.Run("document", func(t *testing.T) {
		f, m, ctx := craftNativeHTTPFixture(t)
		token, _ := craftNativeIssued(t, m, ctx)
		craftNativeWakeAfterRevocation(t, f, m, ctx, token, f.userID, mooring.EditLeaseScope{WorkspaceID: f.wsID, ArtifactID: "native-page"}, "lease")
	})
	t.Run("Sheet in a chat", func(t *testing.T) {
		s := newSheetITScenario(t)
		s.send("Change B8", true)
		admission := s.realtimeAdmission()
		craftNativeWakeAfterRevocation(t, s.f.rig, s.m.human, s.human, admission.SessionToken, s.f.a.HumanUserID,
			mooring.EditLeaseScope{WorkspaceID: s.f.a.WorkspaceID, ArtifactID: "sheet-own"}, "sheet_agent_presence_snapshot")
	})
}

// craftNativeFrameHook runs once, right after the named frame was written.
type craftNativeFrameHook struct {
	http.ResponseWriter
	event string
	after func()
	once  sync.Once
}

func (w *craftNativeFrameHook) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *craftNativeFrameHook) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if strings.HasPrefix(string(p), "event: "+w.event+"\n") {
		w.once.Do(w.after)
	}
	return n, err
}

// One pass of a stream can send several frames. Authority that ends after the
// first one also stops the agent version waiting behind it.
func TestCraftNativeRevocationBetweenFramesStopsTheAgentVersion(t *testing.T) {
	run := func(t *testing.T, f *pagesTransferRig, m *craftNativeHTTP, ctx context.Context, token, user, page, first string, revoke bool) {
		outcome, err := json.Marshal(craftagent.Outcome{Status: craftagent.StatusSaved, PageID: page, Version: 2,
			Editor: &craftagent.HandoffEvent{Type: craftagent.HandoffEventType, PageID: page, Version: "2", BaseVersion: "1", Mode: craftagent.HandoffLease}})
		if err != nil {
			t.Fatal(err)
		}
		next := craftNativeOpenStreamHandler(t, f, ctx, token, func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("slug", "@"+page)
			m.eventsOnTick(&craftNativeFrameHook{ResponseWriter: w, event: first, after: func() {
				if _, err := f.db.Exec(`INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,state,claim_until,base_version,version,outcome)
					VALUES(?,?,'run','between-frames','agent','craft_sheet_apply',?,'done',0,1,2,?)`, f.wsID, page, strings.Repeat("a", 64), string(outcome)); err != nil {
					t.Error(err)
				}
				if revoke {
					if _, err := f.db.Exec(`UPDATE user_sessions SET revoked_at='2026-10-27T00:00:00Z' WHERE user_id=?`, user); err != nil {
						t.Error(err)
					}
				}
			}}, r, make(chan time.Time))
		})
		if event, _ := next(); event != first {
			t.Fatalf("first frame: %s", event)
		}
		want := craftAgentVersionEvent
		if revoke {
			want = "session_retired"
		}
		if event, data := next(); event != want {
			t.Fatalf("after %s: %s %v, want %s", first, event, data, want)
		}
	}
	for name, revoke := range map[string]bool{"access holds": false, "access ended": true} {
		t.Run("document, "+name, func(t *testing.T) {
			f, m, ctx := craftNativeHTTPFixture(t)
			token, _ := craftNativeIssued(t, m, ctx)
			run(t, f, m, ctx, token, f.userID, "native-page", "lease", revoke)
		})
		t.Run("Sheet in a chat, "+name, func(t *testing.T) {
			s := newSheetITScenario(t)
			s.send("Change B8", true)
			admission := s.realtimeAdmission()
			run(t, s.f.rig, s.m.human, s.human, admission.SessionToken, s.f.a.HumanUserID, "sheet-own", "sheet_agent_presence_snapshot", revoke)
		})
	}
}

func TestCraftNativeTakeoverRequestWakesTheHolder(t *testing.T) {
	f, m, ctx := craftNativeHTTPFixture(t)
	holder, _ := craftNativeIssued(t, m, ctx)
	asking, _ := craftNativeIssued(t, m, ctx)
	if w := craftNativeLeaseCall(m, ctx, holder, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	next := craftNativeSilentStream(t, f, m, ctx, holder)
	next()
	if w := craftNativeLeaseCall(m, ctx, asking, "native-page", "request", `{}`); w.Code != 201 {
		t.Fatal(w.Code, w.Body)
	}
	if _, view := next(); len(view["handoff_requested_by"].([]any)) != 1 {
		t.Fatalf("holder not asked: %v", view)
	}
}

// Two people ask at once and both hand-overs are sent: one editor gets the
// lease, the other answer is refused.
func TestCraftNativeConcurrentTakeoversHaveOneWinner(t *testing.T) {
	_, m, ctx := craftNativeHTTPFixture(t)
	holder, _ := craftNativeIssued(t, m, ctx)
	first, _ := craftNativeIssued(t, m, ctx)
	second, _ := craftNativeIssued(t, m, ctx)
	if w := craftNativeLeaseCall(m, ctx, holder, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	asking := []string{first, second}
	bodies := make([]string, 2)
	for i, token := range asking {
		w := craftNativeLeaseCall(m, ctx, token, "native-page", "request", `{}`)
		var receipt map[string]string
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil {
			t.Fatal(w.Code, w.Body)
		}
		raw, _ := json.Marshal(receipt)
		bodies[i] = string(raw)
	}
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = craftNativeLeaseCall(m, ctx, holder, "native-page", "handoff", bodies[i]).Code
		}()
	}
	wg.Wait()
	won, owners := 0, 0
	for i, token := range asking {
		var view map[string]any
		w := craftNativeLeaseCall(m, ctx, token, "native-page", "read", `{}`)
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		if codes[i] == 200 {
			won++
		}
		if view["mine"] == true {
			owners++
			if codes[i] != 200 || view["generation"] != "2" {
				t.Errorf("lease moved without its answer: %v %v", codes, view)
			}
		}
	}
	if won != 1 || owners != 1 {
		t.Fatalf("handoffs %v, owners %d", codes, owners)
	}
}
