package api

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// After a rejected catalog update the crew keeps its selected image and is
// reported ready for the current inputs, so chat does not request the same
// build again. Changed inputs need a build; a successful build clears it.
func TestCatalogRejectionKeepsSelectedRevisionForSameInputs(t *testing.T) {
	config := `{"image":"ubuntu:22.04"}`
	h, ws, crew := covProvRig(t, &covCommitClient{}, config)
	mustExec(t, h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,cli_adapter) VALUES('a',?,?,'CLI','cli','CODEX_CLI')`, ws, crew)
	definition := provisionDefinition{Config: config, Adapters: []string{"CODEX_CLI"}}
	cli, _ := devcontainer.AdapterCLIFor("CODEX_CLI")

	oldImage := "sha256:" + strings.Repeat("b", 64)
	old := devcontainer.AggregatedRequirements{AdapterBinaries: []string{"codex"}, AdapterReleasePolicy: map[string]string{"codex": "0.176.0"}}
	mustExec(t, h.db, `UPDATE crews SET cached_image=?,config_hash='old-hash',cached_requirements=? WHERE id=?`, oldImage, mustJSON(t, old).String(), crew)

	ready := func() bool {
		t.Helper()
		_, ok, reason, err := crewImageReady(t.Context(), h.db, crew, ws, func(string) bool { return true })
		require.NoError(t, err)
		_, covered, err := crewImageCoversAdapter(t.Context(), h.db, crew, ws, "CODEX_CLI")
		require.NoError(t, err)
		require.Equal(t, ok, covered, reason)
		return ok
	}
	require.False(t, ready(), "an outdated image needs a build before any rejection")

	candidate := func(version string) *devcontainer.ProvisionResult {
		r := revisionFixture()
		r.CachedImage = r.Requirements.Toolchain.ImageID
		r.Requirements.AdapterBinaries = []string{"codex"}
		r.Requirements.AdapterReleasePolicy = devcontainer.AdapterReleasePolicy([]string{"codex"})
		r.Requirements.Toolchain.Tools[0].Version = version
		return r
	}
	unread := candidate("")
	unread.Requirements.Toolchain.Status, unread.Requirements.Toolchain.Unread = "unavailable", true
	_, err := h.saveProvisionResult(t.Context(), crew, ws, definition, unread)
	require.ErrorIs(t, err, devcontainer.ErrCLIVersionUnread)
	require.False(t, ready(), "a version that could not be read is no rejection")
	require.Equal(t, "environment setup failed at step save_environment: "+setupfail.KindText(setupfail.Unread), safeSetupError(setupfail.AtStep("save_environment", err)).Error())

	_, err = h.saveProvisionResult(t.Context(), crew, ws, definition, candidate("0.178.0"))
	require.ErrorContains(t, err, "expected "+cli.Version+", observed 0.178.0")
	var rejected *devcontainer.CatalogVersionError
	require.ErrorAs(t, err, &rejected)

	var selected string
	require.NoError(t, h.db.QueryRow(`SELECT cached_image FROM crews WHERE id=?`, crew).Scan(&selected))
	require.Equal(t, oldImage, selected)
	require.True(t, ready(), "the rejected inputs keep the selected revision")

	mustExec(t, h.db, `UPDATE crews SET mise_config='{"tools":{"node":"22"}}' WHERE id=?`, crew)
	require.False(t, ready(), "changed inputs request a new build")
	mustExec(t, h.db, `UPDATE crews SET mise_config=NULL WHERE id=?`, crew)
	require.True(t, ready())

	good := candidate(cli.Version)
	_, err = h.saveProvisionResult(t.Context(), crew, ws, definition, good)
	require.NoError(t, err)
	var raw string
	require.NoError(t, h.db.QueryRow(`SELECT cached_image,cached_requirements FROM crews WHERE id=?`, crew).Scan(&selected, &raw))
	require.Equal(t, good.CachedImage, selected)
	require.NotContains(t, raw, "catalogRejected", "a successful build clears the rejection")
	require.True(t, ready())
}

// A build-only failure of the version check is recorded the same way, and a
// crew's first build, with nothing selected yet, says why the next message
// will try again.
func TestCatalogRejectionAfterBuildAndFirstBuild(t *testing.T) {
	config := `{"image":"ubuntu:22.04"}`
	h, ws, crew := covProvRig(t, &covCommitClient{}, config)
	mustExec(t, h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,cli_adapter) VALUES('a',?,?,'CLI','cli','CODEX_CLI')`, ws, crew)
	definition := provisionDefinition{Config: config, Adapters: []string{"CODEX_CLI"}}

	require.ErrorIs(t, h.recordCatalogRejectionAfterBuild(t.Context(), crew, ws, definition), errNoRevisionToKeep)

	old := devcontainer.AggregatedRequirements{AdapterBinaries: []string{"codex"}, AdapterReleasePolicy: map[string]string{"codex": "0.176.0"}}
	mustExec(t, h.db, `UPDATE crews SET cached_image='crewship-cache:old',cached_requirements=? WHERE id=?`, mustJSON(t, old).String(), crew)
	_, covered, err := crewImageCoversAdapter(t.Context(), h.db, crew, ws, "CODEX_CLI")
	require.NoError(t, err)
	require.False(t, covered)

	require.NoError(t, h.recordCatalogRejectionAfterBuild(t.Context(), crew, ws, definition))
	_, covered, err = crewImageCoversAdapter(t.Context(), h.db, crew, ws, "CODEX_CLI")
	require.NoError(t, err)
	require.True(t, covered, "a build-only rejection keeps the selected image for the same inputs")

	changed := definition
	changed.Mise = `{"tools":{"node":"22"}}`
	require.ErrorIs(t, h.recordCatalogRejectionAfterBuild(t.Context(), crew, ws, changed), errBuildDefinitionChanged)
}
