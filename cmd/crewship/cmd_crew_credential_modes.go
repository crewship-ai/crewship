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
	DeliveryPeerQuery      *crewCredentialModeLineOut      `json:"delivery_peer_query,omitempty" yaml:"delivery_peer_query,omitempty"`
	DeliveryCrewService    *crewCredentialModeLineOut      `json:"delivery_crew_service,omitempty" yaml:"delivery_crew_service,omitempty"`
	AgentDeliveryException *crewCredentialModeExceptionOut `json:"agent_delivery_exception" yaml:"agent_delivery_exception"`
}

// crewCredentialModeLineOut is a path outside the crew's own runs (an
// agent-to-agent query, a crew service container). It never changes the
// credential's mode unless an exception allows it, so with the flag off it
// is the only place a plaintext delivery of a PROTECTED key shows (security
// review 6, finding 4).
type crewCredentialModeLineOut struct {
	Consumer string `json:"consumer" yaml:"consumer"`
	Mode     string `json:"mode" yaml:"mode"`
	Reason   string `json:"reason" yaml:"reason"`
	Outcome  string `json:"outcome" yaml:"outcome"`
}

// crewCredentialModeLineText words a path line the way the web UI does
// (lib/credentials/delivery-mode.ts).
func crewCredentialModeLineText(path string, l *crewCredentialModeLineOut) string {
	switch path {
	case "peer":
		switch l.Outcome {
		case "refused":
			return "agent-to-agent queries: refused – the key would have to go into the queried agent's environment; an OWNER or ADMIN exception would allow it"
		case "warned":
			return "agent-to-agent queries: delivered in plaintext into the queried agent's environment, with a warning in the audit timeline; refused once credentials.delivery_v2 is on"
		case "exception":
			return "agent-to-agent queries: delivered into the queried agent's environment under the approved exception"
		}
		return "agent-to-agent queries: " + l.Outcome
	default:
		switch l.Outcome {
		case "refused":
			return "crew services: withheld – a service's env_refs name it, and the service starts without it"
		case "warned":
			return "crew services: delivered in plaintext to the service image, with a warning in the audit timeline; refused once credentials.delivery_v2 is on"
		case "exception":
			return "crew services: delivered into the service container's environment under the approved exception"
		}
		return "crew services: " + l.Outcome
	}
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

Refused credentials are listed first. Below the table, "Other paths" lists
agent-to-agent queries and crew service containers that would get a
credential: with credential delivery v2 off they may receive a PROTECTED
key in plaintext (with a warning in its audit timeline). Approve an exception with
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
			// The peer-query and crew-service lines: a PROTECTED mode above
			// does not say a key goes in plaintext to a queried agent or a
			// service image while the flag is off.
			var notes []string
			for _, c := range out.Credentials {
				if c.DeliveryPeerQuery != nil {
					notes = append(notes, fmt.Sprintf("  %s – %s", c.Name, crewCredentialModeLineText("peer", c.DeliveryPeerQuery)))
				}
				if c.DeliveryCrewService != nil {
					notes = append(notes, fmt.Sprintf("  %s – %s", c.Name, crewCredentialModeLineText("service", c.DeliveryCrewService)))
				}
			}
			if len(notes) > 0 {
				fmt.Printf("\nOther paths (not runs of the crew's agents):\n%s\n", strings.Join(notes, "\n"))
			}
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
