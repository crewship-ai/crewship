package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/design"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/gorilla/websocket"
)

// hookDesignEngine calls hook before every engine run the server makes from now
// on; a non-nil error replaces the run.
func hookDesignEngine(t *testing.T, hook func(design.Request) error) {
	t.Helper()
	real := designRun
	designRun = func(ctx context.Context, request design.Request) (design.Result, error) {
		if err := hook(request); err != nil {
			return design.Result{}, err
		}
		return real(ctx, request)
	}
	t.Cleanup(func() { designRun = real })
}

// duringDesignEngine runs change once, while the first engine run is in
// progress. A change that cannot commit then is reported, not waited for, so
// an engine that runs under the writer fence fails the test, not the suite.
func duringDesignEngine(t *testing.T, f *designAuthorityFixture, statements ...string) *atomic.Int32 {
	t.Helper()
	var runs atomic.Int32
	hookDesignEngine(t, func(design.Request) error {
		if runs.Add(1) != 1 {
			return nil
		}
		done := make(chan error, 1)
		go func() {
			for _, statement := range statements {
				if _, err := f.h.db.ExecContext(context.Background(), statement); err != nil {
					done <- fmt.Errorf("%s: %w", statement, err)
					return
				}
			}
			done <- nil
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("a write waited for the Design engine")
		}
		return nil
	})
	return &runs
}

func designUpsert(id, text string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`[{"op":"upsert","node":{"id":%q,"type":"frame","name":%q,"x":0,"y":0,"width":100,"height":30}}]`, id, text))
}

func (f *designAuthorityFixture) comment(t *testing.T, user string, version int, quote string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, user, "comment", fmt.Sprintf(`{"version":%d,"path":"design.json","selector":"title","quote":%q,"text":"Feedback"}`, version, quote))
}

func (f *designAuthorityFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.h.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *designAuthorityFixture) adminAudits(t *testing.T, user string) int {
	t.Helper()
	return f.count(t, `SELECT count(*) FROM audit_logs WHERE action='design.workspace_admin_accessed' AND user_id=?`, user)
}

func (f *designAuthorityFixture) state(t *testing.T) []byte {
	t.Helper()
	var state []byte
	if err := f.h.db.QueryRow(`SELECT state FROM artifact_design_documents WHERE page_id=?`, f.page).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func designNodeIDs(t *testing.T, state []byte) []string {
	t.Helper()
	result, err := design.Run(t.Context(), design.Request{State: state})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, raw := range result.Nodes {
		var node struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &node); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, node.ID)
	}
	return ids
}

// v2 names its frame SHARED and is shared, v3 names it PRIVATE_SAVED, the live
// document PRIVATE_LIVE; v1 is empty.
func newDesignWorkFixture(t *testing.T) *designAuthorityFixture {
	t.Helper()
	f := newDesignAuthorityFixture(t)
	for _, step := range []struct{ op, body string }{
		{"apply", `{"operations":` + string(designUpsert("title", "SHARED")) + `}`},
		{"share", `{"version":2}`},
		{"apply", `{"operations":` + string(designUpsert("title", "PRIVATE_SAVED")) + `}`},
	} {
		if w := f.call(t, f.owner, step.op, step.body); w.Code != 200 {
			t.Fatal(step.op, w.Code, w.Body)
		}
	}
	f.liveOnly(t, string(designUpsert("title", "PRIVATE_LIVE")))
	return f
}

func (f *designAuthorityFixture) member(t *testing.T, user, level string) {
	t.Helper()
	f.addUser(t, user)
	if w := f.grant(t, user, level); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	f.token(t, user)
}

