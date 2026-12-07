package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/sidecar"
)

// mergeDomains unions extra into base, preserving base's order and appending
// only entries not already present (case-insensitive). Used to fold the
// package-registry preset into a crew's allowed_domains without duplicating or
// re-ordering the domains the operator already set (#1377).
func mergeDomains(base, extra []string) []string {
	seen := make(map[string]bool, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, d := range append(append([]string{}, base...), extra...) {
		key := strings.ToLower(strings.TrimSpace(d))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

// fetchCrewAllowedDomains reads a crew's current allowed_domains so a
// preset-only `crew update --allow-package-registries` can union onto them
// instead of overwriting. Returns an error rather than an empty slice on
// failure, so a transient GET error never silently wipes the crew's domains.
func fetchCrewAllowedDomains(client *cli.Client, crewID string) ([]string, error) {
	resp, err := client.Get("/api/v1/crews/" + crewID)
	if err != nil {
		return nil, err
	}
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var crew struct {
		AllowedDomains []string `json:"allowed_domains" yaml:"allowed_domains"`
	}
	if err := cli.ReadJSON(resp, &crew); err != nil {
		return nil, err
	}
	return crew.AllowedDomains, nil
}

// splitDomainsCSV parses a comma-separated --allowed-domains value into a
// trimmed, non-empty slice.
func splitDomainsCSV(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, d := range parts {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// validateCrewFlags rejects negative resource limits and unknown network modes.
func validateCrewFlags(memoryMB int, cpus float64, ttl int, ttlSet bool, networkMode string) error {
	if memoryMB < 0 {
		return fmt.Errorf("--memory-mb must be >= 0")
	}
	if cpus < 0 {
		return fmt.Errorf("--cpus must be >= 0")
	}
	if ttlSet && ttl < 0 {
		return fmt.Errorf("--ttl must be >= 0")
	}
	if networkMode != "" && networkMode != "free" && networkMode != "restricted" {
		return fmt.Errorf("--network-mode must be one of: free, restricted")
	}
	return nil
}

// sanitizeTerminal strips control characters (ANSI escapes, OSC links,
// CR) from untrusted strings before printing them to the terminal —
// agents have no legitimate need to drive the terminal, and a
// malicious tool result could otherwise rewrite the user's scrollback.
//
// The explicit strings.ReplaceAll passes are functionally redundant
// with the strings.Map below (it already strips control chars including
// CR), but they're the form CodeQL's go/log-injection rule recognises
// as a log-injection sanitiser. Without them, CodeQL still flags every
// fmt.Print site downstream because strings.Map(fn, s) isn't on its
// sanitiser allowlist. Newlines stay preserved for the streaming path.
func sanitizeTerminal(s string) string {
	// Explicit CR strip + control-char stripper — CodeQL sees the
	// ReplaceAll as a recognised sanitiser hook for go/log-injection.
	s = strings.ReplaceAll(s, "\r", "")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, s)
}

// deriveSlugFromName makes a best-effort kebab-case slug from a human
// name when the operator omitted --slug. The server's slug validator is
// `^[a-z0-9][a-z0-9_-]*$` length 2-50 (helpers.go:validSlugFormat);
// emoji / accented / cyrillic letters from a name like "Engineering 🛠"
// must be stripped before the slug ever reaches the wire. Returns ""
// when no valid first character can be derived (caller falls back to
// requiring --slug explicitly).
func deriveSlugFromName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	prevHyphen := true // suppress leading hyphen
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevHyphen = false
		case r == '_':
			b.WriteRune('_')
			prevHyphen = false
		case r == '-' || r == ' ' || r == '\t' || r == '/' || r == '.':
			if !prevHyphen {
				b.WriteRune('-')
				prevHyphen = true
			}
		default:
			// strip other characters (emoji, accented letters, punctuation)
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return ""
	}
	if len(out) > 50 {
		out = strings.TrimRight(out[:50], "-_")
	}
	return out
}

var crewCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new crew",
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
			return fmt.Errorf("--name is required")
		}

		body := map[string]interface{}{"name": name}
		slug, _ := flags.GetString("slug")
		if slug == "" {
			// Auto-derive from name when omitted — the --slug flag's help
			// text promises this ("auto from name") but pre-fix the
			// derivation never ran, so `--name Engineering` reached the
			// server with slug="" and the slug-length validator returned
			// 400 "slug must be 2-50 characters". (Issue #533.)
			slug = deriveSlugFromName(name)
		}
		if slug != "" {
			body["slug"] = slug
		}
		if v, _ := flags.GetString("description"); v != "" {
			body["description"] = v
		}
		if v, _ := flags.GetString("color"); v != "" {
			body["color"] = v
		}
		if v, _ := flags.GetString("icon"); v != "" {
			body["icon"] = v
		}
		memoryMB, _ := flags.GetInt("memory-mb")
		cpus, _ := flags.GetFloat64("cpus")
		ttl, _ := flags.GetInt("ttl")
		networkMode, _ := flags.GetString("network-mode")
		if err := validateCrewFlags(memoryMB, cpus, ttl, flags.Changed("ttl"), networkMode); err != nil {
			return err
		}
		if memoryMB > 0 {
			body["container_memory_mb"] = memoryMB
		}
		if cpus > 0 {
			body["container_cpus"] = cpus
		}
		// #1662: this was `ttl > 0`, so `--ttl 0` sent nothing and the row
		// went in NULL — which now means "use the server default", the
		// opposite of what the operator asked for. Send whatever was actually
		// typed, and only that; an omitted flag must leave the field absent so
		// the server default still applies. Same rule the update path uses.
		if flags.Changed("ttl") {
			body["container_ttl_hours"] = ttl
		}
		if networkMode != "" {
			body["network_mode"] = networkMode
		}
		if flags.Changed("allow-private-endpoints") {
			v, _ := flags.GetBool("allow-private-endpoints")
			body["allow_private_endpoints"] = v
		}
		var domains []string
		if v, _ := flags.GetString("allowed-domains"); v != "" {
			domains = splitDomainsCSV(v)
		}
		if pkg, _ := flags.GetBool("allow-package-registries"); pkg {
			domains = mergeDomains(domains, sidecar.PackageRegistryDomains)
		}
		if len(domains) > 0 {
			body["allowed_domains"] = domains
		}
		if v, _ := flags.GetString("runtime-image"); v != "" {
			body["runtime_image"] = v
		}

		client := newAPIClient()
		resp, err := client.Post("/api/v1/crews", body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var created struct {
			ID   string `json:"id" yaml:"id"`
			Slug string `json:"slug" yaml:"slug"`
			// #1638: sizing advisories. The server accepts an undersized
			// crew rather than refusing it, and says so here — the floor is
			// an instance setting, so the CLI must report the server's
			// answer rather than carry a second copy of the rule.
			Warnings []string `json:"warnings" yaml:"warnings"`
		}
		if err := cli.ReadJSON(resp, &created); err != nil {
			return err
		}

		// The warnings ride along in the machine formats too: they are part of
		// the server's answer (an undersized crew is accepted, not refused),
		// and a caller that only sees the id cannot tell the two apart.
		return resolvedFormatter(cmd).AutoHuman(created, func() {
			cli.PrintSuccess(fmt.Sprintf("Crew created: %s (%s)", created.Slug, created.ID))
			for _, warning := range created.Warnings {
				cli.PrintWarning(warning)
			}
		})
	},
}

