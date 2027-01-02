package main

// Agent runtime introspection + control commands: runs, stop, logs,
// debug, skills, credentials. Extracted from cmd_agent.go.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

var agentRunsCmd = &cobra.Command{
	Use:   "runs <slug-or-id>",
	Short: "List runs for an agent",
	Args:  cobra.ExactArgs(1),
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

		resp, err := client.Get("/api/v1/agents/" + agentID + "/runs")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var runs []struct {
			ID          string  `json:"id" yaml:"id"`
			Status      string  `json:"status" yaml:"status"`
			TriggerType string  `json:"trigger_type" yaml:"trigger_type"`
			CreatedAt   string  `json:"created_at" yaml:"created_at"`
			FinishedAt  *string `json:"finished_at" yaml:"finished_at"`
		}
		if err := cli.ReadJSON(resp, &runs); err != nil {
			return err
		}

		f := newFormatter()
		headers := []string{"ID", "STATUS", "TRIGGER", "CREATED", "FINISHED"}
		var rows [][]string
		for _, r := range runs {
			finished := "-"
			if r.FinishedAt != nil {
				finished = *r.FinishedAt
			}
			rows = append(rows, []string{r.ID, r.Status, r.TriggerType, r.CreatedAt, finished})
		}
		return f.Auto(runs, headers, rows)
	},
}

var agentStopCmd = &cobra.Command{
	Use:   "stop <slug-or-id>",
	Short: "Stop a running agent",
	Args:  cobra.ExactArgs(1),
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

		resp, err := client.Post("/api/v1/agents/"+agentID+"/stop", nil)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return agentStopRefusal(err, args[0])
		}
		raw, err := readServerDocument(resp)
		if err != nil {
			return err
		}
		var stopped struct {
			Outcome string `json:"outcome" yaml:"outcome"`
		}
		_ = json.Unmarshal(raw, &stopped)
		if handled, err := machineMutationResult(cmd, raw, map[string]any{"agent_id": agentID, "outcome": stopped.Outcome}); handled {
			return err
		}

		if stopped.Outcome == "already_stopped" {
			cli.PrintSuccess(fmt.Sprintf("Agent %s was not running; nothing to stop.", args[0]))
			return nil
		}
		cli.PrintSuccess(fmt.Sprintf("Agent %s stopped.", args[0]))
		if stopped.Outcome == "stopped_command_may_finish" {
			cli.PrintWarning("A command or routine step it had started could not be stopped. It may still finish, with its effects.")
		}
		return nil
	},
}

// agentStopRefusal adds what to do next to the stop route's two coded
// refusals (#2879). Both mean the agent may still be running; the exit code
// stays the APIError's.
func agentStopRefusal(err error, slug string) error {
	var apiErr *cli.APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.Extensions["code"] {
	case "stop_refused":
		return fmt.Errorf("%w\n  The stop did not reach the agent, which goes on working. The container's security rules refused it. Retry with `crewship agent stop %s`; check `crewship agent runs %s`.", err, slug, slug)
	case "stop_unsupported":
		return fmt.Errorf("%w\n  The agent goes on working. Stopping this kind of agent is not verified on this server's container runtime; wait for it to finish.", err)
	case "stop_not_confirmed":
		return fmt.Errorf("%w\n  The agent may still be running and its stop was not confirmed. Retry with `crewship agent stop %s`; check `crewship agent runs %s`.", err, slug, slug)
	case "runtime_unavailable":
		return fmt.Errorf("%w\n  The runtime could not be reached, so the agent may still be running. Check `crewship doctor`, then retry.", err)
	}
	return err
}

// agentLogsCmd is an alias for the top-level `crewship logs`, not a second
// implementation of it. It kept its own reader until #2086, which decoded the
// route's array response into a map and therefore failed on every agent; see
// runAgentLogs in cmd_logs.go for what the duplicate was getting wrong.
var agentLogsCmd = &cobra.Command{
	Use:   "logs <slug-or-id>",
	Short: "Show agent container logs",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		tail, _ := cmd.Flags().GetInt("tail")
		return runAgentLogs(cmd, args[0], tail, false)
	},
}

var agentDebugCmd = &cobra.Command{
	Use:   "debug <slug-or-id>",
	Short: "Show agent debug info (container state, env, crewshipd status)",
	Args:  cobra.ExactArgs(1),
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

		resp, err := client.Get("/api/v1/agents/" + agentID + "/debug")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var result map[string]interface{}
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}

		f := newFormatter()
		return f.Machine(result)
	},
}

