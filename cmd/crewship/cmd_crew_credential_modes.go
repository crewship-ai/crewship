package main

// `crewship crew credential-modes` — the CLI counterpart of
// GET /api/v1/crews/{crewId}/credential-modes: how each credential the crew's
// agents would receive is delivered (protected, exception or refused), so an
// admin sees before a run what will fail it. Read only.

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type crewCredentialModeExceptionOut struct {
	Reason     string `json:"reason" yaml:"reason"`
	ApprovedBy string `json:"approved_by" yaml:"approved_by"`
	ApprovedAt string `json:"approved_at" yaml:"approved_at"`
}

type crewCredentialModeOut struct {
	CredentialID           string                          `json:"credential_id" yaml:"credential_id"`
	Name                   string                          `json:"name" yaml:"name"`
	Type                   string                          `json:"type" yaml:"type"`
	Provider               string                          `json:"provider" yaml:"provider"`
	Sensitivity            string                          `json:"sensitivity" yaml:"sensitivity"`
	DeliveryMode           string                          `json:"delivery_mode" yaml:"delivery_mode"`
	DeliveryReason         string                          `json:"delivery_reason" yaml:"delivery_reason"`
	DeliveryConsumers      []string                        `json:"delivery_consumers" yaml:"delivery_consumers"`
	AgentDeliveryException *crewCredentialModeExceptionOut `json:"agent_delivery_exception" yaml:"agent_delivery_exception"`
}

type crewCredentialModesOut struct {
	CrewID       string                  `json:"crew_id" yaml:"crew_id"`
	MCPGatewayV1 bool                    `json:"mcp_gateway_v1" yaml:"mcp_gateway_v1"`
	Summary      map[string]int          `json:"summary" yaml:"summary"`
	Credentials  []crewCredentialModeOut `json:"credentials" yaml:"credentials"`
}

var crewCredentialModesCmd = &cobra.Command{
	Use:   "credential-modes <crew-slug-or-id>",
	Short: "Show how each of a crew's credentials reaches its agents",
	Long: `Show the delivery mode of every credential the crew's agents would receive.

  PROTECTED  the agent never holds the value (sidecar proxy or MCP gateway)
  EXCEPTION  an OWNER/ADMIN approved plaintext delivery, with a reason
  REFUSED    no protected path and no exception: the run fails once
             credential delivery v2 is enforced

Refused credentials are listed first. Approve an exception with
'crewship credential exception approve'. MEMBER and VIEWER see only the
credentials they could list with 'crewship credential list'.`,
	Example: `  crewship crew credential-modes engineering
  crewship crew credential-modes engineering --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/crews/" + crewID + "/credential-modes")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out crewCredentialModesOut
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		if out.Credentials == nil {
			out.Credentials = []crewCredentialModeOut{}
		}
		f := resolvedFormatter(cmd)
		return f.AutoHuman(out, func() {
			if len(out.Credentials) == 0 {
				fmt.Printf("Crew %s: no credentials reach its agents.\n", args[0])
				return
			}
			fmt.Printf("Crew %s: %d protected, %d exception, %d refused.\n\n", args[0],
				out.Summary["PROTECTED"], out.Summary["EXCEPTION"], out.Summary["REFUSED"])
			rows := make([][]string, 0, len(out.Credentials))
			for _, c := range out.Credentials {
				mode := c.DeliveryMode
				if mode == "" {
					mode = "unknown"
				}
				rows = append(rows, []string{c.Name, c.Type, mode, strings.Join(c.DeliveryConsumers, ","), c.DeliveryReason})
			}
			f.Table([]string{"CREDENTIAL", "TYPE", "MODE", "CONSUMERS", "WHY"}, rows)
			if out.Summary["REFUSED"] > 0 {
				fmt.Printf("\nRefused credentials fail the run once delivery v2 is enforced. To accept plaintext delivery:\n" +
					"  crewship credential exception approve <credential> --reason \"...\"\n")
			}
		})
	},
}

func init() {
	crewCmd.AddCommand(crewCredentialModesCmd)
}
