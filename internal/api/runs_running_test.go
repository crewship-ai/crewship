package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

func getRuns(t *testing.T, f *runsTestFixture, role, query string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	f.h.List(rr, withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/runs?"+query, nil), f.user, f.wsID, role))
	return rr
}

// The view returns the same JSON rows as the list does for its running agent
// runs, names included, and nothing else.
func TestRunHandler_RunningAgentsView(t *testing.T) {
	f := newRunsTestFixture(t)
	now := time.Now().UTC()
	f.emitRunRow(t, "old", "", "USER", now.Add(-48*time.Hour))
	f.emitRunRow(t, "done", "COMPLETED", "USER", now.Add(-3*time.Minute))
	f.emitPipelineRunRow(t, "routine", "", now.Add(-2*time.Minute))
	f.emitRunRow(t, "new", "", "WEBHOOK", now.Add(-time.Minute))

	for _, role := range []string{"OWNER", "MEMBER"} {
		var list, view map[string]json.RawMessage
		for query, into := range map[string]*map[string]json.RawMessage{
			"status=RUNNING&limit=50": &list, "view=running_agents&limit=50": &view,
		} {
			rr := getRuns(t, f, role, query)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", query, rr.Code, rr.Body)
			}
			if err := json.Unmarshal(rr.Body.Bytes(), into); err != nil {
				t.Fatal(err)
			}
		}
		if len(view) != 1 || len(list) != 3 {
			t.Fatalf("keys: view %d, list %d; want data only, and data, stats and pagination", len(view), len(list))
		}
		var listRows, want, got []map[string]any
		if err := json.Unmarshal(list["data"], &listRows); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(view["data"], &got); err != nil {
			t.Fatal(err)
		}
		for _, row := range listRows {
			if row["kind"] == "agent" {
				want = append(want, row)
			}
		}
		if len(listRows) != 3 || len(want) != 2 || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s:\n got %v\nwant %v", role, got, want)
		}
		if got[0]["id"] != "new" || got[0]["agent_slug"] != "tomas" {
			t.Fatalf("first row = %v, want the newest run with its agent", got[0])
		}
	}

	if rr := getRuns(t, f, "OWNER", "view=running_agents&limit=1"); strings.Count(rr.Body.String(), `"agent_id"`) != 1 {
		t.Fatalf("limit ignored: %s", rr.Body)
	}
}

func TestRunHandler_RunningAgentsView_EmptyIsAnArray(t *testing.T) {
	f := newRunsTestFixture(t)
	if rr := getRuns(t, f, "OWNER", "view=running_agents"); strings.TrimSpace(rr.Body.String()) != `{"data":[]}` {
		t.Fatalf("body = %s", rr.Body)
	}
}

func TestRunHandler_RunningAgentsView_Refusals(t *testing.T) {
	f := newRunsTestFixture(t)
	for _, query := range []string{
		"view=other", "view=running_agents&status=RUNNING", "view=running_agents&agent_id=a", "view=running_agents&mission_id=m",
		"view=running_agents&trigger=USER", "view=running_agents&tag=x", "view=running_agents&page=2",
	} {
		if rr := getRuns(t, f, "OWNER", query); rr.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", query, rr.Code)
		}
	}
	rr := httptest.NewRecorder()
	f.h.List(rr, httptest.NewRequest("GET", "/api/v1/runs?view=running_agents", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("without a workspace = %d, want 401", rr.Code)
	}
	if err := f.h.db.Close(); err != nil {
		t.Fatal(err)
	}
	if rr := getRuns(t, f, "OWNER", "view=running_agents"); rr.Code != http.StatusInternalServerError {
		t.Errorf("closed database = %d, want 500", rr.Code)
	}
}

