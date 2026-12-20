package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
)

func TestCatalogCLIRejectsReplacementBeforePublication(t *testing.T) {
	for _, tc := range []string{"retain", "policy changed", "different definition", "foreign evidence", "unsupported", "unknown", "wrong image", "correct", "explicit pin"} {
		t.Run(tc, func(t *testing.T) {
			config := `{"image":"ubuntu:22.04"}`
			h, ws, crew := covProvRig(t, &covCommitClient{}, config)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := h.db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug,cli_adapter) VALUES('cli-agent',?,?,'CLI','cli','CODEX_CLI')`, ws, crew)
			definition := provisionDefinition{Config: config, Adapters: []string{"CODEX_CLI"}}
			if tc == "explicit pin" {
				definition.Mise = `{"tools":{"codex":"0.152.0"}}`
				exec("UPDATE crews SET mise_config=? WHERE id=?", definition.Mise, crew)
			}
			cli, _ := devcontainer.AdapterCLIFor("CODEX_CLI")
			current := revisionFixture()
			current.CachedImage = current.Requirements.Toolchain.ImageID
			current.Requirements.AdapterBinaries = []string{"codex"}
			current.Requirements.AdapterReleasePolicy = devcontainer.AdapterReleasePolicy([]string{"codex"})
			current.Requirements.Toolchain.Tools[0].Version = "0.178.0"
			old := revisionFixture()
			old.CachedImage = "sha256:" + strings.Repeat("b", 64)
			old.Requirements.Toolchain.ImageID = old.CachedImage
			prior := "0.176.0"
			if tc == "unsupported" {
				prior = "0.152.0"
			}
			old.Requirements.AdapterBinaries = []string{"codex"}
			old.Requirements.AdapterReleasePolicy = map[string]string{"codex": prior}
			old.Requirements.Toolchain.Tools[0].Version = prior
			parsed, err := devcontainer.ParseBytes([]byte(config))
			if err != nil {
				t.Fatal(err)
			}
			hash := current.PreviousCLIHash(parsed, definition.Mise, definition.Adapters, &old.Requirements)
			if tc == "unsupported" {
				if hash != "" {
					t.Fatal("old release outside current bounds")
				}
				hash = "legacy"
			} else if hash == "" {
				t.Fatal("missing old build hash")
			}
			if tc == "policy changed" {
				hash = "old-security-policy"
			}
			oldDefinition := definition
			if tc == "different definition" {
				oldDefinition.Mise = `{"ai_cli_check":"required"}`
			}
			encode := func(v any) string {
				b, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			evidence := encode(old.Requirements.Toolchain)
			if tc == "foreign evidence" {
				evidence = "{}"
			}
			exec(`INSERT INTO environment_revisions(id,workspace_id,crew_id,definition_hash,build_hash,image_id,toolchain_json,created_at) VALUES('old',?,?,?,?,?,?,datetime('now'))`, ws, crew, oldDefinition.hash(), hash, old.CachedImage, evidence)
			exec(`UPDATE crews SET cached_image=?,config_hash=?,cached_requirements=? WHERE id=?`, old.CachedImage, hash, encode(old.Requirements), crew)
			ready := func(want bool) {
				t.Helper()
				_, ok, reason, err := crewImageReady(t.Context(), h.db, crew, ws, func(string) bool { return true })
				if err != nil || ok != want {
					t.Fatalf("ready=%v want %v (%s) %v", ok, want, reason, err)
				}
				_, covered, err := crewImageCoversAdapter(t.Context(), h.db, crew, ws, "CODEX_CLI")
				if err != nil || covered != want {
					t.Fatalf("covered=%v want %v %v", covered, want, err)
				}
			}
			ready(false)
			switch tc {
			case "unknown":
				current.Requirements.Toolchain = nil
			case "wrong image":
				current.Requirements.Toolchain.ImageID = old.CachedImage
			case "correct":
				current.Requirements.Toolchain.Tools[0].Version = cli.Version
			case "explicit pin":
				current.Requirements.Toolchain.Tools[0].Version = "0.152.0"
			}
			_, err = h.saveProvisionResult(t.Context(), crew, ws, definition, current)
			accepted := tc == "correct" || tc == "explicit pin"
			if accepted != (err == nil) {
				t.Fatalf("publication: %v", err)
			}
			if !accepted {
				seen := "0.178.0"
				if tc == "unknown" || tc == "wrong image" {
					seen = "unknown"
				}
				if !strings.Contains(err.Error(), "expected "+cli.Version+", observed "+seen) || !strings.Contains(err.Error(), "rebuild") {
					t.Fatal(err)
				}
			}
			var selected, build string
			var raw sql.NullString
			var count int
			if err := h.db.QueryRow(`SELECT cached_image,config_hash,cached_requirements,(SELECT COUNT(*) FROM environment_revisions WHERE crew_id=?) FROM crews WHERE id=?`, crew, crew).Scan(&selected, &build, &raw, &count); err != nil {
				t.Fatal(err)
			}
			if accepted {
				if selected != current.CachedImage || count != 2 {
					t.Fatal("verified replacement was not published")
				}
				ready(true)
				return
			}
			if selected != old.CachedImage || build != hash || count != 1 {
				t.Fatal("failed upgrade changed selected image or history")
			}
			retained := tc == "retain" || tc == "unknown" || tc == "wrong image"
			ready(retained)
			req := parseCachedRequirements(raw)
			if req.AdapterReleasePolicy["codex"] != prior || devcontainer.ImageCoversAdapter(req, "CODEX_CLI") {
				t.Fatal("old release relabelled")
			}
			if got := devcontainer.SelectedImageCovers(req, "CODEX_CLI", selected, config, definition.Mise, ""); got != retained {
				t.Fatalf("next chat covered=%v", got)
			}
			exec(`UPDATE crews SET devcontainer_config='{"image":"ubuntu:22.04","privileged":true}' WHERE id=?`, crew)
			ready(false)
		})
	}
}

func TestCatalogCLIClaudeCaptureFailure(t *testing.T) {
	h, ws, crew := covProvRig(t, nil, "")
	config := database.EffectiveCrewDevcontainerConfig("", false)
	cli, _ := devcontainer.AdapterCLIFor("CLAUDE_CODE")
	d := provisionDefinition{Config: config, Adapters: []string{cli.Adapter}}
	prev := d
	prev.Config = strings.Replace(config, cli.Version, "2.1.337", 1)
	cfg, err := devcontainer.ParseBytes([]byte(prev.Config))
	if err != nil {
		t.Fatal(err)
	}
	id := "sha256:" + strings.Repeat("a", 64)
	old := devcontainer.AggregatedRequirements{AdapterBinaries: []string{"claude"}, AdapterReleasePolicy: map[string]string{"claude": "2.1.337"},
		Toolchain: &devcontainer.ToolchainInventory{SchemaVersion: 1, Status: "recorded", ImageID: id, Tools: []devcontainer.ToolchainTool{{Binary: "claude", Status: "observed", Version: "2.1.337", Path: "/bin/claude"}}}}
	failed := &devcontainer.CatalogCaptureError{Err: errors.New("Claude probe failed")}
	failed.Inputs.Requirements.AdapterBinaries = []string{"claude"}
	hash := failed.Inputs.PreviousCLIHash(cfg, "", d.Adapters, &old)
	raw, _ := json.Marshal(old)
	inv, _ := json.Marshal(old.Toolchain)
	if _, err = h.db.Exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug,cli_adapter) VALUES('a',?,?,'CLI','cli','CLAUDE_CODE')`, ws, crew); err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`INSERT INTO environment_revisions(id,workspace_id,crew_id,definition_hash,build_hash,image_id,toolchain_json,created_at) VALUES('old',?,?,?,?,?,?,datetime('now'))`, ws, crew, prev.hash(), hash, id, string(inv)); err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`UPDATE crews SET devcontainer_config=NULL,cached_image=?,config_hash=?,cached_requirements=? WHERE id=?`, id, hash, string(raw), crew); err != nil {
		t.Fatal(err)
	}
	if err = h.retainAfterCaptureFailure(t.Context(), crew, ws, d, failed); err != nil {
		t.Fatal(err)
	}
	if _, ready, reason, err := crewImageReady(t.Context(), h.db, crew, ws, nil); err != nil || !ready {
		t.Fatalf("retention: %s %v", reason, err)
	}
}

