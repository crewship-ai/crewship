package main

// agentCredentialReadinessCmd is the CLI counterpart to
// GET /api/v1/agents/{agentId}/credential-readiness — the read-only report of
// whether a credential the runtime will actually deliver authenticates this
// agent's model (#2183).
//
// It exists because `agent credentials` answers a different question. That
// listing is the union of everything that reaches the agent, so one crew
// GH_TOKEN binding makes it non-empty for every agent in the crew — and the
// agent whose first run then fails at the first model call looks, on that
// listing, exactly like one that works (#2169). The classification here is
// the orchestrator's own: the same functions that decide what the sidecar
// CredStore holds and what the env carries.
//
// Report only. It assigns nothing; the output ends in the command that
// would.

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type agentModelCredentialOut struct {
	State          string `json:"state" yaml:"state"`
	CredentialName string `json:"credential_name,omitempty" yaml:"credential_name,omitempty"`
	CredentialID   string `json:"credential_id,omitempty" yaml:"credential_id,omitempty"`
	Source         string `json:"source,omitempty" yaml:"source,omitempty"`
	Delivery       string `json:"delivery,omitempty" yaml:"delivery,omitempty"`
	Provider       string `json:"provider,omitempty" yaml:"provider,omitempty"`
	LoginExpired   bool   `json:"login_expired,omitempty" yaml:"login_expired,omitempty"`
	// Rejected: the provider refused the credential's current value at its
	// last check; the run will fail with 401 until it is replaced.
	Rejected   string `json:"rejected,omitempty" yaml:"rejected,omitempty"`
	RejectedAt string `json:"rejected_at,omitempty" yaml:"rejected_at,omitempty"`
}

type agentCredentialReadinessOut struct {
	AgentID         string                  `json:"agent_id" yaml:"agent_id"`
	AgentSlug       string                  `json:"agent_slug" yaml:"agent_slug"`
	Adapter         string                  `json:"adapter" yaml:"adapter"`
	ModelCredential agentModelCredentialOut `json:"model_credential" yaml:"model_credential"`
	Notes           []string                `json:"notes" yaml:"notes"`
	// HostBoundWithheld are credentials with human-approved hosts that were
	// not delivered because the crew's egress allowlist cannot satisfy them.
	HostBoundWithheld []hostBoundWithheldOut `json:"host_bound_withheld" yaml:"host_bound_withheld"`
	// NotDelivered are credentials granted to the agent under a variable
	// delivery cannot use.
	NotDelivered []notDeliveredOut `json:"not_delivered" yaml:"not_delivered"`
	// SharedEnvVars are variables several delivered credentials ask for.
	SharedEnvVars []sharedEnvVarOut `json:"shared_env_vars" yaml:"shared_env_vars"`
}

type notDeliveredOut struct {
	CredentialID   string `json:"credential_id" yaml:"credential_id"`
	CredentialName string `json:"credential_name,omitempty" yaml:"credential_name,omitempty"`
	Requested      string `json:"requested_env_var_name,omitempty" yaml:"requested_env_var_name,omitempty"`
	Source         string `json:"source" yaml:"source"`
	Provider       string `json:"provider,omitempty" yaml:"provider,omitempty"`
	Reason         string `json:"reason" yaml:"reason"`
}

type sharedEnvVarOut struct {
	EnvVar string                `json:"env_var_name" yaml:"env_var_name"`
	Used   sharedEnvVarCredOut   `json:"used" yaml:"used"`
	Unused []sharedEnvVarCredOut `json:"unused" yaml:"unused"`
}

type sharedEnvVarCredOut struct {
	CredentialID   string `json:"credential_id" yaml:"credential_id"`
	CredentialName string `json:"credential_name,omitempty" yaml:"credential_name,omitempty"`
	Source         string `json:"source" yaml:"source"`
}

func (c sharedEnvVarCredOut) label() string {
	if c.CredentialName != "" {
		return c.CredentialName
	}
	return c.CredentialID
}

type hostBoundWithheldOut struct {
	CredentialID   string   `json:"credential_id" yaml:"credential_id"`
	CredentialName string   `json:"credential_name,omitempty" yaml:"credential_name,omitempty"`
	AllowedHosts   []string `json:"allowed_hosts" yaml:"allowed_hosts"`
	Reason         string   `json:"reason" yaml:"reason"`
}

