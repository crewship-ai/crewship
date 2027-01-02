package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func craftPresenceCall(t *testing.T, m *craftNativeHTTP, hub *documentPresenceHub, ctx context.Context, body string) (int, craftPresenceResponse) {
	t.Helper()
	w := craftPresenceWire(t, m, hub, ctx, body)
	var out craftPresenceResponse
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, out
}

func craftPresenceWire(t *testing.T, m *craftNativeHTTP, hub *documentPresenceHub, ctx context.Context, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/native-page/craft/presence", strings.NewReader(body)).WithContext(ctx)
	r.SetPathValue("slug", "native-page")
	w := httptest.NewRecorder()
	m.presence(hub)(w, r)
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("presence reply cacheable: %q", got)
	}
	return w
}

const craftPresenceTab = `{"client":"tab-00000001"}`

// Read grants show people. Only Edit adds custody information.
func TestCraftPresenceNamesPeopleTheEditorAndTheVersion(t *testing.T) {
	f, m, _, owner, _, _, _ := craftNativeDocumentsFixture(t)
	hub := newDocumentPresenceHub()
	reader := craftNativePreviewPeer(t, f, "read")
	mustExec(t, f.db, `UPDATE users SET full_name='Olga Owner' WHERE id=?`, f.userID)
	mustExec(t, f.db, `UPDATE users SET full_name='Rory Reader' WHERE id='native-preview-read'`)

	code, mine := craftPresenceCall(t, m, hub, owner, craftPresenceTab)
	if code != 200 || len(mine.Peers) != 0 || mine.Editing == nil || !*mine.Editing || mine.Version != "1" {
		t.Fatalf("owner alone: %d %+v", code, mine)
	}
	code, seen := craftPresenceCall(t, m, hub, reader, craftPresenceTab)
	if code != 200 || seen.Editing != nil || seen.Version != "" || len(seen.Peers) != 1 {
		t.Fatalf("reader: %d %+v", code, seen)
	}
	if p := seen.Peers[0]; p.Name != "Olga Owner" || p.Kind != "human" || p.Editing != nil || p.UserID == f.userID || p.Client == "tab-00000001" {
		t.Fatalf("editor not named: %+v", p)
	}
	if _, mine = craftPresenceCall(t, m, hub, owner, craftPresenceTab); len(mine.Peers) != 1 || mine.Peers[0].Name != "Rory Reader" || mine.Peers[0].Editing == nil || *mine.Peers[0].Editing {
		t.Fatalf("reader not listed: %+v", mine)
	}
	// A reader sees no row for a holder without a heartbeat.
	craftPresenceCall(t, m, hub, owner, `{"client":"tab-00000001","leave":true}`)
	if _, seen = craftPresenceCall(t, m, hub, reader, craftPresenceTab); len(seen.Peers) != 0 {
		t.Fatalf("holder without a heartbeat: %+v", seen)
	}
}