var crewUpdateCmd = &cobra.Command{
	Use:   "update <slug-or-id>",
	Short: "Update a crew",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}

		body := map[string]interface{}{}
		flags := cmd.Flags()

		// Validate resource flags up-front so bad input fails fast.
		memoryMB, _ := flags.GetInt("memory-mb")
		cpus, _ := flags.GetFloat64("cpus")
		ttl, _ := flags.GetInt("ttl")
		networkMode, _ := flags.GetString("network-mode")
		if err := validateCrewFlags(memoryMB, cpus, ttl, flags.Changed("ttl"), networkMode); err != nil {
			return err
		}

		if flags.Changed("name") {
			v, _ := flags.GetString("name")
			body["name"] = v
		}
		if flags.Changed("description") {
			v, _ := flags.GetString("description")
			body["description"] = v
		}
		if flags.Changed("color") {
			v, _ := flags.GetString("color")
			body["color"] = v
		}
		if flags.Changed("icon") {
			v, _ := flags.GetString("icon")
			body["icon"] = v
		}
		if flags.Changed("memory-mb") {
			v, _ := flags.GetInt("memory-mb")
			body["container_memory_mb"] = v
		}
		if flags.Changed("cpus") {
			v, _ := flags.GetFloat64("cpus")
			body["container_cpus"] = v
		}
		if flags.Changed("ttl") {
			v, _ := flags.GetInt("ttl")
			body["container_ttl_hours"] = v // 0 = clear TTL on server side
		}
		if flags.Changed("network-mode") {
			v, _ := flags.GetString("network-mode")
			body["network_mode"] = v
		}
		if flags.Changed("allow-codex-outer-sandbox") {
			v, _ := flags.GetBool("allow-codex-outer-sandbox")
			body["allow_codex_outer_sandbox"] = v
		}
		if flags.Changed("allow-private-endpoints") {
			v, _ := flags.GetBool("allow-private-endpoints")
			body["allow_private_endpoints"] = v
		}
		if flags.Changed("issue-prefix") {
			// Sent verbatim, empty string included: the server reads "" as
			// "clear it", after which the prefix falls back to the first three
			// letters of the slug. No local uniqueness check — since #1797 the
			// issue counter is keyed on (workspace_id, prefix), so two crews
			// sharing a prefix share one sequence and interleave instead of
			// colliding. Rejecting a duplicate here would refuse a legitimate
			// crew ("Engine" alongside "Engineering") for a problem that no
			// longer exists.
			//
			// No local FORMAT check either, deliberately. #2035 put
			// `^[A-Za-z0-9_-]{1,16}$` on the write path in crews_update.go, so
			// it covers the web UI and every other client at once; duplicating
			// it here would only mean two rules to keep in step, and the
			// server's 400 already names the field and states the rule.
			v, _ := flags.GetString("issue-prefix")
			body["issue_prefix"] = v
		}
		pkgRegistries, _ := flags.GetBool("allow-package-registries")
		if flags.Changed("allowed-domains") || pkgRegistries {
			var base []string
			switch {
			case flags.Changed("allowed-domains"):
				v, _ := flags.GetString("allowed-domains")
				base = splitDomainsCSV(v)
			case pkgRegistries:
				// Preset-only update: fold the registries into the crew's
				// EXISTING allowed_domains rather than clobbering them.
				existing, ferr := fetchCrewAllowedDomains(client, crewID)
				if ferr != nil {
					return fmt.Errorf("fetch current allowed domains to merge registry preset: %w", ferr)
				}
				base = existing
			}
			if pkgRegistries {
				base = mergeDomains(base, sidecar.PackageRegistryDomains)
			} else {
				base = mergeDomains(base, nil) // dedup + normalize
			}
			// A restricted crew with no domains is meaningful (locks egress),
			// so send an explicit empty array rather than dropping the field.
			if base == nil {
				base = []string{}
			}
			body["allowed_domains"] = base
		}

		if len(body) == 0 {
			return fmt.Errorf("no fields to update")
		}

		resp, err := client.Patch("/api/v1/crews/"+crewID, body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		// #1638: the response body used to be discarded. It carries the
		// sizing advisories now — a crew shrunk below what one agent needs
		// is accepted, and this is the only place the operator hears about
		// it before the first OOM-killed run.
		var updated struct {
			Warnings               []string `json:"warnings" yaml:"warnings"`
			AllowCodexOuterSandbox *bool    `json:"allow_codex_outer_sandbox" yaml:"allow_codex_outer_sandbox"`
		}
		if err := cli.ReadJSON(resp, &updated); err != nil {
			return err
		}

		if flags.Changed("allow-codex-outer-sandbox") {
			want, _ := flags.GetBool("allow-codex-outer-sandbox")
			if updated.AllowCodexOuterSandbox == nil || *updated.AllowCodexOuterSandbox != want {
				return fmt.Errorf("server did not acknowledge Codex outer-isolation consent; upgrade the server before using this flag")
			}
		}

		cli.PrintSuccess("Crew updated successfully.")
		for _, warning := range updated.Warnings {
			cli.PrintWarning(warning)
		}
		return nil
	},
}