var agentSkillsCmd = &cobra.Command{
	Use:   "skills <agent>",
	Short: "List skills assigned to an agent",
	Args:  cobra.ExactArgs(1),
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

		resp, err := client.Get(fmt.Sprintf("/api/v1/agents/%s/skills", agentID))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		// The API nests the skill under "skill" (#3032: the flat
		// skill_name/category fields this used to read never existed, so
		// NAME and CATEGORY printed blank).
		var skills []struct {
			ID      string `json:"id" yaml:"id"`
			SkillID string `json:"skill_id" yaml:"skill_id"`
			Enabled bool   `json:"enabled" yaml:"enabled"`
			Skill   struct {
				Slug             string   `json:"slug" yaml:"slug"`
				DisplayName      *string  `json:"display_name" yaml:"display_name"`
				Category         *string  `json:"category" yaml:"category"`
				NeedsCredentials []string `json:"needs_credentials" yaml:"needs_credentials"`
			} `json:"skill" yaml:"skill"`
			MissingCredentials []string `json:"missing_credentials" yaml:"missing_credentials"`
		}
		if err := cli.ReadJSON(resp, &skills); err != nil {
			return err
		}

		if len(skills) == 0 {
			return emptyListNote(cmd, skills, "No skills assigned to this agent.")
		}

		f := newFormatter()
		headers := []string{"SKILL ID", "SLUG", "NAME", "CATEGORY", "ENABLED", "MISSING CREDENTIALS"}
		var rows [][]string
		for _, s := range skills {
			enabled := "yes"
			if !s.Enabled {
				enabled = "no"
			}
			name, category := s.Skill.Slug, ""
			if s.Skill.DisplayName != nil && *s.Skill.DisplayName != "" {
				name = *s.Skill.DisplayName
			}
			if s.Skill.Category != nil {
				category = *s.Skill.Category
			}
			missing := "—"
			if len(s.MissingCredentials) > 0 {
				missing = strings.Join(s.MissingCredentials, ", ")
			}
			rows = append(rows, []string{f.ShortID(s.SkillID, s.SkillID[:min(12, len(s.SkillID))]), s.Skill.Slug, name, category, enabled, missing})
		}
		return f.Auto(skills, headers, rows)
	},
}

// agentChatsCmd is a thin alias for the chat-side `crewship chat list`
// command, exposed under `agent chats <slug>` so introspection lives next
// to the other per-agent lookups (runs, skills, credentials). Both call
// the same /agents/{id}/chats endpoint.
var agentChatsCmd = &cobra.Command{
	Use:     "chats <slug-or-id>",
	Aliases: []string{"sessions"},
	Short:   "List recent chats for an agent",
	Long: `Show the agent's recent chat sessions: id, title, status, message
count and when they started. Mirrors the SessionsSidebar shown in the web
UI.

Examples:
  crewship agent chats viktor
  crewship agent chats viktor --format json | jq '.[] | select(.status=="ACTIVE")'`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}

		var chats []struct {
			ID           string  `json:"id" yaml:"id"`
			Title        *string `json:"title" yaml:"title"`
			Status       string  `json:"status" yaml:"status"`
			MessageCount int     `json:"message_count" yaml:"message_count"`
			StartedAt    string  `json:"started_at" yaml:"started_at"`
			EndedAt      *string `json:"ended_at" yaml:"ended_at"`
			Origin       *string `json:"origin" yaml:"origin"`
		}
		if err := getJSON(client, "/api/v1/agents/"+agentID+"/chats", &chats); err != nil {
			return err
		}

		f := newFormatter()
		headers := []string{"CHAT ID", "TITLE", "STATUS", "MSGS", "STARTED", "ENDED"}
		var rows [][]string
		for _, c := range chats {
			title := "-"
			if c.Title != nil && *c.Title != "" {
				title = *c.Title
			}
			ended := "-"
			if c.EndedAt != nil && *c.EndedAt != "" {
				ended = *c.EndedAt
			}
			rows = append(rows, []string{
				c.ID, title, c.Status,
				fmt.Sprintf("%d", c.MessageCount),
				c.StartedAt, ended,
			})
		}
		return f.Auto(chats, headers, rows)
	},
}