// The writer fence is global: a slow engine must not stall another workspace.
func TestDesignEngineDoesNotBlockOtherWorkspaces(t *testing.T) {
	for name, operation := range map[string]func(*testing.T, *designAuthorityFixture) func(){
		"edit": func(t *testing.T, f *designAuthorityFixture) func() {
			conn, frame, before := f.dial(t, f.owner), designTestUpdate(t, "edited").Frame, f.revision(t)
			return func() {
				if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
					t.Fatal(err)
				}
				if !f.waitRevisionAbove(t, before) {
					t.Fatal("edit not saved")
				}
			}
		},
		"read": func(t *testing.T, f *designAuthorityFixture) func() {
			return func() {
				if w := f.call(t, f.owner, "get", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "PRIVATE_LIVE") {
					t.Fatal(w.Code, w.Body)
				}
			}
		},
		"export": func(t *testing.T, f *designAuthorityFixture) func() {
			return func() {
				if w := f.export(t, f.owner, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "PRIVATE_SAVED") {
					t.Fatal(w.Code, w.Body)
				}
			}
		},
		"comment": func(t *testing.T, f *designAuthorityFixture) func() {
			return func() {
				if w := f.comment(t, f.owner, 3, "PRIVATE_SAVED"); w.Code != 201 {
					t.Fatal(w.Code, w.Body)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDesignWorkFixture(t)
			mustExec(t, f.h.db, `INSERT INTO workspaces(id,name,slug) VALUES('other-workspace','Other','other-workspace')`)
			run := operation(t, f)
			runs := duringDesignEngine(t, f, `UPDATE workspaces SET name='Changed' WHERE id='other-workspace'`)
			run()
			if runs.Load() != 1 {
				t.Fatalf("engine ran %d times, want 1", runs.Load())
			}
		})
	}
}