func TestCraftPresenceShowsAnAgentHolder(t *testing.T) {
	f, m, owner := craftNativeHTTPFixture(t)
	hub := newDocumentPresenceHub()
	reader := craftNativePreviewPeer(t, f, "read")
	mustExec(t, f.db, `INSERT INTO mooring_edit_leases(page_id,workspace_id,actor_id,session_id,generation,boot_id,expires_ns) VALUES('native-page',?,'agent:presence-agent','native-agent:run',1,'native-http-boot',?)`, f.wsID, int64(time.Minute))
	for i, ctx := range []context.Context{owner, reader} {
		_, seen := craftPresenceCall(t, m, hub, ctx, `{"client":"tab-00000001"}`)
		var agents int
		for _, p := range seen.Peers {
			if p.Kind == "agent" && p.Editing != nil && *p.Editing && p.Name == "Agent" {
				agents++
			}
		}
		if agents != 1-i || (seen.Editing != nil) != (i == 0) {
			t.Fatalf("agent not shown: %+v", seen)
		}
	}
	mustExec(t, f.db, `UPDATE mooring_edit_leases SET expires_ns=1 WHERE page_id='native-page'`)
	if _, seen := craftPresenceCall(t, m, hub, reader, craftPresenceTab); len(seen.Peers) != 1 || seen.Peers[0].Kind != "human" || seen.Peers[0].Editing != nil {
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

func TestCraftNativeReaderStreamFields(t *testing.T) {
	for _, mode := range []string{"reader", "guest", "revoked", "editor", "promoted", "demoted"} {
		t.Run(mode, func(t *testing.T) {
			s := craftNativeSharedOnlyFixture(t)
			ctx := s.owner
			if mode != "editor" {
				level := "read"
				if mode == "demoted" {
					level = "write"
				}
				ctx = craftNativeVersionsUser(t, s.f, "observer", "Observer", true, level)
			}
			if mode == "guest" {
				mustExec(t, s.f.db, "UPDATE workspace_members SET access_mode='restricted' WHERE user_id='observer'")
				if w := craftNativeSessionCall(s.h, ctx); w.Code != 403 && w.Code != 404 {
					t.Fatalf("guest admission: %d", w.Code)
				}
				return
			}
			token, _ := craftNativeIssued(t, s.h, ctx)
			if mode == "reader" {
				w := craftNativeLeaseCall(s.h, ctx, token, "native-page", "read", "")
				var lease craftNativeLeaseResponse
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &lease) != nil || lease.Holder != nil || lease.Generation != nil || lease.ExpiresAt != nil || len(lease.HandoffRequestedBy) != 0 || lease.CanEdit || lease.Mine {
					t.Fatalf("reader lease: %d %s", w.Code, w.Body)
				}
			}
			handoff := &craftagent.HandoffEvent{Type: craftagent.HandoffEventType, App: "wordcraft", PageID: "native-page", Version: "3", BaseVersion: "2", Mode: craftagent.HandoffLease, Tool: "rewrite_paragraph", AgentID: "private-agent", RunID: "private-run", Changes: []craftagent.Change{{Kind: "paragraph", Target: "p:7", Count: 1}}}
			raw, err := json.Marshal(craftagent.Outcome{Status: craftagent.StatusSaved, PageID: "native-page", Version: 3, Editor: handoff})
			if err != nil {
				t.Fatal(err)
			}
			ticks := make(chan time.Time, 1)
			next := craftNativeOpenStreamHandler(t, s.f, ctx, token, func(w http.ResponseWriter, r *http.Request) {
				s.h.eventsOnTick(&craftNativeFrameHook{ResponseWriter: w, event: "lease", after: func() {
					if _, err := s.f.db.Exec(`INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,state,claim_until,base_version,version,outcome) VALUES(?,'native-page','private-run','request','private-agent','rewrite_paragraph',?,'done',0,2,3,?)`, s.f.wsID, strings.Repeat("a", 64), string(raw)); err != nil {
						t.Error(err)
					}
					if mode == "promoted" || mode == "demoted" {
						nextLevel := "read"
						if mode == "promoted" {
							nextLevel = "write"
						}
						if _, err := s.f.db.Exec("UPDATE page_grants SET level=? WHERE page_id='native-page' AND subject_id='observer'", nextLevel); err != nil {
							t.Error(err)
						}
					}
					if mode == "revoked" {
						if _, err := s.f.db.Exec("UPDATE user_sessions SET revoked_at='2026-10-27T00:00:00Z' WHERE user_id='observer'"); err != nil {
							t.Error(err)
						}
					}
					ticks <- time.Now()
				}}, r, ticks)
			})
			first, view := next()
			editor := mode == "editor" || mode == "demoted"
			if first != "lease" || view["can_edit"] != editor {
				t.Fatal(first, view)
			}
			for _, field := range []string{"holder", "generation", "expires_at"} {
				if value, ok := view[field]; !ok || (value != nil) != editor {
					t.Fatalf("wrong %s for %s: %v", field, mode, view)
				}
			}
			event, data := next()
			switch mode {
			case "reader":
				if event != "document_version" || len(data) != 1 || data["version"] != "2" {
					t.Fatalf("reader got %s %v", event, data)
				}
				if event, _ := next(); event != "lease" {
					t.Fatalf("unexpected private update: %s", event)
				}
				mustExec(t, s.f.db, "UPDATE artifact_version_heads SET shared_version=3 WHERE page_id='native-page'")
				ticks <- time.Now()
				if event, _ := next(); event != "lease" {
					t.Fatalf("unchanged pin announced twice: %s", event)
				}
				if event, data := next(); event != "document_version" || len(data) != 1 || data["version"] != "3" {
					t.Fatalf("new shared version: %s %v", event, data)
				}
			case "revoked", "demoted", "promoted":
				if event != "session_retired" {
					t.Fatalf("revoked stream got %s %v", event, data)
				}
			case "editor":
				got, _ := json.Marshal(data)
				want, _ := json.Marshal(handoff)
				if event != craftAgentVersionEvent || !jsonEqualStreamFrame(got, want) {
					t.Fatalf("editor got %s %s", event, got)
				}
			}
		})
	}
}

func jsonEqualStreamFrame(got, want []byte) bool {
	var obj map[string]any
	if json.Unmarshal(want, &obj) != nil {
		return false
	}
	canonical, _ := json.Marshal(obj)
	return string(got) == string(canonical)
}

// A read-only admission stays read-only even when the editor becomes
// available later. A writer can lose Edit between two frames of one batch.
func TestSheetITReaderStreamOperationFields(t *testing.T) {
	s := newSheetITScenario(t)
	s.send("Change B8", true)
	call := s.agent()
	s.acquire(call)
	editor := s.realtimeAdmission()
	setPreview := func(preview bool) {
		d := s.m.documents
		d.mu.Lock()
		defer d.mu.Unlock()
		app := d.applications["gridcraft"]
		app.ChatSheetPreviewOnly = preview
		d.applications["gridcraft"] = app
	}
	setPreview(true)
	w := s.humanRequest(http.MethodPost, `{"chat_id":"`+s.f.a.ChatID+`"}`, "", nil, s.m.human.sessions)
	var reader craftNativeSessionResponse
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &reader) != nil || reader.CanWrite || reader.Generation != "" {
		t.Fatal("preview not admitted", w.Code)
	}
	setPreview(false)
	// Keep a real agent read alive, including the tool request's authority.
	inspect := s.m.config.AgentInspect
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.m.config.AgentInspect = func(ctx context.Context, p CraftNativeDocumentProfile, workbook []byte, query json.RawMessage) (json.RawMessage, error) {
		close(entered)
		select {
		case <-release:
			return inspect(ctx, p, workbook, query)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	go func() {
		defer close(done)
		s.read(call, map[string]any{"command": "cell.get", "params": map[string]any{"sheet": "L", "cell": "B8"}})
	}()
	defer func() { close(release); <-done }()
	select {
	case <-entered:
	case <-done:
		t.Fatal("read ended before inspect")
	case <-time.After(8 * time.Second):
		t.Fatal("inspect not entered")
	}
	scope := craftSheetPresenceScope{page: mooring.EditLeaseScope{WorkspaceID: s.f.a.WorkspaceID, ArtifactID: "sheet-own"}, chat: s.f.a.ChatID}
	active, _ := s.m.human.sheetPresence.observe(scope)
	if len(active) != 1 {
		t.Fatal("missing active read")
	}
	defer s.m.sheetPresence(active[0].ctx, active[0].entry, craftSheetPresenceWrite, []craftSheetRange{{Sheet: "L", A1: "B8"}}).end()
	open := func(token string, ticks chan time.Time) func() (string, map[string]any) {
		return craftNativeOpenStreamHandler(t, s.f.rig, s.human, token, func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("slug", "sheet-own")
			s.m.human.eventsOnTick(&craftNativeFrameHook{ResponseWriter: w, event: "sheet_agent_presence", after: func() { setPreview(true) }}, r, ticks)
		})
	}
	preview := open(reader.SessionToken, nil)
	if event, data := preview(); event != "sheet_agent_presence_snapshot" || !reflect.DeepEqual(data, map[string]any{"operations": []any{}}) {
		t.Fatal(event, data)
	}
	if event, data := preview(); event != "document_version" || len(data) != 1 || data["version"] != "1" {
		t.Fatal(event, data)
	}
	ticks := make(chan time.Time, 1)
	next := open(editor.SessionToken, ticks)
	event, data := next()
	ops, _ := data["operations"].([]any)
	if event != "sheet_agent_presence_snapshot" || len(ops) != 2 {
		t.Fatal(event, data)
	}
	for _, value := range ops {
		op, _ := value.(map[string]any)
		for _, key := range []string{"agent", "run_id", "op_id", "ranges", "phase", "kind", "ttl_ms"} {
			if op[key] == nil {
				t.Fatalf("missing editor field %s", key)
			}
		}
	}
	ticks <- time.Now()
	if event, data := next(); event != "sheet_agent_presence" || data["phase"] != "updated" {
		t.Fatal(event, data)
	}
	if event, data := next(); event != "session_retired" || len(data) != 3 || data["draft"] != "retain" {
		t.Fatal("sent after losing Edit", event, data)
	}
}

func TestCraftPresenceWireByAuthority(t *testing.T) {
	for _, mode := range []string{"read", "comment", "crew", "editor", "cli-read", "demoted", "anonymous", "restricted"} {
		t.Run(mode, func(t *testing.T) {
			s := craftNativeSharedOnlyFixture(t)
			f, m := s.f, s.h
			hub := newDocumentPresenceHub()
			level := "read"
			switch mode {
			case "editor", "cli-read", "demoted":
				level = "write"
			case "comment":
				level = "comment"
			}
			ctx := craftNativePreviewPeer(t, f, level)
			user := UserFromContext(ctx).ID
			switch mode {
			case "cli-read":
				// The person can edit and read the latest version, but this
				// credential may only read. Check both kinds of lease holder.
				bearer := mintIngressScopedToken(t, f.db, user, "presence-editor", "pages:read")
				cli := &AuthUser{ID: user, TokenID: "clt-ingress-scoped-presence-editor"}
				source, err := captureOriginalHumanCredential(t.Context(), f.db, cli, AuthKindCLIToken, bearer)
				if err != nil {
					t.Fatal(err)
				}
				cli.OriginalCredential = source
				ctx = context.WithValue(context.WithValue(ctx, ctxUser, cli), ctxAuthKind, AuthKindCLIToken)
				ctx = auth.WithOriginalCredential(ctx, *source)
			case "anonymous":
				ctx = context.WithValue(t.Context(), ctxWorkspaceID, f.wsID)
			case "restricted":
				mustExec(t, f.db, "UPDATE workspace_members SET access_mode='restricted' WHERE user_id=?", user)
			case "crew":
				mustExec(t, f.db, "UPDATE workspace_members SET role='VIEWER' WHERE user_id=?", user)
				mustExec(t, f.db, `INSERT INTO crews(id,workspace_id,name,slug,network_mode,allowed_domains) VALUES('presence-crew',?,'Presence','presence','free','[]')`, f.wsID)
				mustExec(t, f.db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('presence-member','presence-crew',?)`, user)
				mustExec(t, f.db, `INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,source_sha256,application,state,created_by) VALUES('native-page',?,'presence-crew',?,'wordcraft','ready',?)`, f.wsID, strings.Repeat("a", 64), f.userID)
				ctx = craftNativeHumanAs(t, f, user)
			}
			if mode == "anonymous" || mode == "restricted" {
				w := craftPresenceWire(t, m, hub, ctx, craftPresenceTab)
				if (w.Code != 403 && w.Code != 404) || hub.total != 0 || len(hub.rooms) != 0 || strings.Contains(w.Body.String(), "peers") {
					t.Fatal(w.Code, w.Body, hub.total)
				}
				return
			}
			mustExec(t, f.db, `UPDATE users SET full_name='Olga Owner' WHERE id=?`, f.userID)
			if code, _ := craftPresenceCall(t, m, hub, s.owner, `{"client":"private-tab-111"}`); code != 200 {
				t.Fatal(code)
			}
			check := func(edit, latest, agent bool) string {
				t.Helper()
				w := craftPresenceWire(t, m, hub, ctx, craftPresenceTab)
				var data map[string]any
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil {
					t.Fatal(w.Code, w.Body)
				}
				_, hasEdit := data["editing"]
				if hasEdit != edit || data["shared_version"] != "2" || (data["version"] == "3") != latest || !latest && data["version"] != nil {
					t.Fatal(data)
				}
				peers, ok := data["peers"].([]any)
				if !ok || len(peers) != 1 && !(edit && agent && len(peers) == 2) {
					t.Fatal(data)
				}
				var person string
				foundAgent := false
				for _, raw := range peers {
					p := raw.(map[string]any)
					id, _ := p["user_id"].(string)
					client, _ := p["client"].(string)
					if id == "" || client == "" || id == f.userID || client == "private-tab-111" || strings.Contains(w.Body.String(), "agent:presence-agent") {
						t.Fatal(p)
					}
					if _, ok := p["editing"]; ok != edit {
						t.Fatal(p)
					}
					switch p["kind"] {
					case "human":
						person = id
						if p["name"] != "Olga Owner" || edit && p["editing"] != (!agent) {
							t.Fatal(p)
						}
					case "agent":
						foundAgent = true
						if !edit || p["editing"] != true {
							t.Fatal(p)
						}
					default:
						t.Fatal(p)
					}
				}
				if person == "" || foundAgent != (edit && agent) {
					t.Fatal(data)
				}
				return person
			}
			edit := mode == "editor" || mode == "demoted"
			id := check(edit, edit || mode == "crew" || mode == "cli-read", false)
			if mode == "demoted" {
				mustExec(t, f.db, `UPDATE page_grants SET level='read' WHERE page_id='native-page' AND subject_id=?`, user)
				edit = false
				if check(false, false, false) != id {
					t.Fatal("identity changed on demotion")
				}
			}
			mustExec(t, f.db, `UPDATE mooring_edit_leases SET actor_id='agent:presence-agent',session_id='native-agent:run' WHERE page_id='native-page'`)
			if check(edit, edit || mode == "crew" || mode == "cli-read", true) != id || id == craftPresenceID(documentPresenceRoom(f.wsID, "other-page"), "human", f.userID) {
				t.Fatal("presence identity scope")
			}
		})
	}
}