var crewDeleteCmd = &cobra.Command{
	Use:   "delete <slug-or-id>",
	Short: "Delete a crew",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		// The crew is resolved BEFORE the prompt, not after: the prompt has to
		// name what it is about to destroy, and that is a property of the crew
		// (#1709). The cost is that an unresolvable slug now fails before the
		// question instead of after the answer, which is the better order
		// anyway.
		client := newAPIClient()
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}

		prompt := fmt.Sprintf("Delete crew %q?\n\nRemoving a verified runtime stops its processes and loses its container writable layer.\nAutomatic cleanup preserves mounted persistent data; older runtimes may need manual cleanup.", args[0])
		if warning := crewSidecarDeleteWarning(client, crewID); warning != "" {
			prompt += "\n\n" + warning
		}
		if err := confirmAction(cmd, prompt); err != nil {
			return err
		}

		resp, err := client.Delete("/api/v1/crews/" + crewID)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		// What actually happened to the sidecars. The prompt above named the
		// volumes this was going to delete; if the server did not delete them —
		// because the daemon refused, or the provider has no sidecar support —
		// the operator has to hear it here rather than believe
		// a promise the server could not keep.
		var deleted struct {
			Cleanup *struct {
				Scope string `json:"scope" yaml:"scope"`
				State string `json:"state" yaml:"state"`
			} `json:"cleanup" yaml:"cleanup"`
			SidecarTeardown struct {
				Status string `json:"status" yaml:"status"`
				Reason string `json:"reason" yaml:"reason"`
			} `json:"sidecar_teardown" yaml:"sidecar_teardown"`
			RemovedCredentials []string `json:"removed_credentials" yaml:"removed_credentials"`
		}
		// Read defensively: the crew is ALREADY deleted at this point, so a body
		// this build cannot parse (an older server answering 204, a proxy
		// rewriting it) must not turn a successful delete into a command error.
		// A body that is present and unparseable is still worth a word — that is
		// the case where an outcome existed and was lost.
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		unreadable := readErr != nil
		if !unreadable && len(bytes.TrimSpace(body)) > 0 {
			unreadable = json.Unmarshal(body, &deleted) != nil
		}
		// -f json gets the server's outcome document (cleanup,
		// sidecar_teardown, removed_credentials) — or, when there is none to
		// give, a document that says the crew is gone and nothing more.
		machineBody := body
		if unreadable {
			machineBody = nil
		}
		if handled, err := machineMutationResult(cmd, machineBody, map[string]any{"deleted": true, "crew_id": crewID}); handled {
			return err
		}

		cli.PrintSuccess("Crew deleted.")
		if len(deleted.RemovedCredentials) > 0 {
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed auto-managed service credentials: %s\n", strings.Join(deleted.RemovedCredentials, ", "))
		}
		if deleted.Cleanup != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Runtime cleanup (%s): %s. Inspect with crewship admin cleanup or local doctor cleanup.\n", deleted.Cleanup.Scope, deleted.Cleanup.State)
		}
		switch {
		case unreadable:
			cli.PrintWarning("Could not read what happened to the crew's sidecar services — " +
				"check `docker ps` / `docker volume ls` if it declared any.")
		case deleted.SidecarTeardown.Status == "skipped" || deleted.SidecarTeardown.Status == "failed":
			cli.PrintWarning("Sidecar services were NOT removed: " + deleted.SidecarTeardown.Reason)
		case deleted.SidecarTeardown.Status == "unsupported":
			cli.PrintWarning("This container provider cannot remove sidecar services; " +
				"any the crew had are still running.")
		}
		return nil
	},
}

