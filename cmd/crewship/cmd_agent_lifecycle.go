package main

// Agent CRUD-style cobra commands: create / update / delete. Extracted
// from cmd_agent.go for readability; init() in the main file still
// wires them onto agentCmd.

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/avatarstyle"
	"github.com/crewship-ai/crewship/internal/cli"
)

var agentCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new agent",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		flags := cmd.Flags()
		name, _ := flags.GetString("name")
		if name == "" {
			return cli.WithExitCode(fmt.Errorf("--name is required"), cli.ExitValidation)
		}

		body := map[string]interface{}{"name": name}

		if v, _ := flags.GetString("slug"); v != "" {
			body["slug"] = v
		}
		if v, _ := flags.GetString("role"); v != "" {
			body["agent_role"] = v
		}
		if v, _ := flags.GetString("role-title"); v != "" {
			body["role_title"] = v
		}
		if v, _ := flags.GetString("cli-adapter"); v != "" {
			body["cli_adapter"] = v
		}
		if v, _ := flags.GetBool("assign-credentials"); v {
			body["assign_credentials"] = true
		}
		if v, _ := flags.GetString("tool-profile"); v != "" {
			body["tool_profile"] = v
		}
		if v, _ := flags.GetString("lead-mode"); v != "" {
			body["lead_mode"] = v
		}
		if v, _ := flags.GetString("llm-provider"); v != "" {
			body["llm_provider"] = v
		}
		if v, _ := flags.GetString("llm-model"); v != "" {
			body["llm_model"] = v
		}
		if flags.Changed("timeout") {
			v, _ := flags.GetInt("timeout")
			body["timeout_seconds"] = v
		}
		if flags.Changed("memory") {
			v, _ := flags.GetBool("memory")
			body["memory_enabled"] = v
		}
		if v, _ := flags.GetString("avatar-seed"); v != "" {
			body["avatar_seed"] = v
		}
		if v, _ := flags.GetString("avatar-style"); v != "" {
			if !avatarstyle.Valid(v) {
				return fmt.Errorf("%s", avatarstyle.Problem(v))
			}
			body["avatar_style"] = v
		}

		// System prompt: inline or @file
		if v, _ := flags.GetString("system-prompt"); v != "" {
			if strings.HasPrefix(v, "@") {
				data, err := os.ReadFile(v[1:])
				if err != nil {
					return fmt.Errorf("read system prompt file: %w", err)
				}
				body["system_prompt"] = string(data)
			} else {
				body["system_prompt"] = v
			}
		}

		// Resolve crew slug to ID
		if v, _ := flags.GetString("crew"); v != "" {
			client := newAPIClient()
			crewID, err := resolveCrewID(client, v)
			if err != nil {
				return err
			}
			body["crew_id"] = crewID
		}

		client := newAPIClient()
		resp, err := client.Post("/api/v1/agents", body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var created struct {
			ID   string `json:"id" yaml:"id"`
			Slug string `json:"slug" yaml:"slug"`
			Name string `json:"name" yaml:"name"`
		}
		if err := cli.ReadJSON(resp, &created); err != nil {
			return err
		}

		return resolvedFormatter(cmd).AutoHuman(created, func() {
			cli.PrintSuccess(fmt.Sprintf("Agent created: %s (%s)", created.Slug, created.ID))
		})
	},
}

