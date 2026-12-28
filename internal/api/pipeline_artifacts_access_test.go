package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type runArtifactAccessRig struct {
	t                *testing.T
	h                *PipelineHandler
	db               *sql.DB
	ws, crew         string
	owner            string
	fileID, textID   string
	publish          func(output string)
	sharedFolderPath string
}

// newRunArtifactAccessRig publishes one file and one text output of a crew's
// routine, and enrolls "inside" (but not "outside") in that crew.
func newRunArtifactAccessRig(t *testing.T) *runArtifactAccessRig {
	t.Helper()
	h, db, owner, ws := runsHandlerRig(t)
	crew := seedTestCrew(t, db, ws)
	seedRunsPipeline(t, db, ws, "access_pipeline", "files")
	seedRunRow(t, db, ws, "access_pipeline", "files", "access_run", "completed")
	execOrFatal(t, db, `UPDATE pipeline_runs SET invoking_user_id=? WHERE id='access_run'`, owner)
	execOrFatal(t, db, `INSERT INTO pipeline_step_executions(id,run_id,step_id,execution_path,attempt,kind,status,started_at)
		VALUES('access_execution','access_run','write','/write',1,'script','completed','2026-12-20T00:00:00Z')`)
	for _, id := range []string{"inside", "outside"} {
		execOrFatal(t, db, `INSERT INTO users(id,email,full_name) VALUES(?,?,?)`, id, id+"@example.test", id)
	}
	execOrFatal(t, db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('cm_inside',?,'inside')`, crew)
	root := t.TempDir()
	h.storagePath = root
	shared := filepath.Join(root, "crews", crew, "shared")
	if err := os.MkdirAll(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "report.txt"), []byte("crew report"), 0o600); err != nil {
		t.Fatal(err)
	}
	rig := &runArtifactAccessRig{t: t, h: h, db: db, ws: ws, crew: crew, owner: owner, sharedFolderPath: shared}
	publisher := NewRoutineArtifactPublisher(db, root)
	rig.publish = func(output string) {
		t.Helper()
		if err := publisher.PublishRunArtifacts(t.Context(), ws, crew, "access_run", "access_execution", output, "available"); err != nil {
			t.Fatal(err)
		}
	}
	rig.publish(`{"artifacts":[
		{"kind":"file","path":"/crew/shared/report.txt","content":"file note"},
		{"kind":"text","label":"Summary","content":"open summary","url":"https://example.test/summary"}]}`)
	for label, id := range map[string]*string{"report.txt": &rig.fileID, "Summary": &rig.textID} {
		if err := db.QueryRow(`SELECT id FROM pipeline_run_artifacts WHERE label=?`, label).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	return rig
}

func (rig *runArtifactAccessRig) get(user, role, query string) *httptest.ResponseRecorder {
	rig.t.Helper()
	req := withWorkspaceUser(httptest.NewRequest("GET", "/artifacts"+query, nil), user, rig.ws, role)
	req.SetPathValue("runId", "access_run")
	rr := httptest.NewRecorder()
	rig.h.RunArtifacts(rr, req)
	return rr
}

func (rig *runArtifactAccessRig) sources(user, role string) map[string]string {
	rig.t.Helper()
	rr := rig.get(user, role, "")
	var page pipelineRunArtifactList
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil || rr.Code != http.StatusOK {
		rig.t.Fatalf("list as %s: %d %v %s", role, rr.Code, err, rr.Body.String())
	}
	out := map[string]string{}
	for _, a := range page.Artifacts {
		out[a.Label] = a.Source
	}
	return out
}

func TestRunArtifacts_FileOutputsFollowCrewAccess(t *testing.T) {
	rig := newRunArtifactAccessRig(t)
	for _, tc := range []struct {
		user, role string
		reach      bool
	}{
		{rig.owner, "OWNER", true},
		{"outside", "ADMIN", true},
		{"inside", "MEMBER", true},
		{"inside", "VIEWER", true},
		{"outside", "MANAGER", false},
		{"outside", "MEMBER", false},
		{"outside", "VIEWER", false},
	} {
		t.Run(tc.user+"/"+tc.role, func(t *testing.T) {
			for query, want := range map[string]string{
				"?download=" + rig.fileID:    "crew report",
				"?artifact_id=" + rig.fileID: "file note",
			} {
				rr := rig.get(tc.user, tc.role, query)
				if tc.reach {
					if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), want) {
						t.Errorf("%s: %d %s", query, rr.Code, rr.Body.String())
					}
					continue
				}
				if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "crew_members_only") {
					t.Errorf("%s: got %d, want 403 crew_members_only", query, rr.Code)
				}
			}
			// Text outputs are part of the run record and stay readable.
			if rr := rig.get(tc.user, tc.role, "?artifact_id="+rig.textID); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "open summary") {
				t.Errorf("text output: %d %s", rr.Code, rr.Body.String())
			}
			sources := rig.sources(tc.user, tc.role)
			wantSource := ""
			if tc.reach {
				wantSource = "/crew/shared/report.txt"
			}
			if got, listed := sources["report.txt"]; !listed || got != wantSource {
				t.Errorf("file source = %q (listed %v), want %q", got, listed, wantSource)
			}
			if sources["Summary"] != "https://example.test/summary" {
				t.Errorf("text source changed: %q", sources["Summary"])
			}
		})
	}
}

// Every spelling of the memory folder is refused, not only the literal prefix.
func TestRunArtifacts_MemoryFolderIsNotPublished(t *testing.T) {
	rig := newRunArtifactAccessRig(t)
	for _, dir := range []string{".memory", "x"} {
		if err := os.MkdirAll(filepath.Join(rig.sharedFolderPath, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(rig.sharedFolderPath, ".memory", "a.md"), []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".memory/a.md", "./.memory/a.md", ".memory//a.md", "x/../.memory/a.md"} {
		t.Run(path, func(t *testing.T) {
			full := "/crew/shared/" + path
			rig.publish(`{"artifacts":[{"kind":"file","path":"` + full + `"}]}`)
			var state, sha string
			if err := rig.db.QueryRow(`SELECT state,sha256 FROM pipeline_run_artifacts WHERE source=?`, full).Scan(&state, &sha); err != nil {
				t.Fatal(err)
			}
			if state != "unavailable" || sha != "" {
				t.Errorf("published: state=%s sha=%q", state, sha)
			}
		})
	}
}

// An output whose crew was never recorded opens for OWNER and ADMIN only, even
// for a member of the routine's crew.
func TestRunArtifacts_UnknownCrewIsOwnerAndAdminOnly(t *testing.T) {
	rig := newRunArtifactAccessRig(t)
	execOrFatal(t, rig.db, `UPDATE pipeline_run_artifacts SET crew_id=NULL`)
	for _, tc := range []struct {
		user, role string
		want       int
	}{{rig.owner, "OWNER", 200}, {"outside", "ADMIN", 200}, {"inside", "MANAGER", 403}, {"inside", "MEMBER", 403}} {
		for _, query := range []string{"?download=" + rig.fileID, "?artifact_id=" + rig.fileID} {
			if rr := rig.get(tc.user, tc.role, query); rr.Code != tc.want {
				t.Errorf("%s %s: got %d, want %d", tc.role, query, rr.Code, tc.want)
			}
		}
		if got := rig.sources(tc.user, tc.role)["report.txt"]; (got != "") != (tc.want == 200) {
			t.Errorf("%s: source %q", tc.role, got)
		}
	}
}

// The row records the crew whose storage was read, also when an accepted step
// takes over the draft of its agent attempt. Other kinds record none.
func TestRunArtifacts_RecordsTheCrewThatWasRead(t *testing.T) {
	rig := newRunArtifactAccessRig(t)
	crewOf := func(id string) string {
		t.Helper()
		var crew string
		if err := rig.db.QueryRow(`SELECT COALESCE(crew_id,'') FROM pipeline_run_artifacts WHERE id=?`, id).Scan(&crew); err != nil {
			t.Fatal(err)
		}
		return crew
	}
	if got := crewOf(rig.fileID); got != rig.crew {
		t.Errorf("file crew = %q, want %q", got, rig.crew)
	}
	if got := crewOf(rig.textID); got != "" {
		t.Errorf("text crew = %q, want none", got)
	}
	execOrFatal(t, rig.db, `INSERT INTO pipeline_step_executions(id,run_id,parent_execution_id,step_id,execution_path,attempt,kind,status,started_at) VALUES
		('step','access_run',NULL,'ask','/ask',1,'agent_run','completed','2026-12-20T00:00:00Z'),
		('attempt','access_run','step','agent','/ask/agent',1,'agent_attempt','completed','2026-12-20T00:00:00Z')`)
	publisher := NewRoutineArtifactPublisher(rig.db, rig.h.storagePath)
	output := `{"artifacts":[{"kind":"file","path":"/crew/shared/report.txt"}]}`
	for _, p := range []struct{ execution, state string }{{"attempt", "draft"}, {"step", "available"}} {
		if err := publisher.PublishRunArtifacts(t.Context(), rig.ws, rig.crew, "access_run", p.execution, output, p.state); err != nil {
			t.Fatal(err)
		}
	}
	var id, state string
	if err := rig.db.QueryRow(`SELECT id,state FROM pipeline_run_artifacts WHERE step_execution_id='attempt'`).Scan(&id, &state); err != nil {
		t.Fatal(err)
	}
	if got := crewOf(id); state != "available" || got != rig.crew {
		t.Errorf("promoted output: state=%s crew=%q", state, got)
	}
}

func TestDeclaredSharedPath(t *testing.T) {
	for path, want := range map[string]string{
		"/crew/shared/report.md":          "report.md",
		"/crew/shared/./a//b.md":          "a/b.md",
		"/crew/shared/x/../report.md":     "report.md",
		"/crew/shared/.memory-notes/a.md": ".memory-notes/a.md",
		"/crew/shared/.memory":            "",
		"/crew/shared/.memory/a.md":       "",
		"/crew/shared/./.memory/a.md":     "",
		"/crew/shared/.memory//a.md":      "",
		"/crew/shared//.memory/a.md":      "",
		"/crew/shared/x/../.memory/a.md":  "",
		"/crew/shared/../../other/a.md":   "",
		"/crew/other/a.md":                "",
		"report.md":                       "",
	} {
		got, ok := declaredSharedPath(path)
		if got != want || ok != (want != "") {
			t.Errorf("%s: got %q %v, want %q", path, got, ok, want)
		}
	}
}
