package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type missionTemplate struct {
	ID          string  `json:"id" yaml:"id"`
	WorkspaceID string  `json:"workspace_id" yaml:"workspace_id"`
	Name        string  `json:"name" yaml:"name"`
	Description *string `json:"description" yaml:"description"`
	Definition  any     `json:"template_json" yaml:"template_json"`
	Icon        *string `json:"icon" yaml:"icon"`
	Color       *string `json:"color" yaml:"color"`
	Builtin     bool    `json:"is_builtin" yaml:"is_builtin"`
	CreatedAt   string  `json:"created_at" yaml:"created_at"`
	UpdatedAt   string  `json:"updated_at" yaml:"updated_at"`
}

func newMissionTemplateCommand() *cobra.Command {
	group := &cobra.Command{Use: "template", Short: "Inspect mission workflow templates in the current workspace"}
	group.AddCommand(&cobra.Command{Use: "list", Short: "List workflow templates available for mission create", Args: cobra.NoArgs, RunE: missionTemplateList},
		&cobra.Command{Use: "get <id>", Short: "Show a workflow template and its steps", Args: cobra.ExactArgs(1), RunE: missionTemplateGet})
	return group
}

func missionTemplateList(cmd *cobra.Command, _ []string) error {
	c, err := requireAuthAndWorkspace()
	if err != nil {
		return err
	}
	var templates []missionTemplate
	if err := getJSON(c.WithContext(cmd.Context()), "/api/v1/templates", &templates); err != nil {
		return err
	}
	rows := make([][]string, 0, len(templates))
	for _, item := range templates {
		rows = append(rows, []string{item.ID, item.Name, fmt.Sprint(item.Builtin), derefOrDash(item.Description)})
	}
	return resolvedFormatter(cmd).Auto(templates, []string{"ID", "NAME", "BUILT-IN", "DESCRIPTION"}, rows)
}

func readMissionTemplate(c *cli.Client, id string) (missionTemplate, error) {
	var item missionTemplate
	if strings.TrimSpace(id) == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\") {
		return item, apiValidation("expected a workflow template ID")
	}
	if err := getJSON(c, "/api/v1/templates/"+url.PathEscape(id), &item); err != nil {
		return item, err
	}
	if item.ID != id {
		return item, fmt.Errorf("server returned a different workflow template")
	}
	return item, nil
}

func missionTemplateGet(cmd *cobra.Command, args []string) error {
	c, err := requireAuthAndWorkspace()
	if err != nil {
		return err
	}
	item, err := readMissionTemplate(c.WithContext(cmd.Context()), args[0])
	if err != nil {
		return err
	}
	definition, err := json.MarshalIndent(item.Definition, "", "  ")
	if err != nil {
		return err
	}
	return resolvedFormatter(cmd).AutoDetail(item, [][]string{
		{"ID", item.ID}, {"Name", item.Name}, {"Description", derefOrDash(item.Description)}, {"Built-in", fmt.Sprint(item.Builtin)}, {"Workflow", string(definition)},
	})
}
