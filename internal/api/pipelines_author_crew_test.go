package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A routine works in the storage and context of its author crew, so the crew
// has to be one of the routine's own workspace, at every door that names it.
func TestRoutineAuthorCrewStaysInItsWorkspace(t *testing.T) {
	rig := newRunArtifactAccessRig(t)
	execOrFatal(t, rig.db, `INSERT INTO workspaces(id,name,slug) VALUES('ws_other','Other','ws-other')`)
	execOrFatal(t, rig.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew_other','ws_other','Other','other')`)
	shared := filepath.Join(rig.h.storagePath, "crews", "crew_other", "shared")
	if err := os.MkdirAll(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "plan.txt"), []byte("other plan"), 0o600); err != nil {
		t.Fatal(err)
	}

	const definition = `{"name":"r","dsl_version":"1.0","steps":[{"id":"s","type":"transform","transform":{"input":"{}","expression":"."}}]}`
	send := func(door, slug, crew string) *httptest.ResponseRecorder {
		body := `{"slug":"` + slug + `","name":"r","definition":` + definition + `,"author_crew_id":"` + crew + `","skip_test_gate":true}`
		call := rig.h.Save
		if door == "import" {
			body = `{"format":"crewship-pipeline-bundle/v1","pipeline":{"slug":"` + slug + `","name":"r","definition":` + definition + `},"author_crew_id":"` + crew + `"}`
			call = rig.h.ImportPipeline
		}
		rr := httptest.NewRecorder()
		call(rr, withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(body)), rig.owner, rig.ws, "OWNER"))
		return rr
	}
	rows := func(query string, args ...any) (n int) {
		t.Helper()
		if err := rig.db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, door := range []string{"save", "import"} {
		t.Run(door, func(t *testing.T) {
			if rr := send(door, door+"-own", rig.crew); rr.Code != http.StatusCreated && rr.Code != http.StatusOK {
				t.Fatalf("own crew: %d %s", rr.Code, rr.Body.String())
			}
			for _, slug := range []string{door + "-new", door + "-own"} {
				if rr := send(door, slug, "crew_other"); rr.Code != http.StatusForbidden {
					t.Errorf("%s with another workspace's crew: %d %s", slug, rr.Code, rr.Body.String())
				}
			}
			if n := rows(`SELECT COUNT(*) FROM pipelines WHERE author_crew_id='crew_other'`); n != 0 {
				t.Errorf("%d routines kept the other crew", n)
			}
		})
	}

	t.Run("run", func(t *testing.T) {
		rig.h.SetRunner(fenceNoopRunner{})
		execOrFatal(t, rig.db, `UPDATE pipelines SET author_crew_id='crew_other' WHERE slug='save-own'`)
		req := withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(`{}`)), rig.owner, rig.ws, "OWNER")
		req.SetPathValue("slug", "save-own")
		rr := httptest.NewRecorder()
		rig.h.Run(rr, req)
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "crew is not in this workspace") {
			t.Errorf("run of a stored routine: %d %s", rr.Code, rr.Body.String())
		}
		if n := rows(`SELECT COUNT(*) FROM pipeline_runs r JOIN pipelines p ON p.id=r.pipeline_id WHERE p.slug='save-own'`); n != 0 {
			t.Errorf("the refused run left %d rows", n)
		}

		// The answer's advice works, and leaves nothing of the other crew behind.
		execOrFatal(t, rig.db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug) VALUES('agent_other','crew_other','ws_other','Other','other')`)
		execOrFatal(t, rig.db, `UPDATE pipelines SET author_agent_id='agent_other' WHERE slug='save-own'`)
		if rr := send("save", "save-own", rig.crew); rr.Code != http.StatusCreated {
			t.Fatalf("save with an own crew: %d %s", rr.Code, rr.Body.String())
		}
		if n := rows(`SELECT COUNT(*) FROM pipelines WHERE slug='save-own' AND author_crew_id=? AND author_agent_id IS NULL`, rig.crew); n != 1 {
			t.Error("the saved routine still names the other crew or its agent")
		}
		req = withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(`{}`)), rig.owner, rig.ws, "OWNER")
		req.SetPathValue("slug", "save-own")
		rr = httptest.NewRecorder()
		if rig.h.Run(rr, req); rr.Code != http.StatusOK {
			t.Errorf("run after the save: %d %s", rr.Code, rr.Body.String())
		}
	})

	// A row saved before the check existed must not read the other crew either.
	t.Run("publish", func(t *testing.T) {
		publisher := NewRoutineArtifactPublisher(rig.db, rig.h.storagePath)
		if err := publisher.PublishRunArtifacts(t.Context(), rig.ws, "crew_other", "access_run", "access_execution",
			`{"artifacts":[{"kind":"file","path":"/crew/shared/plan.txt"},{"kind":"text","label":"Note","content":"kept"}]}`, "available"); err != nil {
			t.Fatal(err)
		}
		if n := rows(`SELECT COUNT(*) FROM pipeline_run_artifacts WHERE label='plan.txt' AND state='unavailable' AND sha256=''`); n != 1 {
			t.Error("the other crew's file was captured")
		}
		if n := rows(`SELECT COUNT(*) FROM pipeline_run_artifacts WHERE label='Note' AND state='available'`); n != 1 {
			t.Error("a text output was lost")
		}
		var id string
		if err := rig.db.QueryRow(`SELECT id FROM pipeline_run_artifacts WHERE label='plan.txt'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if rr := rig.get(rig.owner, "OWNER", "?download="+id); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "other plan") {
			t.Errorf("download: %d %s", rr.Code, rr.Body.String())
		}
	})
}
