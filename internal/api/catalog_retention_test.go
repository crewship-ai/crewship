package api

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
)

func seedCLIAdapter(t *testing.T, h *ProvisioningHandler, ws, crew, adapter string) {
	t.Helper()
	mustExec(t, h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,cli_adapter) VALUES('a',?,?,'CLI','cli',?)`, ws, crew, adapter)
}

func seedCLIRevision(t *testing.T, h *ProvisioningHandler, ws, crew string, d provisionDefinition, hash string, req devcontainer.AggregatedRequirements, foreign bool) {
	t.Helper()
	id, inv := req.Toolchain.ImageID, mustJSON(t, req.Toolchain).String()
	if foreign {
		inv = "{}"
	}
	mustExec(t, h.db, `INSERT INTO environment_revisions(id,workspace_id,crew_id,definition_hash,build_hash,image_id,toolchain_json,created_at) VALUES('old',?,?,?,?,?,?,datetime('now'))`, ws, crew, d.hash(), hash, id, inv)
	mustExec(t, h.db, `UPDATE crews SET cached_image=?,config_hash=?,cached_requirements=? WHERE id=?`, id, hash, mustJSON(t, req).String(), crew)
}

func TestCatalogCLIRejectsReplacementBeforePublication(t *testing.T) {
	for _, tc := range []string{"retain", "policy changed", "different definition", "foreign evidence", "unsupported", "unknown", "wrong image", "correct", "explicit pin"} {
		t.Run(tc, func(t *testing.T) {
			config := `{"image":"ubuntu:22.04"}`
			h, ws, crew := covProvRig(t, &covCommitClient{}, config)
			seedCLIAdapter(t, h, ws, crew, "CODEX_CLI")
			definition := provisionDefinition{Config: config, Adapters: []string{"CODEX_CLI"}}
			if tc == "explicit pin" {
				definition.Mise = `{"tools":{"codex":"0.152.0"}}`
				mustExec(t, h.db, "UPDATE crews SET mise_config=? WHERE id=?", definition.Mise, crew)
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
			require.NoError(t, err)
			hash := current.PreviousCLIHash(parsed, definition.Mise, definition.Adapters, &old.Requirements, false)
			if tc == "unsupported" {
				require.Empty(t, hash)
				hash = "legacy"
			}
			require.NotEmpty(t, hash)
			if tc == "policy changed" {
				hash = "old-security-policy"
			}
			oldDefinition := definition
			if tc == "different definition" {
				oldDefinition.Mise = `{"ai_cli_check":"required"}`
			}
			seedCLIRevision(t, h, ws, crew, oldDefinition, hash, old.Requirements, tc == "foreign evidence")
			if tc == "retain" {
				current.Features = []devcontainer.FeatureRecord{{Ref: "fixture", Digest: "old-digest"}}
				mustExec(t, h.db, "UPDATE crews SET resolved_features=? WHERE id=?", mustJSON(t, current.Features).String(), crew)
			}
			ready := func(want bool) {
				t.Helper()
				_, ok, reason, err := crewImageReady(t.Context(), h.db, crew, ws, func(string) bool { return true })
				require.NoError(t, err)
				require.Equal(t, want, ok, reason)
				_, covered, err := crewImageCoversAdapter(t.Context(), h.db, crew, ws, "CODEX_CLI")
				require.NoError(t, err)
				require.Equal(t, want, covered)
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
			require.Equal(t, accepted, err == nil, "%v", err)
			if !accepted {
				seen := "0.178.0"
				if tc == "unknown" || tc == "wrong image" {
					seen = "unknown"
				}
				require.ErrorContains(t, err, "expected "+cli.Version+", observed "+seen)
				require.ErrorContains(t, err, "rebuild")
			}
			var selected, build string
			var raw sql.NullString
			var count int
			require.NoError(t, h.db.QueryRow(`SELECT cached_image,config_hash,cached_requirements,(SELECT COUNT(*) FROM environment_revisions WHERE crew_id=?) FROM crews WHERE id=?`, crew, crew).Scan(&selected, &build, &raw, &count))
			if accepted {
				require.Equal(t, current.CachedImage, selected)
				require.Equal(t, 2, count)
				ready(true)
				return
			}
			if selected != old.CachedImage || build != hash || count != 1 {
				t.Fatal("failed upgrade changed selected image or history")
			}
			retained := tc == "retain" || tc == "unknown" || tc == "wrong image"
			ready(retained)
			req := parseCachedRequirements(raw)
			require.Equal(t, prior, req.AdapterReleasePolicy["codex"])
			require.False(t, devcontainer.ImageCoversAdapter(req, "CODEX_CLI"))
			require.Equal(t, retained, devcontainer.SelectedImageCovers(req, "CODEX_CLI", selected, config, definition.Mise, ""))
			if tc == "retain" {
				current.Features[0].Digest = "new-digest"
				_, err = h.saveProvisionResult(t.Context(), crew, ws, definition, current)
				require.Error(t, err)
				ready(false)
				var removed bool
				require.NoError(t, h.db.QueryRow("SELECT json_type(cached_requirements,'$.retainedCLI') IS NULL FROM crews WHERE id=?", crew).Scan(&removed))
				require.True(t, removed)
			}
			mustExec(t, h.db, `UPDATE crews SET devcontainer_config='{"image":"ubuntu:22.04","privileged":true}' WHERE id=?`, crew)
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
	require.NoError(t, err)
	id := "sha256:" + strings.Repeat("a", 64)
	old := devcontainer.AggregatedRequirements{AdapterBinaries: []string{"claude"}, AdapterReleasePolicy: map[string]string{"claude": "2.1.337"},
		Toolchain: &devcontainer.ToolchainInventory{SchemaVersion: 1, Status: "recorded", ImageID: id, Tools: []devcontainer.ToolchainTool{{Binary: "claude", Status: "observed", Version: "2.1.337", Path: "/bin/claude"}}}}
	failed := &devcontainer.CatalogCaptureError{Err: errors.New("Claude probe failed")}
	failed.Inputs.Requirements.AdapterBinaries = []string{"claude"}
	hash := failed.Inputs.PreviousCLIHash(cfg, "", d.Adapters, &old, true)
	seedCLIAdapter(t, h, ws, crew, cli.Adapter)
	mustExec(t, h.db, "UPDATE crews SET devcontainer_config=NULL WHERE id=?", crew)
	seedCLIRevision(t, h, ws, crew, prev, hash, old, false)
	require.NoError(t, h.retainAfterCaptureFailure(t.Context(), crew, ws, d, failed))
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
	seedCLIAdapter(t, h, ws, crew, "CODEX_CLI")
	mustExec(t, h.db, `UPDATE crews SET cached_image='previous',cached_requirements='{"adapterBinaries":["codex"],"adapterReleasePolicy":{"codex":"0.176.0"}}' WHERE id=?`, crew)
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
