package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// stubSeedPanels answers the reads and writes seedPageDemo makes for a page
// that nobody has pushed to.
func stubSeedPanels(s *clitest.StubServer, page seeddata.PageDef) {
	def, err := seedPageDefinition(page)
	if err != nil {
		panic(err)
	}
	live := pageWriteFrom(&def)
	path := "/api/v1/pages/" + page.Slug
	s.OnGet(path, func(*http.Request, []byte) (int, []byte, string) {
		raw, _ := json.Marshal(live)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		for _, p := range body["panels"].([]any) {
			p.(map[string]any)["state"] = "never_produced"
		}
		body["pages_version"], body["folder"] = 1, map[string]string{"slug": "existing-demo"}
		raw, _ = json.Marshal(body)
		return 200, raw, "application/json"
	})
	grants := clitest.JSONResponse(200, map[string]any{"grants": []any{}})
	s.OnGet("/api/v1/auth/cli-token/validate", clitest.JSONResponse(200, map[string]string{"user_id": covSeedUserID, "user_email": "demo@crewship.ai"}))
	s.OnGet(path+"/grants", grants)
	s.OnPut(path+"/grants", grants)
	s.OnDelete(path+"/grants", grants)
	for _, panel := range page.Panels {
		s.OnPut(path+"/panels/"+panel.ID+"/data", clitest.JSONResponse(200, map[string]any{"accepted": true}))
	}
}

func seedSampleServer(t *testing.T, wrap ...func(http.Handler) http.Handler) (*cli.Client, *sql.DB, string) {
	t.Helper()
	db := testutil.MigratedDB(t).DB
	const ws, token = "cabcdefghijklmnopqrs", "crewship_cli_pagesamples00000000000000000"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO workspaces(id,name,slug) VALUES(?,'Samples','samples')`, ws)
	exec(`INSERT INTO users(id,email,full_name) VALUES('owner','owner@example.invalid','Owner')`)
	exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m',?,'owner','OWNER')`, ws)
	exec(`INSERT INTO cli_tokens(id,user_id,name,token_hash,created_at) VALUES('t','owner','test',?,datetime('now'))`, sha256HexToken(token))
	for _, crew := range []string{"engineering", "quality", "ops"} {
		exec(`INSERT INTO crews(id,workspace_id,name,slug,network_mode) VALUES(?,?,?,?,'free')`, "crew-"+crew, ws, crew, crew)
		exec(`INSERT INTO crew_members(id,crew_id,user_id) VALUES(?,?,'owner')`, "member-"+crew, "crew-"+crew)
	}
	for _, r := range seeddata.Routines {
		exec(`INSERT INTO pipelines(id,workspace_id,slug,name,author_crew_id,definition_json,definition_hash,status) VALUES(?,?,?,?,?,'{}','h','active')`, "r-"+r.Slug, ws, r.Slug, r.Name, "crew-"+r.CrewSlug)
	}
	// No container, no model and no project storage: the smallest installation.
	router, err := api.NewRouter(db, "this-is-a-32-char-test-secret-pad", slog.New(slog.DiscardHandler), api.WithPageBuildImageLookup(func(context.Context) ([]string, error) { return nil, nil }))
	if err != nil {
		t.Fatal(err)
	}
	var handler http.Handler = router
	for _, w := range wrap {
		handler = w(handler)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return cli.NewClient(srv.URL, token, ws), db, ws
}

func seedOffline(t *testing.T, client *cli.Client) string {
	t.Helper()
	out, err := captureStderrCov(t, func() error { return seedPages(t.Context(), client, false, true) })
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return out
}