// Length bounds POST /api/v1/crew-ai-suggest enforces on the goal, in BYTES of
// UTF-8 — the unit the handler's len(string) counts. Counting runes here would
// refuse goals the server accepts, so the checks below use len() too and the
// messages say bytes rather than "characters". They are restated here rather
// than imported because this file is compiled into the `clionly` build, whose
// entire point is that the daemon dependency graph — internal/api included —
// is absent. TestCrewSuggestLocalBounds_MatchTheHandler pins the numbers to
// api.CrewAISuggestMin/MaxDescription and
// TestAcceptance_CrewSuggest_LocalBoundIsBytesLikeTheServer pins the unit.
const (
	crewSuggestMinGoalLen = 10
	crewSuggestMaxGoalLen = 2000
)

var crewSuggestCmd = &cobra.Command{
	Use:   "suggest",
	Short: "Get AI-powered crew suggestions based on a goal",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		goal, _ := cmd.Flags().GetString("goal")
		goal = strings.TrimSpace(goal)
		if goal == "" {
			return cli.WithExitCode(fmt.Errorf("--goal is required"), cli.ExitValidation)
		}
		// Refuse locally what the endpoint would refuse anyway, because its
		// message names `description` — a field this command exposes no flag
		// for, so the user is told to fix something they cannot see. Same
		// reasoning as the retired-role refusal in #2191, and the same exit
		// code, so moving the check between tiers does not change what a
		// script sees. Everything else still goes to the server, which owns
		// what is valid.
		if len(goal) < crewSuggestMinGoalLen {
			return cli.WithExitCode(fmt.Errorf(
				"--goal must be at least %d bytes of UTF-8 (got %d) — describe what the crew should accomplish, e.g. --goal %q",
				crewSuggestMinGoalLen, len(goal), "triage inbound GitHub issues and draft release notes"),
				cli.ExitValidation)
		}
		if len(goal) > crewSuggestMaxGoalLen {
			return cli.WithExitCode(fmt.Errorf(
				"--goal must be at most %d bytes of UTF-8 (got %d)", crewSuggestMaxGoalLen, len(goal)),
				cli.ExitValidation)
		}

		client := newAPIClient()
		// The key is `description`: that is what CrewAIHandler.Suggest decodes
		// (api.CrewAISuggestRequest). Posting `goal` here made every
		// invocation of this command a 400 (#2201). The flag stays --goal —
		// docs/cli/crew.mdx, the OpenAPI request schema and the web wizard all
		// already agree the wire field is `description`.
		resp, err := client.Post("/api/v1/crew-ai-suggest", map[string]string{"description": goal})
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var result struct {
			CrewName    string `json:"crew_name" yaml:"crew_name"`
			Description string `json:"description" yaml:"description"`
			Agents      []struct {
				Name      string `json:"name" yaml:"name"`
				RoleTitle string `json:"role_title" yaml:"role_title"`
				AgentRole string `json:"agent_role" yaml:"agent_role"`
			} `json:"agents" yaml:"agents"`
		}
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}

		fmt.Printf("Suggested crew: %s\n", sanitizeTerminal(result.CrewName))
		fmt.Printf("Description: %s\n\n", sanitizeTerminal(result.Description))
		fmt.Println("Agents:")
		for _, a := range result.Agents {
			fmt.Printf("  - %s (%s, %s)\n",
				sanitizeTerminal(a.Name),
				sanitizeTerminal(a.RoleTitle),
				sanitizeTerminal(a.AgentRole),
			)
		}
		return nil
	},
}