// Through the real router: the view admits exactly whom the list admits, and
// shows each of them the same runs and the same cost fields.
func TestRunHandler_RunningAgentsView_SameAccessAsList(t *testing.T) {
	f := newRunsTestFixture(t)
	db := f.h.db
	execOrFatal(t, db, `INSERT INTO workspaces(id, name, slug) VALUES ('ws-other', 'O', 'ws-other')`)
	for _, row := range [][2]string{{f.wsID, "mine"}, {"ws-other", "theirs"}} {
		execOrFatal(t, db, `INSERT INTO journal_entries(id, workspace_id, ts, entry_type, actor_type, summary, payload, trace_id)
			VALUES (?, ?, ?, 'run.started', 'sidecar', 'r', '{"metadata":{"total_cost_usd":42}}', ?)`,
			row[1], row[0], tsformat.Format(time.Now().UTC()), row[1])
	}
	tokens := map[string]string{"anonymous": ""}
	for _, role := range []string{"ADMIN", "MANAGER", "MEMBER", "VIEWER"} {
		tokens[role] = seedRoleMemberToken(t, db, f.wsID, "u-"+role, role, "runningview"+role)
	}
	tokens["outsider"] = seedRoleMemberToken(t, db, "ws-other", "u-outsider", "OWNER", "runningviewoutsider")
	tokens["restricted"] = seedRoleMemberToken(t, db, f.wsID, "u-restricted", "MEMBER", "runningviewrestricted")
	store := access.Store{DB: db}
	member, err := store.Membership(t.Context(), "u-restricted", f.wsID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Replace(t.Context(), f.user, "u-restricted", f.wsID, "restricted", member,
		[]access.Right{{Kind: "agent", ID: f.agent, Operation: "chat"}}); err != nil {
		t.Fatal(err)
	}
	router, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)

	get := func(token, query string) (int, []runResponse, string) {
		req := httptest.NewRequest("GET", "/api/v1/runs?workspace_id="+f.wsID+"&"+query, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		var body runListResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		return rr.Code, body.Data, rr.Body.String()
	}
	for who, token := range tokens {
		t.Run(who, func(t *testing.T) {
			listCode, list, _ := get(token, "status=RUNNING")
			viewCode, view, body := get(token, "view=running_agents")
			if viewCode != listCode || !reflect.DeepEqual(view, list) {
				t.Fatalf("view = %d %v, list = %d %v", viewCode, view, listCode, list)
			}
			admitted := strings.ToUpper(who) == who
			if admitted != (viewCode == http.StatusOK) {
				t.Fatalf("status = %d: %s", viewCode, body)
			}
			if admitted && (len(view) != 1 || view[0].ID != "mine") {
				t.Fatalf("rows = %v, want only this workspace's run", view)
			}
			if cost := strings.Contains(body, "total_cost_usd"); cost != (who == "ADMIN") {
				t.Fatalf("cost field present = %v: %s", cost, body)
			}
		})
	}
}

// BenchmarkRunningRunsHandler measures the whole handler (query, name lookup,
// JSON) as the bell called it before and calls it now, on about 205k journal
// rows: 2,500 runs with 100 other entries each or 25,000 with 8. Every fifth
// run is a finished routine and the 4 running agent runs are the oldest.
func BenchmarkRunningRunsHandler(b *testing.B) {
	for _, size := range []struct{ runs, noise int }{{2500, 100}, {25000, 8}} {
		db := testutil.MigratedSQLDB(b)
		exec := func(q string, args ...any) {
			if _, err := db.Exec(q, args...); err != nil {
				b.Fatal(err)
			}
		}
		exec(`INSERT INTO workspaces(id, name, slug) VALUES ('ws', 'ws', 'ws')`)
		exec(`INSERT INTO agents(id, workspace_id, name, slug) VALUES ('ag', 'ws', 'Casey', 'casey')`)
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		rows := 0
		add := func(typ, run string, ts time.Time) {
			rows++
			if _, err := tx.Exec(`INSERT INTO journal_entries
				(id, workspace_id, agent_id, ts, entry_type, actor_type, actor_id, summary, payload, trace_id)
				VALUES (?, 'ws', 'ag', ?, ?, 'system', ?, 'x', '{"trigger_type":"USER"}', ?)`,
				fmt.Sprintf("e%d", rows), tsformat.Format(ts), typ, run, run); err != nil {
				b.Fatal(err)
			}
		}
		base := time.Now().UTC().Add(-48 * time.Hour)
		for i := range size.runs {
			run, at := fmt.Sprintf("run%d", i), base.Add(time.Duration(i)*time.Second)
			if i%5 == 4 {
				add("pipeline.run.started", run, at)
				add("pipeline.run.completed", run, at.Add(time.Minute))
				continue
			}
			add("run.started", run, at)
			if i > 3 {
				add("run.completed", run, at.Add(time.Minute))
			}
			for n := range size.noise {
				add([]string{"exec.command", "llm.call"}[n%2], run, at.Add(time.Duration(n)*time.Millisecond))
			}
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
		exec("ANALYZE")
		h := NewRunHandler(db, newTestLogger())
		for _, c := range []struct{ name, query string }{
			{"before", "status=RUNNING&limit=50"}, {"after", "view=running_agents&limit=50"},
		} {
			b.Run(fmt.Sprintf("runs=%d/rows=%d/%s", size.runs, rows, c.name), func(b *testing.B) {
				for range b.N {
					rr := httptest.NewRecorder()
					h.List(rr, withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/runs?"+c.query, nil), "u", "ws", "OWNER"))
					if rr.Code != http.StatusOK || strings.Count(rr.Body.String(), `"agent_slug":"casey"`) != 4 {
						b.Fatalf("%d %s", rr.Code, rr.Body)
					}
				}
			})
		}
	}
}