// Right after an offline seed every panel has something to show, every panel
// belongs to the producer the catalogue names, and a second seed leaves a
// result, a person's edit and the samples alone.
func TestSeedPages_OfflineSeedLeavesNoPanelEmpty(t *testing.T) {
	client, db, ws := seedSampleServer(t)
	seedOffline(t, client)
	read := func(slug string) *seedLivePage {
		t.Helper()
		live, err := seedReadPage(client, ws, slug)
		if err != nil {
			t.Fatal(err)
		}
		return live
	}
	if n := seedCountGrants(t, db); n != 0 {
		t.Errorf("%d grants left after the seed", n)
	}
	for _, page := range seeddata.Pages {
		live := read(page.Slug)
		for _, p := range page.Panels {
			got := live.panels[p.ID]
			if got.State != "fresh" || len(got.Data) == 0 {
				t.Errorf("%s/%s is %q with %s", page.Slug, p.ID, got.State, got.Data)
			}
			if got.Producer != p.Producer {
				t.Errorf("%s/%s belongs to %s, want %s", page.Slug, p.ID, got.Producer, p.Producer)
			}
			if p.ID != "about" && p.ID != "control" && !strings.Contains(strings.ToLower(string(got.Data)), "sample") {
				t.Errorf("%s/%s does not say that it is a sample: %s", page.Slug, p.ID, got.Data)
			}
		}
	}

	put := func(path string, body any, want int) {
		t.Helper()
		resp, err := client.Put(path, body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("PUT %s = %d, want %d", path, resp.StatusCode, want)
		}
	}
	result := map[string]any{"verdict": "Needs attention", "blocks": []any{}}
	// The rule about who writes a routine's panel is what it was.
	put("/api/v1/pages/demo-sales/panels/finding/data", result, 403)
	put("/api/v1/pages/demo-sales/grants", map[string]any{"subject_type": "user", "subject_id": "owner", "level": "produce", "panels": []string{"finding"}}, 200)
	// Newer data, as a run, the monitor and a person would leave them. Not
	// pushed: the seed has just used up each panel's push interval.
	for _, w := range [][3]string{
		{"demo-sales", "finding", `{"verdict":"Needs attention","blocks":[]}`},
		{"demo-live", "memory", `{"value":77,"unit":"MB"}`},
		{"demo-finance", "about", `{"items":[{"name":"Mine","state":"ok"}]}`},
	} {
		res, err := db.Exec(`INSERT INTO page_panel_data(panel_id,seq,payload_json,produced_at,state)
			SELECT d.panel_id,max(d.seq)+1,?,max(d.produced_at),'ok' FROM page_panel_data d JOIN page_panels pp ON pp.id=d.panel_id JOIN pages p ON p.id=pp.page_id
			WHERE p.slug=? AND pp.panel_id=? GROUP BY d.panel_id`, w[2], w[0], w[1])
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("%s/%s: %d rows", w[0], w[1], n)
		}
	}

	snapshot := func() (out []string) {
		t.Helper()
		rows, err := db.Query(`SELECT json_array(p.page_id,p.panel_id,p.producer_kind,p.producer_ref,(SELECT count(*) FROM page_panel_data d WHERE d.panel_id=p.id),(SELECT count(*) FROM page_versions v WHERE v.page_id=p.page_id)) FROM page_panels p ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			out = append(out, row)
		}
		return out
	}
	before := snapshot()
	seedOffline(t, client)
	if n := seedCountGrants(t, db); n != 1 {
		t.Errorf("%d grants, want the one the owner gave", n)
	}
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("the second seed wrote something:\n%v\n%v", before, after)
	}
}

func seedCountGrants(t *testing.T, db *sql.DB) (n int) {
	t.Helper()
	if err := db.QueryRow(`SELECT count(*) FROM page_grants`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func seedStoryPage(t *testing.T, slug string) seeddata.PageDef {
	t.Helper()
	for _, p := range seeddata.Pages {
		if p.Slug == slug {
			p.Panels = append([]seeddata.PagePanelDef(nil), p.Panels...)
			return p
		}
	}
	t.Fatalf("no page %s", slug)
	return seeddata.PageDef{}
}

func seedPanelStates(t *testing.T, client *cli.Client, ws, slug string) map[string]string {
	t.Helper()
	live, err := seedReadPage(client, ws, slug)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for id, p := range live.panels {
		out[id] = p.State
	}
	return out
}

// The grant names only what the seed is about to fill: a panel somebody gave
// another routine is not in it, and one they deleted does not cost the rest.
func TestSeedPageDemo_GrantCoversOnlyThePanelsToFill(t *testing.T) {
	var asked []string
	client, db, ws := seedSampleServer(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/grants") {
				body, _ := io.ReadAll(r.Body)
				var req struct {
					Panels []string `json:"panels"`
				}
				_ = json.Unmarshal(body, &req)
				asked = append(asked, req.Panels...)
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			next.ServeHTTP(w, r)
		})
	})
	mine := seedStoryPage(t, "demo-sales")
	mine.Panels = slices.DeleteFunc(mine.Panels, func(p seeddata.PagePanelDef) bool { return p.ID == "draft" })
	var want []string
	for i, p := range mine.Panels {
		if p.ID == "finding" {
			mine.Panels[i].Producer = "routine/demo-finance-check"
		} else if !seedOwnerPushes(p) {
			want = append(want, p.ID)
		}
	}
	if err := seedOnePage(client, ws, mine); err != nil {
		t.Fatal(err)
	}
	if n, err := seedPageDemo(client, ws, seedStoryPage(t, "demo-sales")); err != nil || n != len(mine.Panels)-1 {
		t.Fatalf("pushed %d: %v", n, err)
	}
	if !slices.Equal(asked, want) {
		t.Errorf("asked for %v, want %v", asked, want)
	}
	if n := seedCountGrants(t, db); n != 0 {
		t.Errorf("%d grants left", n)
	}
	for id, state := range seedPanelStates(t, client, ws, "demo-sales") {
		if (state == "fresh") == (id == "finding") {
			t.Errorf("%s is %s", id, state)
		}
	}
}

// The server stores the grant and the answer never arrives: the grant goes, the
// script's panel is filled all the same and the next seed fills the rest.
func TestSeedPageDemo_LostGrantAnswerLeavesNoGrant(t *testing.T) {
	lose, stored := true, 0
	client, db, ws := seedSampleServer(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if lose && r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/grants") {
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, r)
				if rec.Code == http.StatusOK {
					stored++
				}
				panic(http.ErrAbortHandler)
			}
			next.ServeHTTP(w, r)
		})
	})
	story := seedStoryPage(t, "demo-sales")
	if err := seedOnePage(client, ws, story); err != nil {
		t.Fatal(err)
	}
	n, err := seedPageDemo(client, ws, story)
	if err == nil || stored == 0 {
		t.Fatalf("the lost answer was not reported (stored %d)", stored)
	}
	if n != 1 || seedPanelStates(t, client, ws, story.Slug)["about"] != "fresh" {
		t.Errorf("pushed %d panels, want the script's one", n)
	}
	if n := seedCountGrants(t, db); n != 0 {
		t.Errorf("%d grants left", n)
	}
	lose = false
	if n, err := seedPageDemo(client, ws, story); err != nil || n != len(story.Panels)-1 {
		t.Fatalf("the next seed pushed %d: %v", n, err)
	}
}

// A produce grant the owner holds is used as far as it reaches and stays, also
// when it names the very panels the seed would ask for.
func TestSeedPageDemo_KeepsAGrantTheOwnerHolds(t *testing.T) {
	client, db, ws := seedSampleServer(t)
	for slug, panels := range map[string][]string{
		"demo-sales":   {"finding"},
		"demo-finance": {"records", "finding", "draft", "outcome", "resolved-records", "proposal"},
	} {
		story := seedStoryPage(t, slug)
		if err := seedOnePage(client, ws, story); err != nil {
			t.Fatal(err)
		}
		own := seedSampleGrant{client: client, wsID: ws, slug: slug, panels: panels, userID: "owner"}
		if err := own.put(); err != nil {
			t.Fatal(err)
		}
		out, err := captureStderrCov(t, func() error {
			n, err := seedPageDemo(client, ws, story)
			if n != len(panels)+1 {
				t.Errorf("%s: pushed %d, want %d", slug, n, len(panels)+1)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "crewship page grants "+slug) {
			t.Errorf("%s: nothing said about the grant: %q", slug, out)
		}
	}
	if n := seedCountGrants(t, db); n != 2 {
		t.Errorf("%d grants, want both", n)
	}
}

// samples.json is what story.py publishes for the shipped catalogue.
func TestStorySamplesMatchTheRoutines(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 not on PATH: %v", err)
	}
	root := t.TempDir()
	for _, name := range []string{"story.py", "catalogue.json", "samples.py", "samples.json"} {
		raw, err := seeddata.StoryFileContent("stories/business/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(python, "-B", filepath.Join(root, "samples.py"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want, err := os.ReadFile(filepath.Join(root, "samples.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := seeddata.StoryFileContent("stories/business/samples.json"); string(got) != string(want) {
		t.Fatal("samples.json is out of date; run samples.py")
	}
}
