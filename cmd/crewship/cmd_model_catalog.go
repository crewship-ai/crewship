package main

import (
	"encoding/json"
	"sort"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// modelCatalogResult is the GET /api/v1/models/catalog payload.
type modelCatalogResult struct {
	Version string         `json:"version" yaml:"version"`
	Source  string         `json:"source" yaml:"source"`
	Catalog map[string]any `json:"catalog" yaml:"catalog"`
}

var modelCatalogCmd = &cobra.Command{
	Use:   "catalog",
	Short: "Show the server's runtime model catalog and its version",
	Long: `Show the model catalog the server validated and serves to clients:
every curated provider with its default and number of models, and the
catalog version. The version changes whenever the catalog does, so a cached
copy can be checked against it.

Use --format json for the full document in the config/models.json format.

Examples:
  crewship model catalog
  crewship model catalog --format json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		resp, err := newAPIClient().Get("/api/v1/models/catalog")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var result modelCatalogResult
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}
		var doc struct {
			Providers map[string]struct {
				Default  string            `json:"default" yaml:"default"`
				LiveOnly bool              `json:"live_only" yaml:"live_only"`
				Models   []json.RawMessage `json:"models" yaml:"models"`
			} `json:"providers" yaml:"providers"`
		}
		raw, _ := json.Marshal(result.Catalog)
		_ = json.Unmarshal(raw, &doc)
		names := make([]string, 0, len(doc.Providers))
		for name := range doc.Providers {
			names = append(names, name)
		}
		sort.Strings(names)
		headers := []string{"PROVIDER", "DEFAULT", "MODELS", "LIVE ONLY", "VERSION"}
		var rows [][]string
		for _, name := range names {
			p := doc.Providers[name]
			rows = append(rows, []string{name, p.Default, strconv.Itoa(len(p.Models)), strconv.FormatBool(p.LiveOnly), result.Version})
		}
		return resolvedFormatter(cmd).Auto(result, headers, rows)
	},
}

func init() {
	modelCmd.AddCommand(modelCatalogCmd)
}