type failedCatalogBuilder struct{ requiredCheckBuilder }

func (failedCatalogBuilder) Build(context.Context, string, string, func(string)) error {
	return errors.New("catalog check failed")
}

func TestCatalogCLIBuildOnlyFailureKeepsTagWithoutApprovingReuse(t *testing.T) {
	config := `{"image":"` + covLocalRef + `"}`
	h, ws, crew := covProvRig(t, nil, config)
	h.provisioner = devcontainer.NewBuildOnlyProvisioner(failedCatalogBuilder{}, nil, newTestLogger())
	if _, err := h.db.Exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug,cli_adapter) VALUES('a',?,?,'CLI','cli','CODEX_CLI')`, ws, crew); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`UPDATE crews SET cached_image='previous',cached_requirements='{"adapterBinaries":["codex"],"adapterReleasePolicy":{"codex":"0.176.0"}}' WHERE id=?`, crew); err != nil {
		t.Fatal(err)
	}
	job := covJob(crew)
	h.jobs[crew] = job
	h.rateLimiter.running[ws] = 1
	h.runProvisioning(crew, ws, config, "", "", job)
	var image string
	if err := h.db.QueryRow("SELECT cached_image FROM crews WHERE id=?", crew).Scan(&image); err != nil || image != "previous" || job.Status != "failed" || !strings.Contains(job.Error, "catalog check failed") {
		t.Fatalf("image=%s job=%s %v", image, job.Error, err)
	}
	if _, ready, _, err := crewImageReady(t.Context(), h.db, crew, ws, nil); err != nil || ready {
		t.Fatalf("unverified tag ready=%v %v", ready, err)
	}
}