var agentCredentialsCmd = &cobra.Command{
	Use:   "credentials <agent>",
	Short: "List credentials assigned to an agent",
	Args:  cobra.ExactArgs(1),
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

		resp, err := client.Get(fmt.Sprintf("/api/v1/agents/%s/credentials", agentID))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var creds []struct {
			ID             string `json:"id" yaml:"id"`
			CredentialID   string `json:"credential_id" yaml:"credential_id"`
			CredentialName string `json:"credential_name" yaml:"credential_name"`
			Provider       string `json:"credential_provider" yaml:"credential_provider"`
			Type           string `json:"credential_type" yaml:"credential_type"`
			EnvVarName     string `json:"env_var_name" yaml:"env_var_name"`
			ExpiresAt      string `json:"expires_at" yaml:"expires_at"`
			Expired        bool   `json:"expired" yaml:"expired"`
			// LeaseSource explains WHY the grant expires (#1373): "manual" (an
			// operator's `credential assign --ttl`), "keeper_allow" (auto-issued
			// on a Keeper ALLOW) or "escalation_approve" (auto-issued when a human
			// approved an agent-proposed credential). Empty on a standing grant
			// and on pre-v165 leases.
			LeaseSource string `json:"lease_source,omitempty" yaml:"lease_source,omitempty"`
			// GrantSource says WHERE the grant came from: "explicit" (an
			// assignment an operator made and can revoke by id) or "crew" (the
			// agent has it by belonging to a crew the credential is linked to,
			// with no assignment row to revoke). Distinct from LeaseSource,
			// which explains why a grant EXPIRES.
			GrantSource string `json:"grant_source,omitempty" yaml:"grant_source,omitempty"`
			// RequestedEnvVarName is the name the grant asked for when the
			// container gets another variable; NotDelivered says why the
			// container gets nothing. EnvVarName is the variable it receives.
			RequestedEnvVarName string `json:"requested_env_var_name,omitempty" yaml:"requested_env_var_name,omitempty"`
			NotDelivered        string `json:"not_delivered,omitempty" yaml:"not_delivered,omitempty"`
		}
		if err := cli.ReadJSON(resp, &creds); err != nil {
			return err
		}

		if len(creds) == 0 {
			return emptyListNote(cmd, creds, "No credentials assigned to this agent.")
		}

		f := newFormatter()
		headers := []string{"ID", "NAME", "PROVIDER", "TYPE", "ENV VAR", "GRANT", "LEASE", "SOURCE"}
		var rows [][]string
		for _, c := range creds {
			lease := "standing"
			if c.ExpiresAt != "" {
				if c.Expired {
					lease = "EXPIRED " + c.ExpiresAt
				} else {
					lease = "expires " + c.ExpiresAt
				}
			}
			// A grant that is quietly expiring is only actionable if the operator
			// can see which approval put the lease there.
			source := "-"
			if c.LeaseSource != "" {
				source = c.LeaseSource
			}
			// A crew-derived grant has no assignment row, so no id to print and
			// nothing for `credential unassign` to remove — it goes away by
			// unlinking the credential from the crew. Showing a dash rather than
			// a blank makes that a stated fact instead of a rendering glitch.
			grant := c.GrantSource
			id := f.ShortID(c.ID, c.ID[:min(12, len(c.ID))])
			if c.GrantSource == "crew" {
				id = "-"
			}
			if grant == "" {
				grant = "explicit"
			}
			envVar := c.EnvVarName
			if c.NotDelivered != "" {
				envVar = "NOT DELIVERED"
			}
			rows = append(rows, []string{id, c.CredentialName, c.Provider, c.Type, envVar, grant, lease, source})
		}
		if err := f.Auto(creds, headers, rows); err != nil {
			return err
		}
		if f.RoutesToHuman() && f.Format != "quiet" {
			for _, c := range creds {
				if c.NotDelivered == "" {
					continue
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "%s is not delivered: %s.\n", sanitizeTerminal(c.CredentialName), sanitizeTerminal(c.NotDelivered))
				if c.GrantSource == "crew" {
					// No grant to replace: assigning gives the agent a grant of
					// its own, and a model key granted that way is billed.
					fmt.Fprintf(cmd.ErrOrStderr(), "  Give it a variable: crewship credential assign %s %s --env-var-name <NAME>\n", shellArg(c.CredentialName), shellArg(args[0]))
					if c.Type == "API_KEY" {
						fmt.Fprintf(cmd.ErrOrStderr(), "  (a model API key granted that way is billed even when the agent also has a login)\n")
					}
					continue
				}
				// The agent already holds the grant, so a plain assign is refused.
				fmt.Fprintf(cmd.ErrOrStderr(), "  Replace the grant: crewship credential unassign %s %s && crewship credential assign %s %s --env-var-name <NAME>\n",
					shellArg(c.CredentialName), shellArg(args[0]), shellArg(c.CredentialName), shellArg(args[0]))
			}
		}
		return nil
	},
}

func init() {
	// Registered here rather than in cmd_agent.go so the introspect file
	// stays self-contained — the rest of the cmd_agent_*.go siblings do
	// the same.
	agentCmd.AddCommand(agentChatsCmd)
}