func init() {
	crewCreateCmd.Flags().String("name", "", "Crew name (required)")
	crewCreateCmd.Flags().String("slug", "", "Crew slug (auto from name)")
	crewCreateCmd.Flags().String("description", "", "Description")
	crewCreateCmd.Flags().String("color", "", "Hex color (#3B82F6)")
	crewCreateCmd.Flags().String("icon", "", "Lucide icon name (e.g. code, rocket, terminal)")
	crewCreateCmd.Flags().Int("memory-mb", 0, "Container memory limit in MB")
	crewCreateCmd.Flags().Float64("cpus", 0, "Container CPU limit")
	crewCreateCmd.Flags().Int("ttl", 0, "Auto-stop after idle hours (0 = never stop)")
	crewCreateCmd.Flags().String("network-mode", "", "Network policy mode: free or restricted")
	crewCreateCmd.Flags().String("runtime-image", "", "Base image for the crew container (see `crewship features base-images`); default is the server's")
	crewCreateCmd.Flags().String("allowed-domains", "", "Comma-separated allowed domains for restricted mode (supports *.example.com wildcards)")
	crewCreateCmd.Flags().Bool("allow-package-registries", false, "Also allow the common package registries (npm, pip, cargo, go, apt, Docker Hub)")
	crewCreateCmd.Flags().Bool("allow-private-endpoints", false, "Allow agents to reach a private/LAN model endpoint (RFC1918/loopback); link-local/metadata stay blocked")

	crewUpdateCmd.Flags().String("name", "", "Crew name")
	crewUpdateCmd.Flags().String("description", "", "Description")
	crewUpdateCmd.Flags().String("color", "", "Hex color")
	crewUpdateCmd.Flags().String("icon", "", "Lucide icon name (e.g. code, rocket, terminal)")
	crewUpdateCmd.Flags().Int("memory-mb", 0, "Container memory limit in MB")
	crewUpdateCmd.Flags().Float64("cpus", 0, "Container CPU limit")
	crewUpdateCmd.Flags().Int("ttl", -1, "Auto-stop after idle hours (0 = disable TTL)")
	crewUpdateCmd.Flags().String("network-mode", "", "Network policy mode: free or restricted")
	crewUpdateCmd.Flags().String("allowed-domains", "", "Comma-separated allowed domains for restricted mode (supports *.example.com wildcards)")
	crewUpdateCmd.Flags().Bool("allow-package-registries", false, "Append the common package registries (npm, pip, cargo, go, apt, Docker Hub) to the crew's allowed domains")
	crewUpdateCmd.Flags().Bool("allow-private-endpoints", false, "Allow agents to reach a private/LAN model endpoint (RFC1918/loopback); link-local/metadata stay blocked")
	crewUpdateCmd.Flags().Bool("allow-codex-outer-sandbox", false, "Opt this crew into qualified outer-container isolation for Codex only (OWNER/ADMIN); requires immutable runtime preflight")
	crewUpdateCmd.Flags().String("issue-prefix", "", "Issue identifier prefix, e.g. ENG for ENG-42; must match ^[A-Za-z0-9_-]{1,16}$ (empty string clears it: identifiers then use the first three letters of the slug)")

	crewDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation")

	crewSuggestCmd.Flags().String("goal", "", "What should this crew accomplish? (required)")
}