var agentUpdateCmd = &cobra.Command{
	Use:   "update <slug-or-id>",
	Short: "Update an agent",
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

		body := map[string]interface{}{}
		flags := cmd.Flags()

		if flags.Changed("name") {
			v, _ := flags.GetString("name")
			body["name"] = v
		}
		if flags.Changed("role") {
			v, _ := flags.GetString("role")
			body["agent_role"] = v
		}
		if flags.Changed("role-title") {
			v, _ := flags.GetString("role-title")
			body["role_title"] = v
		}
		if flags.Changed("cli-adapter") {
			v, _ := flags.GetString("cli-adapter")
			body["cli_adapter"] = v
		}
		if flags.Changed("tool-profile") {
			v, _ := flags.GetString("tool-profile")
			body["tool_profile"] = v
		}
		if flags.Changed("lead-mode") {
			v, _ := flags.GetString("lead-mode")
			body["lead_mode"] = v
		}
		if flags.Changed("llm-provider") {
			v, _ := flags.GetString("llm-provider")
			body["llm_provider"] = v
		}
		if flags.Changed("llm-model") {
			v, _ := flags.GetString("llm-model")
			body["llm_model"] = v
		}
		if flags.Changed("timeout") {
			v, _ := flags.GetInt("timeout")
			body["timeout_seconds"] = v
		}
		if flags.Changed("memory") {
			v, _ := flags.GetBool("memory")
			body["memory_enabled"] = v
		}
		if flags.Changed("system-prompt") {
			v, _ := flags.GetString("system-prompt")
			if strings.HasPrefix(v, "@") {
				data, err := os.ReadFile(v[1:])
				if err != nil {
					return fmt.Errorf("read system prompt file: %w", err)
				}
				body["system_prompt"] = string(data)
			} else {
				body["system_prompt"] = v
			}
		}
		// Chat suggestions, one per line. @file so a list can live in the
		// repo next to whatever else configures the agent; the server
		// normalises and caps it (8 prompts, 120 characters each) and names
		// the offending line if it refuses. An explicit empty string clears
		// the list, at which point the agent falls back to the role defaults.
		if flags.Changed("suggested-prompts") {
			v, _ := flags.GetString("suggested-prompts")
			if strings.HasPrefix(v, "@") {
				data, err := os.ReadFile(v[1:])
				if err != nil {
					return fmt.Errorf("read suggested prompts file: %w", err)
				}
				v = string(data)
			}
			body["suggested_prompts"] = v
		}
		// Ask forms: a JSON array of form definitions. @file is the shape
		// that actually gets used — a form with five fields and a template
		// is not something anyone types on a command line, and keeping it in
		// a file next to whatever else configures the agent is how it gets
		// reviewed. The server validates it and names the form and the
		// placeholder when it refuses; an explicit empty string clears the
		// list.
		if flags.Changed("ask-forms") {
			v, _ := flags.GetString("ask-forms")
			if strings.HasPrefix(v, "@") {
				data, err := os.ReadFile(v[1:])
				if err != nil {
					return fmt.Errorf("read ask forms file: %w", err)
				}
				v = string(data)
			}
			body["ask_forms"] = v
		}
		if flags.Changed("avatar-seed") {
			v, _ := flags.GetString("avatar-seed")
			body["avatar_seed"] = v
		}
		if flags.Changed("avatar-style") {
			v, _ := flags.GetString("avatar-style")
			if !avatarstyle.Valid(v) {
				return fmt.Errorf("%s", avatarstyle.Problem(v))
			}
			body["avatar_style"] = v
		}

		// Schedule (cron) fields. The update handler forwards these to the
		// scheduler so the agent starts/stops firing on the given cron. Routine
		// runs the scheduler dispatches carry orchestrator.RoutineMaxTurns (20).
		if flags.Changed("schedule-cron") {
			v, _ := flags.GetString("schedule-cron")
			body["schedule_cron"] = v
		}
		if flags.Changed("schedule-prompt") {
			v, _ := flags.GetString("schedule-prompt")
			body["schedule_prompt"] = v
		}
		if flags.Changed("schedule-enabled") {
			v, _ := flags.GetBool("schedule-enabled")
			body["schedule_enabled"] = v
		}
		if flags.Changed("webhook-require-timestamp") {
			v, _ := flags.GetBool("webhook-require-timestamp")
			body["webhook_require_timestamp"] = v
		}

		// self_learning lives behind its own audited endpoint
		// (PATCH /agents/{id}/learning), not the generic agent PATCH, so it
		// is applied as a separate call (issue #615). The endpoint mandates
		// a non-empty reason for the audit trail, so require --learning-reason.
		learningChanged := flags.Changed("self-learning")

		if len(body) == 0 && !learningChanged {
			return fmt.Errorf("no fields to update")
		}

		// The generic agent PATCH and the audited /learning PATCH are two
		// separate endpoints with no cross-endpoint transaction, so applying
		// both in one invocation risks a half-applied update (e.g. the name
		// change commits, then the learning flip 403s) that leaves the agent
		// in a partial state even though the command failed. Refuse the mix
		// up front. Self-learning is a deliberate, ADMIN-only posture change —
		// running it as its own invocation is the right granularity anyway.
		if len(body) > 0 && learningChanged {
			return fmt.Errorf("--self-learning cannot be combined with other field updates in one command " +
				"(it goes through a separate audited endpoint and can't be applied atomically); " +
				"run it on its own: crewship agent update <id> --self-learning[=false] --learning-reason \"...\"")
		}

		if len(body) > 0 {
			resp, err := client.Patch("/api/v1/agents/"+agentID, body)
			if err != nil {
				return err
			}
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			resp.Body.Close()
		}

		if learningChanged {
			enabled, _ := flags.GetBool("self-learning")
			reason, _ := flags.GetString("learning-reason")
			reason = strings.TrimSpace(reason)
			if reason == "" {
				return fmt.Errorf("--learning-reason is required when setting --self-learning (recorded in the audit trail)")
			}
			if err := patchJSON(client, "/api/v1/agents/"+agentID+"/learning",
				map[string]interface{}{"enabled": enabled, "reason": reason}, nil); err != nil {
				return err
			}
		}

		cli.PrintSuccess("Agent updated successfully.")
		return nil
	},
}

var agentDeleteCmd = &cobra.Command{
	Use:   "delete <slug-or-id>",
	Short: "Delete an agent",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		if err := confirmAction(cmd, fmt.Sprintf("Delete agent %q?", args[0])); err != nil {
			return err
		}

		client := newAPIClient()
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}

		resp, err := client.Delete("/api/v1/agents/" + agentID)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		raw, err := readServerDocument(resp)
		if err != nil {
			return err
		}
		var deleted struct {
			Runs *struct {
				State   string `json:"state" yaml:"state"`
				Stopped int    `json:"stopped" yaml:"stopped"`
				Pending int    `json:"pending" yaml:"pending"`
			} `json:"runs" yaml:"runs"`
		}
		_ = json.Unmarshal(raw, &deleted)
		// -f json gets the server's document: runs.state/stopped/pending say
		// whether the agent's work actually stopped, which is the question a
		// script deleting an agent has to answer next.
		if handled, err := machineMutationResult(cmd, raw, map[string]any{"deleted": true, "agent_id": agentID}); handled {
			return err
		}

		cli.PrintSuccess("Agent deleted.")
		if r := deleted.Runs; r != nil {
			switch r.State {
			case "stopped":
				fmt.Fprintf(cmd.ErrOrStderr(), "Stopped %d running run(s) of this agent; other agents keep running.\n", r.Stopped)
			case "pending":
				cli.PrintWarning(fmt.Sprintf("%d run(s) of this agent could not be confirmed stopped yet; the server keeps retrying. No new run can start.", r.Pending))
			}
		}
		return nil
	},
}