// What a reader gets is decided after the engine ran, by the rights and the
// shared version of that moment.
func TestDesignReadChangesDuringEngine(t *testing.T) {
	const pin = `UPDATE artifact_version_heads SET shared_version=1`
	const downgrade = `UPDATE page_grants SET level='read' WHERE subject_id='changed-user'`
	const revoke = `DELETE FROM page_grants WHERE subject_id='changed-user'`
	const revokeToken = `UPDATE cli_tokens SET revoked_at='2026-01-01T00:00:00Z' WHERE user_id='changed-user'`
	for _, tc := range []struct {
		name, level, change string
		code                int
		version             int64
	}{
		{"editor becomes reader", "write", downgrade, 200, 2},
		{"editor revoked", "write", revoke, 404, 0},
		{"reader revoked", "read", revoke, 404, 0},
		{"credential revoked", "write", revokeToken, 403, 0},
		{"shared version moved", "read", pin, 200, 1},
		{"shared version withdrawn", "read", `UPDATE artifact_version_heads SET shared_version=0`, 404, 0},
	} {
		for _, operation := range []string{"read", "export"} {
			t.Run(operation+" "+tc.name, func(t *testing.T) {
				f := newDesignWorkFixture(t)
				f.member(t, "changed-user", tc.level)
				runs := duringDesignEngine(t, f, tc.change)
				var w *httptest.ResponseRecorder
				if operation == "read" {
					w = f.call(t, "changed-user", "get", "")
				} else {
					w = f.export(t, "changed-user", "")
				}
				body := w.Body.String()
				if w.Code != tc.code || strings.Contains(body, "PRIVATE_") || strings.Contains(body, "SHARED") != (tc.version == 2) {
					t.Fatalf("%d %s", w.Code, body)
				}
				if tc.code != 200 {
					if runs.Load() != 1 {
						t.Fatalf("engine ran %d times for a refused request", runs.Load())
					}
					return
				}
				if operation == "export" {
					if got := w.Header().Get("X-Crewship-Design-Version"); got != fmt.Sprint(tc.version) {
						t.Fatalf("exported version %s", got)
					}
					return
				}
				var view struct {
					Version       int64 `json:"version"`
					LatestVersion int64 `json:"latest_version"`
					SharedVersion int64 `json:"shared_version"`
					CanEdit       bool  `json:"can_edit"`
					CanComment    bool  `json:"can_comment"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
					t.Fatal(err)
				}
				if view.Version != tc.version || view.LatestVersion != tc.version || view.SharedVersion != tc.version || view.CanEdit || view.CanComment {
					t.Fatalf("stale metadata: %s", body)
				}
			})
		}
	}
}

// An owner's credential narrowed to reading during the engine run also loses
// the editor-only parts of the response.
func TestDesignReadDropsEditorFieldsWhenNarrowedDuringEngine(t *testing.T) {
	f := newDesignWorkFixture(t)
	mustExec(t, f.h.db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('work-agent',?,'Agent','work-agent')`, f.workspace)
	mustExec(t, f.h.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,visibility) VALUES('work-chat','work-agent',?,?,'private')`, f.workspace, f.owner)
	if w := f.call(t, f.owner, "agent", `{"chat_id":"work-chat"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if w := f.call(t, f.owner, "get", ""); !strings.Contains(w.Body.String(), "work-chat") {
		t.Fatalf("editor response lacks its agent chat: %s", w.Body)
	}
	mustExec(t, f.h.db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id=?`, f.owner)
	duringDesignEngine(t, f, `UPDATE cli_tokens SET scopes='["pages:read"]'`)
	w := f.call(t, f.owner, "get", "")
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "work-chat") || strings.Contains(body, "PRIVATE_") || !strings.Contains(body, `"can_edit":false`) || !strings.Contains(body, `"can_share":false`) {
		t.Fatalf("%d %s", w.Code, body)
	}
}

func TestDesignCommentChangesDuringEngine(t *testing.T) {
	for _, tc := range []struct {
		name, level, change string
		version             int
		quote               string
		code                int
	}{
		{"grant revoked", "comment", `DELETE FROM page_grants WHERE subject_id='changed-user'`, 2, "SHARED", 404},
		{"commenter becomes reader", "comment", `UPDATE page_grants SET level='read' WHERE subject_id='changed-user'`, 2, "SHARED", 403},
		{"editor becomes commenter", "write", `UPDATE page_grants SET level='comment' WHERE subject_id='changed-user'`, 3, "PRIVATE_SAVED", 409},
		{"shared version moved", "comment", `UPDATE artifact_version_heads SET shared_version=3`, 2, "SHARED", 409},
		{"unrelated live edit", "comment", `UPDATE artifact_design_documents SET revision=revision+1`, 2, "SHARED", 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDesignWorkFixture(t)
			f.member(t, "changed-user", tc.level)
			if w := f.call(t, "changed-user", "get", ""); w.Code != 200 {
				t.Fatal(w.Code, w.Body)
			}
			duringDesignEngine(t, f, tc.change)
			w := f.comment(t, "changed-user", tc.version, tc.quote)
			want := 0
			if tc.code == 201 {
				want = 1
			}
			if n := f.count(t, `SELECT count(*) FROM artifact_project_comments WHERE version=?`, tc.version); w.Code != tc.code || n != want {
				t.Fatalf("%d %s, %d comments", w.Code, w.Body, n)
			}
		})
	}
}

// A foreign administrator's access is recorded once, with the released result,
// and not at all when the request ends refused or the engine fails.
func TestDesignAdminAuditBelongsToReleasedResult(t *testing.T) {
	operations := map[string]func(*testing.T, *designAuthorityFixture) int{
		"read":   func(t *testing.T, f *designAuthorityFixture) int { return f.call(t, "admin", "get", "").Code },
		"export": func(t *testing.T, f *designAuthorityFixture) int { return f.export(t, "admin", "").Code },
	}
	for name, operation := range operations {
		for _, outcome := range []string{"released", "recomputed", "demoted", "engine failure"} {
			t.Run(name+" "+outcome, func(t *testing.T) {
				f := newDesignWorkFixture(t)
				writer := journal.NewWriter(f.h.db, newTestLogger(), journal.WriterOptions{ChainKey: []byte("design-work-audit-regression-key"), FlushInterval: time.Hour})
				t.Cleanup(func() { _ = writer.Close() })
				f.h.journal = writer
				var notified atomic.Int64
				writer.AddCommitObserver(func(entries []journal.Entry) { notified.Add(int64(len(entries))) })
				f.addUser(t, "admin")
				mustExec(t, f.h.db, `UPDATE workspace_members SET role='ADMIN' WHERE user_id='admin'`)
				f.token(t, "admin")
				want := 0
				switch outcome {
				case "released":
					want = 1
				case "recomputed":
					want = 1
					duringDesignEngine(t, f, `UPDATE artifact_design_documents SET revision=revision+1`)
				case "demoted":
					duringDesignEngine(t, f, `UPDATE pages SET private_audience=1`, `UPDATE workspace_members SET role='MEMBER' WHERE user_id='admin'`)
				case "engine failure":
					hookDesignEngine(t, func(design.Request) error { return design.ErrUnavailable })
				}
				code := operation(t, f)
				if (code < 300) != (want == 1) || outcome == "engine failure" && code != 503 {
					t.Fatalf("status %d", code)
				}
				chained := f.count(t, `SELECT count(*) FROM journal_entries WHERE json_extract(payload,'$.action')='design.workspace_admin_accessed'`)
				if got := f.adminAudits(t, "admin"); got != want || chained != want || notified.Load() != int64(want) {
					t.Fatalf("audit rows %d, chained %d, notified %d, want %d", got, chained, notified.Load(), want)
				}
			})
		}
	}
}

// The role reads. A comment or an edit through it is refused, changes nothing
// and leaves no record of an access that did not happen.
func TestDesignAdminRoleNeitherCommentsNorEdits(t *testing.T) {
	for name, operation := range map[string]func(*testing.T, *designAuthorityFixture) int{
		"comment": func(t *testing.T, f *designAuthorityFixture) int {
			return f.comment(t, "admin", 3, "PRIVATE_SAVED").Code
		},
		"edit": func(t *testing.T, f *designAuthorityFixture) int {
			k := artifacts.VersionKey{WorkspaceID: f.workspace, PageID: f.page}
			_, err := f.h.designApplyLocked(f.request(t, "admin", http.MethodPost, "/ws", ""), k, design.Request{Operations: designUpsert("admin", "ADMIN")})
			if err != nil {
				w := httptest.NewRecorder()
				designError(w, err)
				return w.Code
			}
			return 200
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDesignWorkFixture(t)
			f.addUser(t, "admin")
			mustExec(t, f.h.db, `UPDATE workspace_members SET role='ADMIN' WHERE user_id='admin'`)
			f.token(t, "admin")
			state, revision := f.state(t), f.revision(t)
			if code := operation(t, f); code != 403 {
				t.Fatalf("status %d, want 403", code)
			}
			if !bytes.Equal(state, f.state(t)) || f.revision(t) != revision || f.adminAudits(t, "admin") != 0 || f.count(t, `SELECT count(*) FROM artifact_project_comments`) != 0 {
				t.Fatal("the refused request left something behind")
			}
		})
	}
}

// A refused edit changes nothing and reaches nobody.
func TestDesignEditRefusedAfterEngine(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		engine       error
		close        int
	}{
		{"grant revoked", `DELETE FROM page_grants WHERE subject_id='changed-user'`, nil, websocket.ClosePolicyViolation},
		{"grant downgraded", `UPDATE page_grants SET level='read' WHERE subject_id='changed-user'`, nil, websocket.ClosePolicyViolation},
		{"storage full", lowFreeDiskSQL, nil, designCloseStorageFull},
		{"engine unavailable", "", design.ErrUnavailable, websocket.CloseInternalServerErr},
		{"engine refuses", "", design.ErrInvalid, designCloseRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDesignWorkFixture(t)
			f.member(t, "changed-user", "write")
			observer, editor := f.dial(t, f.owner), f.dial(t, "changed-user")
			frame := designTestUpdate(t, "refused").Frame
			state, revision := f.state(t), f.revision(t)
			if tc.engine != nil {
				hookDesignEngine(t, func(design.Request) error { return tc.engine })
			} else {
				duringDesignEngine(t, f, tc.change)
			}
			if err := editor.WriteMessage(websocket.BinaryMessage, frame); err != nil {
				t.Fatal(err)
			}
			if code := designCloseCodeOf(t, editor); code != tc.close {
				t.Fatalf("close code %d, want %d", code, tc.close)
			}
			if !bytes.Equal(state, f.state(t)) || f.revision(t) != revision {
				t.Fatal("refused edit changed the Design")
			}
			_ = observer.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			if _, raw, err := observer.ReadMessage(); err == nil {
				t.Fatalf("refused edit was broadcast: %x", raw)
			}
		})
	}
}

// Two editors write at once. Every edit is kept, and a third connection gets
// the updates in the order in which they were saved.
func TestDesignConcurrentEditorsKeepEditsAndOrder(t *testing.T) {
	f := newDesignAuthorityFixture(t)
	f.member(t, "second-editor", "write")
	observer := f.dial(t, f.owner)
	editors := []*websocket.Conn{f.dial(t, f.owner), f.dial(t, "second-editor")}
	const each = 4
	frames, names := map[int][][]byte{}, map[string]string{}
	for e := range editors {
		for i := range each {
			id := fmt.Sprintf("editor-%d-edit-%d", e, i)
			update := designTestUpdate(t, id)
			frames[e] = append(frames[e], update.Frame)
			names[string(update.Frame)] = id
		}
	}
	// The first run waits until both editors have sent everything.
	var mu sync.Mutex
	computed := []string{}
	sent := make(chan struct{})
	hookDesignEngine(t, func(request design.Request) error {
		if id := names[string(request.Frame)]; id != "" {
			<-sent
			mu.Lock()
			computed = append(computed, id)
			mu.Unlock()
		}
		return nil
	})
	revision := f.revision(t)
	for i := range each {
		for e, conn := range editors {
			if err := conn.WriteMessage(websocket.BinaryMessage, frames[e][i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	close(sent)
	observed, seen := []string{}, []byte(nil)
	_ = observer.SetReadDeadline(time.Now().Add(20 * time.Second))
	for len(observed) < each*len(editors) {
		_, raw, err := observer.ReadMessage()
		if err != nil {
			t.Fatalf("observer got %v: %v", observed, err)
		}
		result, err := design.Run(t.Context(), design.Request{State: seen, Frame: raw})
		if err != nil {
			t.Fatal(err)
		}
		before := []string{}
		if seen != nil {
			before = designNodeIDs(t, seen)
		}
		seen = result.State
		for _, id := range designNodeIDs(t, seen) {
			if !slices.Contains(before, id) {
				observed = append(observed, id)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(observed, computed) {
		t.Fatalf("broadcast order %v, saved order %v", observed, computed)
	}
	saved := designNodeIDs(t, f.state(t))
	if len(saved) != each*len(editors) || f.revision(t) != revision+int64(each*len(editors)) {
		t.Fatalf("lost edits: %v at revision %d", saved, f.revision(t))
	}
}

// The room lock covers one process. An edit saved from elsewhere during the
// engine run is merged, and an edit that never gets a stable document is
// refused without being saved.
func TestDesignEditMergesOrConflictsWithForeignWriter(t *testing.T) {
	for _, tc := range []struct {
		name    string
		foreign int
	}{{"one foreign edit", 1}, {"constant foreign edits", designMaxRuns + 5}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDesignAuthorityFixture(t)
			k := artifacts.VersionKey{WorkspaceID: f.workspace, PageID: f.page}
			elsewhere := NewPageHandler(f.h.db, nil, newTestLogger())
			frame := designTestUpdate(t, "own").Frame
			request := f.request(t, f.owner, http.MethodPost, "/ws", "")
			runs := 0
			hookDesignEngine(t, func(r design.Request) error {
				if len(r.Frame) == 0 {
					return nil
				}
				if runs++; runs <= tc.foreign {
					if _, err := elsewhere.designApplyLocked(request, k, design.Request{Operations: designUpsert(fmt.Sprintf("foreign-%d", runs), "x")}); err != nil {
						t.Error(err)
					}
				}
				return nil
			})
			revision := f.revision(t)
			_, err := f.h.designApplyLocked(f.request(t, f.owner, http.MethodPost, "/ws", ""), k, design.Request{Frame: frame})
			ids := designNodeIDs(t, f.state(t))
			if tc.foreign == 1 {
				if err != nil || runs != 2 || f.revision(t) != revision+2 || !slices.Contains(ids, "own") || !slices.Contains(ids, "foreign-1") {
					t.Fatalf("%v after %d runs: %v", err, runs, ids)
				}
				return
			}
			if !errors.Is(err, artifacts.ErrVersionConflict) || runs != designMaxRuns || slices.Contains(ids, "own") || len(ids) != designMaxRuns {
				t.Fatalf("%v after %d runs: %v", err, runs, ids)
			}
		})
	}
}

// A member without the right to create must not occupy an engine process, and
// the early check leaves no trace of its own.
func TestDesignCreateChecksRightsBeforeEngine(t *testing.T) {
	f := newDesignWorkFixture(t)
	var runs atomic.Int32
	hookDesignEngine(t, func(design.Request) error { runs.Add(1); return nil })
	f.member(t, "viewer", "read")
	if _, err := f.h.db.Exec(`UPDATE workspace_members SET role='VIEWER' WHERE user_id='viewer'`); err != nil {
		t.Fatal(err)
	}
	create := func(user, slug string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		f.h.CreateDesign(w, f.request(t, user, "POST", "", fmt.Sprintf(`{"slug":%q,"name":"Board"}`, slug)))
		return w
	}
	before := f.count(t, `SELECT COUNT(*) FROM pages`)
	if w := create("viewer", "refused"); w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
		t.Fatalf("viewer create = %d %s, want refusal", w.Code, w.Body)
	}
	if runs.Load() != 0 {
		t.Errorf("engine ran %d times for a refused create", runs.Load())
	}
	if w := create(f.owner, "allowed"); w.Code != http.StatusCreated {
		t.Fatalf("owner create = %d %s", w.Code, w.Body)
	}
	if after := f.count(t, `SELECT COUNT(*) FROM pages`); after != before+1 || runs.Load() != 1 {
		t.Errorf("pages %d -> %d, engine runs %d; want one new page from one run", before, after, runs.Load())
	}
}
