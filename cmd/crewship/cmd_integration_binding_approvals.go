package main

// `crewship integration binding-approvals` — the CLI counterpart of
// GET /api/v1/integrations/binding-approvals: every agent MCP binding of the
// workspace that carries a credential, with its approval state, so an
// OWNER/ADMIN finds the bindings the credentials upgrade left unapproved
// without opening each agent. Read only; OWNER/ADMIN (the server enforces it).

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type integrationBindingApprovalOut struct {
	ID                   string  `json:"id" yaml:"id"`
	AgentID              string  `json:"agent_id" yaml:"agent_id"`
	AgentName            string  `json:"agent_name" yaml:"agent_name"`
	MCPServerID          string  `json:"mcp_server_id" yaml:"mcp_server_id"`
	MCPServerScope       string  `json:"mcp_server_scope" yaml:"mcp_server_scope"`
	ServerName           string  `json:"server_name" yaml:"server_name"`
	ServerDisplay        string  `json:"server_display_name" yaml:"server_display_name"`
	ServerEndpointOrigin string  `json:"server_endpoint_origin" yaml:"server_endpoint_origin"`
	CredentialID         *string `json:"credential_id" yaml:"credential_id"`
	CredentialName       *string `json:"credential_name" yaml:"credential_name"`
	Enabled              bool    `json:"enabled" yaml:"enabled"`
	CredentialApproval   string  `json:"credential_approval" yaml:"credential_approval"`
	CredentialApprovedBy *string `json:"credential_approved_by" yaml:"credential_approved_by"`
}

var intgBindingApprovalsCmd = &cobra.Command{
	Use:   "binding-approvals",
	Short: "List agent MCP bindings that carry a credential, with their approval state",
	Long: `List every agent MCP binding in the workspace that carries a credential,
with whether the credential is served to the MCP server.

Bindings that need an OWNER/ADMIN first: needs_admin_approval (a SEALED
credential or provider login) and origin_not_approved (no OWNER/ADMIN approved
this host for the credential), then not_granted, then legacy. These are
refused until an OWNER/ADMIN saves the binding again with the same credential.

OWNER or ADMIN only.`,
	Example: `  crewship integration binding-approvals
  crewship integration binding-approvals --format json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/integrations/binding-approvals")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		items := []integrationBindingApprovalOut{}
		if err := cli.ReadJSON(resp, &items); err != nil {
			return err
		}
		if items == nil {
			items = []integrationBindingApprovalOut{}
		}
		rows := make([][]string, 0, len(items))
		for _, b := range items {
			cred := "-"
			if b.CredentialName != nil && *b.CredentialName != "" {
				cred = *b.CredentialName
			}
			server := b.ServerDisplay
			if server == "" {
				server = b.ServerName
			}
			origin := b.ServerEndpointOrigin
			if origin == "" {
				origin = "(stdio)"
			}
			rows = append(rows, []string{b.ID, b.AgentName, server, cred, origin, b.CredentialApproval})
		}
		f := resolvedFormatter(cmd)
		return f.AutoHuman(items, func() {
			if len(items) == 0 {
				fmt.Println("No agent MCP binding carries a credential.")
				return
			}
			f.Table([]string{"BINDING ID", "AGENT", "SERVER", "CREDENTIAL", "ORIGIN", "APPROVAL"}, rows)
		})
	},
}

func init() {
	integrationCmd.AddCommand(intgBindingApprovalsCmd)
}
