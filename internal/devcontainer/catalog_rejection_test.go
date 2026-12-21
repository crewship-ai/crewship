package devcontainer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSelectedImageCoversRejectedCatalogUpdate(t *testing.T) {
	const config, mise, runtime = `{"image":"ubuntu:22.04"}`, "", ""
	cli, ok := AdapterCLIFor("CODEX_CLI")
	require.True(t, ok)
	old := func(prior string) *AggregatedRequirements {
		return &AggregatedRequirements{AdapterBinaries: []string{"codex"}, AdapterReleasePolicy: map[string]string{"codex": prior}}
	}
	require.True(t, SelectedImageCovers(&AggregatedRequirements{AdapterBinaries: []string{"codex"}, AdapterReleasePolicy: AdapterReleasePolicy([]string{"codex"})}, "CODEX_CLI", config, mise, runtime), "a current image is covered")

	req := old("0.176.0")
	require.NotEqual(t, cli.Version, "0.176.0")
	require.False(t, SelectedImageCovers(req, "CODEX_CLI", config, mise, runtime), "an outdated image without a rejection needs a build")

	req.CatalogRejected = CatalogRejectionKey(config, mise, runtime, req.AdapterBinaries)
	require.True(t, SelectedImageCovers(req, "CODEX_CLI", config, mise, runtime), "a rejection for the current inputs keeps the selected image")
	require.False(t, SelectedImageCovers(req, "CODEX_CLI", config, `{"tools":{"node":"22"}}`, runtime), "changed inputs retry the build")
	require.False(t, SelectedImageCovers(req, "CODEX_CLI", `{"image":"debian:12"}`, mise, runtime), "changed definition retries the build")
	require.False(t, SelectedImageCovers(req, "GEMINI_CLI", config, mise, runtime), "an adapter the image lacks is never covered")

	unsupported := old("0.152.0")
	unsupported.CatalogRejected = CatalogRejectionKey(config, mise, runtime, unsupported.AdapterBinaries)
	require.False(t, SelectedImageCovers(unsupported, "CODEX_CLI", config, mise, runtime), "a prior release outside the supported range is not kept")
}