var agentCredentialReadinessCmd = &cobra.Command{
	Use:   "credential-readiness <agent>",
	Short: "Report whether a delivered credential authenticates the agent's model",
	Long: `Report whether a credential the runtime will actually deliver authenticates this
agent's model provider.

'agent credentials' lists everything that reaches the agent; this command asks the
narrower question its first run will ask. The answer is computed by the runtime's
own delivery rules — a Claude Code agent is served by the sidecar proxy (its env
holds a dummy key by design), a Codex login lands in a file, an OpenCode key is
written to the env — so "ready" here means the run's own selector finds it.

States: ready, missing, unknown. Unknown is not a failure: the server says
nothing for an adapter or provider it has no opinion about.

This command only reports. Granting a credential is a separate step:

  crewship credential assign <credential> <agent>`,
	Example: `  crewship agent credential-readiness casey
  crewship agent credential-readiness casey --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}

		resp, err := client.Get("/api/v1/agents/" + agentID + "/credential-readiness")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out agentCredentialReadinessOut
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}

		f := newFormatter()
		return f.AutoHuman(out, func() {
			label := out.AgentSlug
			if label == "" {
				label = args[0]
			}
			mc := out.ModelCredential
			provider := mc.Provider
			if provider == "" {
				provider = "-"
			}
			switch mc.State {
			case "ready":
				name := mc.CredentialName
				if name == "" {
					name = "(name withheld)"
				}
				switch {
				case mc.Rejected != "":
					fmt.Printf("Agent %s (%s): model credential REJECTED by the provider — %s rejected %s at its last check (%s): %s.\n",
						label, out.Adapter, provider, sanitizeTerminal(name), mc.RejectedAt, sanitizeTerminal(mc.Rejected))
					ref := name
					if mc.CredentialName == "" {
						ref = "<credential>"
					}
					fmt.Printf("Runs will fail with 401 until it is replaced: crewship credential rotate %s --value-stdin\n\n", shellArg(ref))
				case mc.LoginExpired:
					fmt.Printf("Agent %s (%s): model credential is an expired login that could not be renewed; log in again.\n\n", label, out.Adapter)
				default:
					fmt.Printf("Agent %s (%s): model credential ready.\n\n", label, out.Adapter)
				}
				f.Table([]string{"PROVIDER", "CREDENTIAL", "SOURCE", "DELIVERY"},
					[][]string{{provider, name, mc.Source, mc.Delivery}})
			case "missing":
				fmt.Printf("Agent %s (%s): NO model credential reaches this agent for %s.\n", label, out.Adapter, provider)
				fmt.Printf("Its first run will fail at the first model call.\n")
			default:
				fmt.Printf("Agent %s (%s): no opinion on the model credential.\n", label, out.Adapter)
			}
			if len(out.Notes) > 0 {
				fmt.Printf("\n%s\n", strings.Join(out.Notes, "\n"))
			}
			if len(out.HostBoundWithheld) > 0 {
				fmt.Printf("\nWithheld from delivery (approved hosts not satisfied by the crew's egress allowlist):\n")
				for _, w := range out.HostBoundWithheld {
					name := w.CredentialName
					if name == "" {
						name = w.CredentialID
					}
					fmt.Printf("  %s  hosts: %s\n    %s\n", name, strings.Join(w.AllowedHosts, ", "), w.Reason)
				}
				fmt.Printf("Fix the crew's allowed domains or the credential's hosts: crewship credential hosts <credential>\n")
			}
			modelDropped := false
			if len(out.NotDelivered) > 0 {
				fmt.Printf("\nNot delivered:\n")
				for _, n := range out.NotDelivered {
					if mc.Provider != "" && strings.EqualFold(n.Provider, mc.Provider) {
						modelDropped = true
					}
					name := n.CredentialName
					if name == "" {
						name = n.CredentialID
					}
					as := ""
					if n.Requested != "" {
						as = fmt.Sprintf("  as %q", sanitizeTerminal(n.Requested))
					}
					fmt.Printf("  %s%s (%s)\n    %s\n", sanitizeTerminal(name), as, sanitizeTerminal(n.Source), sanitizeTerminal(n.Reason))
					switch n.Source {
					case "agent_grant":
						fmt.Printf("    Replace the grant: crewship credential unassign %s %s && crewship credential assign %s %s\n",
							shellArg(name), shellArg(label), shellArg(name), shellArg(label))
					case "crew_link":
						// No unassign: a crew share is not a grant. And no
						// assign either: for a model key that makes the agent
						// pay with it, which is the operator's call to make.
						fmt.Printf("    It is shared with the crew and delivered under its own name, which is not a variable.\n" +
							"    Rename it to the variable it is for, or grant it to this agent with `crewship credential assign`\n" +
							"    (a model API key granted that way is billed even when the agent also has a login).\n")
					}
				}
			}
			for _, s := range out.SharedEnvVars {
				unused := make([]string, 0, len(s.Unused))
				for _, u := range s.Unused {
					unused = append(unused, sanitizeTerminal(u.label())+" ("+sanitizeTerminal(u.Source)+")")
				}
				fmt.Printf("\n%s is asked for by more than one credential: the run reads %s (%s); not read: %s.\n",
					sanitizeTerminal(s.EnvVar), sanitizeTerminal(s.Used.label()), sanitizeTerminal(s.Used.Source), strings.Join(unused, ", "))
			}
			if mc.State == "missing" && !modelDropped {
				// Point at the fix without performing it.
				fmt.Printf("\nGrant one, then re-check:\n"+
					"  crewship credential list\n"+
					"  crewship credential assign <credential> %s\n"+
					"Assigned without --env-var-name, a provider login or a model API key gets its provider's variable.\n", label)
			}
		})
	},
}
