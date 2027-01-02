package api

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// A catalog-selected CLI whose observed version is unknown or differs from
// the catalog is not published: the build fails naming both versions and the
// selected image and revision history stay as they were. A matching version
// and a customer pin are published.
func TestCatalogCLIVersionCheckedBeforePublication(t *testing.T) {
	for _, tc := range []string{"different", "unknown", "wrong image", "correct", "explicit pin"} {
		t.Run(tc, func(t *testing.T) {
			config := `{"image":"ubuntu:22.04"}`
			h, ws, crew := covProvRig(t, &covCommitClient{}, config)
			mustExec(t, h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,cli_adapter) VALUES('a',?,?,'CLI','cli','CODEX_CLI')`, ws, crew)
			definition := provisionDefinition{Config: config, Adapters: []string{"CODEX_CLI"}}
			if tc == "explicit pin" {
				definition.Mise = `{"tools":{"codex":"0.152.0"}}`
				mustExec(t, h.db, "UPDATE crews SET mise_config=? WHERE id=?", definition.Mise, crew)
			}
			cli, _ := devcontainer.AdapterCLIFor("CODEX_CLI")
			oldImage := "sha256:" + strings.Repeat("b", 64)
			mustExec(t, h.db, `UPDATE crews SET cached_image=?,config_hash='old-hash' WHERE id=?`, oldImage, crew)

			current := revisionFixture()
			current.CachedImage = current.Requirements.Toolchain.ImageID
			current.Requirements.AdapterBinaries = []string{"codex"}
			current.Requirements.AdapterReleasePolicy = devcontainer.AdapterReleasePolicy([]string{"codex"})
			current.Requirements.Toolchain.Tools[0].Version = "0.178.0"
			switch tc {
			case "unknown":
				current.Requirements.Toolchain = nil
			case "wrong image":
				current.Requirements.Toolchain.ImageID = oldImage
			case "correct":
				current.Requirements.Toolchain.Tools[0].Version = cli.Version
			case "explicit pin":
				current.Requirements.Toolchain.Tools[0].Version = "0.152.0"
			}
			_, err := h.saveProvisionResult(t.Context(), crew, ws, definition, current)
			accepted := tc == "correct" || tc == "explicit pin"
			require.Equal(t, accepted, err == nil, "%v", err)

			var selected, build string
			var raw sql.NullString
			var count int
			require.NoError(t, h.db.QueryRow(`SELECT cached_image,config_hash,cached_requirements,(SELECT COUNT(*) FROM environment_revisions WHERE crew_id=?) FROM crews WHERE id=?`, crew, crew).Scan(&selected, &build, &raw, &count))
			if accepted {
				require.Equal(t, current.CachedImage, selected)
				require.Equal(t, 1, count)
				return
			}
			seen := "0.178.0"
			if tc == "unknown" || tc == "wrong image" {
				seen = "unknown"
			}
			require.ErrorContains(t, err, "expected "+cli.Version+", observed "+seen)
			require.ErrorContains(t, err, "rebuild")
			require.Equal(t, oldImage, selected, "a failed version check changed the selected image")
			require.Equal(t, "old-hash", build)
			require.Equal(t, 0, count, "a failed version check added a revision")
		})
	}
}
