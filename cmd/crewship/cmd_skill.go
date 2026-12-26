package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// boolFlag turns a CLI bool into the "1"/"" string the API expects so we can
// pass it through queryString without a special-case caller.
func boolFlag(v bool) string {
	if v {
		return "1"
	}
	return ""
}

var skillCmd = &cobra.Command{
	Use:   "skill",
	Short: "Manage skills",
}

var skillListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all skills in the workspace",
	Long: `List skills in the workspace, optionally narrowed by metadata or installation state.

Filters compose: --category=CODING --maturity=OFFICIAL returns OFFICIAL skills
in CODING. --installed-for restricts to skills currently assigned to a single
agent (slug or ID); --installed alone returns the workspace-wide installed set.

--lifecycle keeps only skills in one curator state (active, stale, archived or
deprecated — the keeper sweep's verdict, see 'skill archive'). The server
returns every state; the filter is applied to its rows, so the machine
formats carry the same rows the table shows.

Examples:
  crewship skill list --lifecycle stale
  crewship skill list --maturity OFFICIAL
  crewship skill list --vendor anthropic --category DESIGN
  crewship skill list --installed-for viktor
  crewship skill list --search pdf`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		category, _ := cmd.Flags().GetString("category")
		source, _ := cmd.Flags().GetString("source")
		vendor, _ := cmd.Flags().GetString("vendor")
		maturity, _ := cmd.Flags().GetString("maturity")
		runtime, _ := cmd.Flags().GetString("runtime")
		search, _ := cmd.Flags().GetString("search")
		installedFlag, _ := cmd.Flags().GetBool("installed")
		installedForRaw, _ := cmd.Flags().GetString("installed-for")
		lifecycle, _ := cmd.Flags().GetString("lifecycle")
		lifecycle = strings.ToLower(strings.TrimSpace(lifecycle))
		if lifecycle != "" && !validSkillLifecycle[lifecycle] {
			return fmt.Errorf("invalid --lifecycle %q (want active|stale|archived|deprecated)", lifecycle)
		}

		var installedFor string
		if installedForRaw != "" {
			id, err := resolveAgentID(client, installedForRaw)
			if err != nil {
				return fmt.Errorf("resolve --installed-for agent: %w", err)
			}
			installedFor = id
		}

		path := "/api/v1/skills" + queryString(
			"category", strings.ToUpper(category),
			"source", strings.ToUpper(source),
			"vendor", vendor,
			"maturity", strings.ToUpper(maturity),
			"runtime", strings.ToUpper(runtime),
			"search", search,
			"installed_for_agent_id", installedFor,
			"installed", boolFlag(installedFlag),
		)

		resp, err := client.Get(path)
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
		if _, err := listValue(raw); err != nil {
			return err
		}
		docs, err := serverRows(raw)
		if err != nil {
			return err
		}
		var skills []struct {
			ID         string  `json:"id" yaml:"id"`
			Slug       string  `json:"slug" yaml:"slug"`
			Name       string  `json:"display_name" yaml:"display_name"`
			Category   string  `json:"category" yaml:"category"`
			Version    string  `json:"version" yaml:"version"`
			Source     string  `json:"source" yaml:"source"`
			Vendor     *string `json:"vendor" yaml:"vendor"`
			Maturity   string  `json:"maturity" yaml:"maturity"`
			ScanStatus string  `json:"scan_status" yaml:"scan_status"`
			// LifecycleState is the keeper sweep's verdict; empty from a
			// server that predates it (read as active).
			LifecycleState string `json:"lifecycle_state" yaml:"lifecycle_state"`
			// Locked: a curator holds the skill against autonomous rewrites.
			Locked bool `json:"locked" yaml:"locked"`
			// Workspace-scoped (#3032): agents of this workspace holding
			// the skill, and this workspace's invocations.
			InstalledOn []struct {
				AgentSlug          string   `json:"agent_slug" yaml:"agent_slug"`
				MissingCredentials []string `json:"missing_credentials" yaml:"missing_credentials"`
			} `json:"installed_on,omitempty" yaml:"installed_on,omitempty"`
			Usage struct {
				Uses7d     int     `json:"uses_7d" yaml:"uses_7d"`
				Uses30d    int     `json:"uses_30d" yaml:"uses_30d"`
				Errors7d   int     `json:"errors_7d" yaml:"errors_7d"`
				UsesTotal  int     `json:"uses_total" yaml:"uses_total"`
				LastUsedAt *string `json:"last_used_at" yaml:"last_used_at"`
			} `json:"usage" yaml:"usage"`
		}
		if err := json.Unmarshal(raw, &skills); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		if len(skills) != len(docs) {
			return fmt.Errorf("decode response: %d rows read as %d", len(docs), len(skills))
		}

		// The machine formats carry the server's rows, not this struct: it
		// declares what the table needs, and the server's skill row has
		// grown well past it (#4508). docs[i] and skills[i] are the same row.
		f := newFormatter()
		headers := []string{"SLUG", "VENDOR", "NAME", "CATEGORY", "MATURITY", "SOURCE", "SCAN", "LIFECYCLE", "LOCKED", "AGENTS", "USES 7D", "USES 30D"}
		var rows [][]string
		kept := []cli.RawJSON{}
		for i, s := range skills {
			state := skillLifecycleOf(s.LifecycleState)
			if lifecycle != "" && state != lifecycle {
				continue
			}
			kept = append(kept, docs[i])
			vendor := "—"
			if s.Vendor != nil && *s.Vendor != "" {
				vendor = *s.Vendor
			}
			rows = append(rows, []string{s.Slug, vendor, s.Name, s.Category, s.Maturity, s.Source, s.ScanStatus, state, skillLockedLabel(s.Locked),
				strconv.Itoa(len(s.InstalledOn)), strconv.Itoa(s.Usage.Uses7d), strconv.Itoa(s.Usage.Uses30d)})
		}
		return f.Auto(kept, headers, rows)
	},
}

var skillGetCmd = &cobra.Command{
	Use:   "get <slug-or-id>",
	Short: "Show skill details",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		// #1177: one request on the CUID fast path (verify == fetch).
		resp, _, err := getByRef(client, "/api/v1/skills/", args[0], resolveSkillID)
		if err != nil {
			return err
		}

		raw, err := readServerDocument(resp)
		if err != nil {
			return err
		}
		var skill struct {
			ID          string  `json:"id" yaml:"id"`
			Name        string  `json:"display_name" yaml:"display_name"`
			Slug        string  `json:"slug" yaml:"slug"`
			Category    string  `json:"category" yaml:"category"`
			Version     string  `json:"version" yaml:"version"`
			Source      string  `json:"source" yaml:"source"`
			Description *string `json:"description" yaml:"description"`
			Author      *string `json:"author" yaml:"author"`
			ToolCount   *int    `json:"tool_count" yaml:"tool_count"`
			CreatedAt   string  `json:"created_at" yaml:"created_at"`
			Maturity    string  `json:"maturity" yaml:"maturity"`
			ScanStatus  string  `json:"scan_status" yaml:"scan_status"`
			// LifecycleState, NeedsCredentials, Usage and InstalledOn are the
			// workspace view the library card shows (#3032).
			LifecycleState   string   `json:"lifecycle_state" yaml:"lifecycle_state"`
			Locked           bool     `json:"locked" yaml:"locked"`
			NeedsCredentials []string `json:"needs_credentials" yaml:"needs_credentials"`
			Usage            struct {
				Uses7d     int     `json:"uses_7d" yaml:"uses_7d"`
				Uses30d    int     `json:"uses_30d" yaml:"uses_30d"`
				Errors7d   int     `json:"errors_7d" yaml:"errors_7d"`
				Errors30d  int     `json:"errors_30d" yaml:"errors_30d"`
				UsesTotal  int     `json:"uses_total" yaml:"uses_total"`
				LastUsedAt *string `json:"last_used_at" yaml:"last_used_at"`
			} `json:"usage" yaml:"usage"`
			InstalledOn []skillInstallation `json:"installed_on" yaml:"installed_on"`
		}
		if err := json.Unmarshal(raw, &skill); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}

		f := newFormatter()
		author := "-"
		if skill.Author != nil {
			author = *skill.Author
		}
		tools := "-"
		if skill.ToolCount != nil {
			tools = fmt.Sprintf("%d", *skill.ToolCount)
		}
		// Description rendered separately via glamour below (see bottom).
		pairs := [][]string{
			{"Name", skill.Name},
			{"Slug", skill.Slug},
			{"ID", skill.ID},
			{"Category", skill.Category},
			{"Version", skill.Version},
			{"Source", skill.Source},
			{"Author", author},
			{"Tools", tools},
			{"Maturity", dashIfEmpty(skill.Maturity)},
			{"Scan", dashIfEmpty(skill.ScanStatus)},
			{"Lifecycle", skillLifecycleOf(skill.LifecycleState)},
			{"Locked", skillLockedLabel(skill.Locked)},
			{"Needs credentials", dashIfEmpty(strings.Join(skill.NeedsCredentials, ", "))},
			{"Uses 7d/30d", fmt.Sprintf("%d / %d (errors %d / %d, total %d)", skill.Usage.Uses7d, skill.Usage.Uses30d,
				skill.Usage.Errors7d, skill.Usage.Errors30d, skill.Usage.UsesTotal)},
			{"Last used", skillLastUsed(skill.Usage.LastUsedAt)},
			{"Installed on", skillInstalledOnLine(skill.InstalledOn)},
			{"Created", skill.CreatedAt},
		}
		// Machine formats get the server's document; the struct above is the
		// human view's reading of it (#4508).
		if err := f.AutoDetail(cli.RawJSON(raw), pairs); err != nil {
			return err
		}

		// Render markdown description below the metadata table, but ONLY for
		// human-facing formats. JSON/YAML/quiet already include description
		// in the serialized struct.
		if skill.Description != nil && *skill.Description != "" &&
			(f.Format == "" || f.Format == "table") {
			fmt.Fprintln(f.Writer)
			fmt.Fprintf(f.Writer, "%sDescription:%s\n", cli.Bold, cli.Reset)
			f.Markdown(*skill.Description)
		}
		return nil
	},
}

var skillImportCmd = &cobra.Command{
	Use:   "import [url]",
	Short: "Import skill(s): a single SKILL.md from URL/file, or a whole repo with --repo",
	Long: `Import skill(s) into the workspace.

Single SKILL.md from a URL or local file:
  crewship skill import https://raw.githubusercontent.com/owner/repo/main/skills/my-skill/SKILL.md
  crewship skill import --file ./SKILL.md

Whole git repo (walks for **/SKILL.md, license-gated):
  crewship skill import --repo https://github.com/anthropics/skills
  crewship skill import --repo https://github.com/vercel-labs/agent-skills --paths 'skills/*' --dry-run
  crewship skill import --repo https://github.com/foo/private --unsafe-license

The --repo flow shells out to git on the server with --depth 1 --filter=blob:none. Each SKILL.md is parsed, license-checked against the SPDX allowlist (MIT, Apache-2.0, BSD-2/3, ISC, CC0-1.0, MPL-2.0, Unlicense, 0BSD), and then written. --unsafe-license overrides the allowlist for one batch. --dry-run reports what would import without writing rows.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		fileFlag, _ := cmd.Flags().GetString("file")
		repoFlag, _ := cmd.Flags().GetString("repo")
		refFlag, _ := cmd.Flags().GetString("ref")
		pathsFlag, _ := cmd.Flags().GetStringSlice("paths")
		vendorFlag, _ := cmd.Flags().GetString("vendor")
		unsafeFlag, _ := cmd.Flags().GetBool("unsafe-license")
		dryFlag, _ := cmd.Flags().GetBool("dry-run")

		client := newAPIClient()
		wsID := client.GetWorkspaceID()
		if wsID == "" {
			return fmt.Errorf("workspace ID could not be resolved")
		}

		// --repo path takes priority — single-skill flags are ignored
		// when --repo is set so the caller can't accidentally do both.
		if repoFlag != "" {
			body := map[string]interface{}{
				"git_url":              repoFlag,
				"git_ref":              refFlag,
				"paths":                pathsFlag,
				"vendor":               vendorFlag,
				"allow_unsafe_license": unsafeFlag,
				"dry_run":              dryFlag,
			}
			resp, err := client.Post("/api/v1/workspaces/"+wsID+"/skills/bulk-import", body)
			if err != nil {
				return err
			}
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			var result struct {
				Source        string `json:"source" yaml:"source"`
				TotalFound    int    `json:"total_found" yaml:"total_found"`
				TotalImported int    `json:"total_imported" yaml:"total_imported"`
				Truncated     bool   `json:"truncated" yaml:"truncated"`
				Imported      []struct {
					SkillID string `json:"skill_id" yaml:"skill_id"`
					Slug    string `json:"slug" yaml:"slug"`
					Created bool   `json:"created" yaml:"created"`
				} `json:"imported" yaml:"imported"`
				Skipped []struct {
					Path   string `json:"path" yaml:"path"`
					Slug   string `json:"slug" yaml:"slug"`
					Reason string `json:"reason" yaml:"reason"`
				} `json:"skipped" yaml:"skipped"`
			}
			if err := cli.ReadJSON(resp, &result); err != nil {
				return err
			}
			fmt.Printf("Source: %s\n", result.Source)
			fmt.Printf("Found %d SKILL.md files; imported %d\n", result.TotalFound, result.TotalImported)
			for _, s := range result.Imported {
				verb := "updated"
				if s.Created {
					verb = "created"
				}
				fmt.Printf("  + %s %s (%s)\n", verb, s.Slug, s.SkillID)
			}
			if len(result.Skipped) > 0 {
				fmt.Printf("Skipped (%d):\n", len(result.Skipped))
				for _, s := range result.Skipped {
					fmt.Printf("  - %s — %s\n", s.Path, s.Reason)
				}
			}
			if result.Truncated {
				// Surface as a non-zero exit so CI/scripted callers can
				// detect "we didn't import everything you asked for".
				return fmt.Errorf("bulk import truncated: walker stopped after %d files; "+
					"split the source repo or raise the server-side maxBulkSkills cap",
					result.TotalFound)
			}
			cli.PrintSuccess(fmt.Sprintf("Bulk import complete: %d/%d", result.TotalImported, result.TotalFound))
			return nil
		}

		body := map[string]interface{}{
			"allow_unsafe_license": unsafeFlag,
		}
		if fileFlag != "" {
			data, err := os.ReadFile(fileFlag)
			if err != nil {
				return fmt.Errorf("read file: %w", err)
			}
			body["content"] = string(data)
			body["source"] = "file"
		} else if len(args) > 0 {
			body["url"] = args[0]
			body["source"] = "url"
		} else {
			return fmt.Errorf("provide a URL argument, --file, or --repo")
		}

		resp, err := client.Post("/api/v1/workspaces/"+wsID+"/skills/import", body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var result struct {
			ID   string `json:"id" yaml:"id"`
			Slug string `json:"slug" yaml:"slug"`
			Name string `json:"display_name" yaml:"display_name"`
		}
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}

		cli.PrintSuccess(fmt.Sprintf("Skill imported: %s (%s)", result.Slug, result.ID))
		return nil
	},
}

var skillAssignCmd = &cobra.Command{
	Use:   "assign <skill-slug> [agent-slug]",
	Short: "Assign a skill to an agent or to every agent in a crew",
	Long: `Assign a skill to one agent, several agents, or every agent in a crew.

Single agent (positional, backwards-compatible with v0.1):
  crewship skill assign my-skill viktor

Multiple agents at once:
  crewship skill assign my-skill --to-agents viktor,nela,martin

Whole crew:
  crewship skill assign my-skill --to-crew engineering

The crew form resolves the crew slug, fans out to every agent in it,
and reports a per-agent summary. Already-assigned agents are treated
as success (idempotent — same shape as the API).`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		skillID, err := resolveSkillID(client, args[0])
		if err != nil {
			return err
		}

		toAgents, _ := cmd.Flags().GetStringSlice("to-agents")
		toCrew, _ := cmd.Flags().GetString("to-crew")

		targets, err := resolveAssignTargets(client, args, toAgents, toCrew)
		if err != nil {
			return err
		}
		return runAssignFanout(client, skillID, args[0], targets, "assign")
	},
}

var skillUnassignCmd = &cobra.Command{
	Use:   "unassign <skill-slug> [agent-slug]",
	Short: "Remove a skill from an agent, several agents, or a whole crew",
	Long: `Inverse of assign. Same target flags:
  --to-agents agent1,agent2  --to-crew engineering

Reports per-agent failures rather than aborting on the first one so a
single missing assignment doesn't block the rest.`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		skillID, err := resolveSkillID(client, args[0])
		if err != nil {
			return err
		}

		toAgents, _ := cmd.Flags().GetStringSlice("to-agents")
		toCrew, _ := cmd.Flags().GetString("to-crew")

		targets, err := resolveAssignTargets(client, args, toAgents, toCrew)
		if err != nil {
			return err
		}
		return runAssignFanout(client, skillID, args[0], targets, "unassign")
	},
}

// resolveAssignTargets reconciles the three ways a user can name
// agents (positional arg, --to-agents list, --to-crew slug) into a
// flat list of agent IDs. Exactly one source must be set; mixing them
// would be ambiguous so we reject up-front rather than silently
// preferring one.
func resolveAssignTargets(client *cli.Client, positional, toAgents []string, toCrew string) ([]assignTarget, error) {
	hasPositional := len(positional) >= 2 && positional[1] != ""
	hasList := len(toAgents) > 0
	hasCrew := toCrew != ""

	count := 0
	for _, b := range []bool{hasPositional, hasList, hasCrew} {
		if b {
			count++
		}
	}
	if count == 0 {
		return nil, fmt.Errorf("specify an agent (positional), --to-agents=a,b or --to-crew=<slug>")
	}
	if count > 1 {
		return nil, fmt.Errorf("pick one of: positional agent, --to-agents, --to-crew")
	}

	switch {
	case hasPositional:
		id, err := resolveAgentID(client, positional[1])
		if err != nil {
			return nil, err
		}
		return []assignTarget{{slug: positional[1], id: id}}, nil
	case hasList:
		out := make([]assignTarget, 0, len(toAgents))
		for _, slug := range toAgents {
			slug = strings.TrimSpace(slug)
			if slug == "" {
				continue
			}
			id, err := resolveAgentID(client, slug)
			if err != nil {
				return nil, fmt.Errorf("resolve %q: %w", slug, err)
			}
			out = append(out, assignTarget{slug: slug, id: id})
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("--to-agents was empty after parsing")
		}
		return out, nil
	default:
		return resolveCrewMembers(client, toCrew)
	}
}

type assignTarget struct {
	slug string
	id   string
}

// resolveCrewMembers fetches all agents in a crew (by slug or ID) and
// returns them as assign targets. The /api/v1/agents response only
// carries crew_id (not crew_slug), so we resolve slug → id first via
// /api/v1/crews and then filter the agent list locally. An earlier
// implementation tried to match on a non-existent crew_slug field
// and fell back to "return every agent in the workspace" when the
// match was empty — which is exactly the kind of broadcast a fan-out
// command must NEVER do.
func resolveCrewMembers(client *cli.Client, crewSlugOrID string) ([]assignTarget, error) {
	crewID, err := resolveCrewID(client, crewSlugOrID)
	if err != nil {
		return nil, err
	}

	resp, err := client.Get("/api/v1/agents")
	if err != nil {
		return nil, err
	}
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var agents []struct {
		ID     string `json:"id" yaml:"id"`
		Slug   string `json:"slug" yaml:"slug"`
		CrewID string `json:"crew_id" yaml:"crew_id"`
	}
	if err := cli.ReadJSON(resp, &agents); err != nil {
		return nil, fmt.Errorf("decode agents: %w", err)
	}
	var out []assignTarget
	for _, a := range agents {
		if a.CrewID == crewID {
			out = append(out, assignTarget{slug: a.Slug, id: a.ID})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("crew %q has no agents", crewSlugOrID)
	}
	return out, nil
}

// runAssignFanout calls the per-agent endpoint for each target and
// surfaces a per-agent table at the end. Errors are collected, not
// fatal — if 3 of 5 succeed the user wants to see which 2 failed
// rather than the command aborting on the first.
func runAssignFanout(client *cli.Client, skillID, skillLabel string, targets []assignTarget, op string) error {
	var failures []string
	// runOne issues a single request and centralises body-close so an
	// early-return on cli.CheckError doesn't leak a connection. The
	// previous loop only closed on the success branch, leaking one
	// keepalive socket per agent on every error in a fan-out — fine
	// for one agent, gnarly across a 50-agent crew on a flaky network.
	runOne := func(target assignTarget) error {
		var r *http.Response
		var err error
		if op == "assign" {
			r, err = client.Post("/api/v1/agents/"+target.id+"/skills", map[string]string{
				"skill_id": skillID,
			})
		} else {
			r, err = client.Delete("/api/v1/agents/" + target.id + "/skills/" + skillID)
		}
		if err != nil {
			return err
		}
		defer r.Body.Close()
		return cli.CheckError(r)
	}
	for _, t := range targets {
		if err := runOne(t); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", t.slug, err))
		}
	}

	verb := "assigned to"
	if op == "unassign" {
		verb = "removed from"
	}
	if len(failures) == 0 {
		cli.PrintSuccess(fmt.Sprintf("Skill %s %s %d agent(s)", skillLabel, verb, len(targets)))
		return nil
	}
	for _, f := range failures {
		fmt.Fprintln(os.Stderr, "  ! "+f)
	}
	return fmt.Errorf("%s failed for %d of %d agents", op, len(failures), len(targets))
}

func resolveSkillID(client *cli.Client, slugOrID string) (string, error) {
	if looksLikeCUID(slugOrID) {
		ok, err := cuidExists(client, "/api/v1/skills/"+slugOrID)
		if err != nil {
			return "", fmt.Errorf("resolve skill: %w", err)
		}
		if ok {
			return slugOrID, nil
		}
		// Miss: slugOrID only looks like a CUID — fall through to the
		// slug scan below instead of forwarding a doomed id (#1075).
	}

	resp, err := client.Get("/api/v1/skills")
	if err != nil {
		return "", fmt.Errorf("resolve skill: %w", err)
	}
	if err := cli.CheckError(resp); err != nil {
		return "", err
	}

	var skills []struct {
		ID   string `json:"id" yaml:"id"`
		Slug string `json:"slug" yaml:"slug"`
	}
	if err := cli.ReadJSON(resp, &skills); err != nil {
		return "", err
	}

	for _, s := range skills {
		if s.Slug == slugOrID {
			return s.ID, nil
		}
	}
	return "", cli.NotFoundf("skill not found: %s", slugOrID)
}

var skillCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Generate a new skill via LLM authoring (skill-creator pattern)",
	Long: `Generate a new SKILL.md from a free-form prompt.

The server calls Anthropic with a condensed skill-creator system prompt
(github.com/anthropics/skills/skills/skill-creator) and writes the
result to the workspace skills table with source=GENERATED.

Requires an active Anthropic API key credential in the workspace
(provider=ANTHROPIC, type=API_KEY). Add one under Settings ›
Credentials before running.

Example:
  crewship skill create --slug pdf-cleanup \
    --prompt "Help users sanitise PDFs: strip metadata, remove embedded JS, flatten forms"`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		slug, _ := cmd.Flags().GetString("slug")
		prompt, _ := cmd.Flags().GetString("prompt")
		model, _ := cmd.Flags().GetString("model")
		printOnly, _ := cmd.Flags().GetBool("print")

		if slug == "" || prompt == "" {
			return fmt.Errorf("--slug and --prompt are required")
		}

		client := newAPIClient()
		wsID := client.GetWorkspaceID()
		if wsID == "" {
			return fmt.Errorf("workspace ID could not be resolved")
		}

		body := map[string]interface{}{
			"slug":   slug,
			"prompt": prompt,
		}
		if model != "" {
			body["model"] = model
		}

		resp, err := client.Post("/api/v1/workspaces/"+wsID+"/skills/generate", body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var result struct {
			SkillID    string `json:"skill_id" yaml:"skill_id"`
			Slug       string `json:"slug" yaml:"slug"`
			Content    string `json:"content" yaml:"content"`
			ScanStatus string `json:"scan_status" yaml:"scan_status"`
			ScanReason string `json:"scan_reason" yaml:"scan_reason"`
			Quality    string `json:"description_quality" yaml:"description_quality"`
		}
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}

		// The scan verdict is the reason this result has to be machine-
		// readable: a FLAGGED skill is created anyway and the caller is
		// expected to look before assigning it. On stderr in English, an
		// agent pipeline never sees it.
		//
		// --print asks for the raw SKILL.md instead of the summary, and that
		// is a HUMAN rendering choice: the generated content is already a
		// field of the machine document, so `-f json --print` emits the
		// document (content included) rather than dumping markdown in front
		// of it and breaking the parse.
		return resolvedFormatter(cmd).AutoHuman(result, func() {
			if printOnly {
				fmt.Println(result.Content)
				return
			}
			cli.PrintSuccess(fmt.Sprintf("Generated skill: %s (%s)", result.Slug, result.SkillID))
			if result.Quality != "" {
				fmt.Fprintf(os.Stderr, "Description quality: %s\n", result.Quality)
			}
			if result.ScanStatus == "FLAGGED" {
				fmt.Fprintf(os.Stderr, "Scan status: FLAGGED — %s\n", result.ScanReason)
				fmt.Fprintf(os.Stderr, "Review the skill body before assigning to an agent.\n")
			}
		})
	},
}

// skillLastUsed is the human "Last used" value: the time, or "never".
func skillLastUsed(at *string) string {
	if at == nil || *at == "" {
		return "never"
	}
	return *at
}

// validSkillLifecycle is internal/skills' LifecycleState vocabulary.
var validSkillLifecycle = map[string]bool{"active": true, "stale": true, "archived": true, "deprecated": true}

// skillLockedLabel renders the content-lock state for the table views.
func skillLockedLabel(locked bool) string {
	if locked {
		return "locked"
	}
	return "-"
}

// skillLifecycleOf reads an empty state (a server predating the sweep) as
// active, which is what that server meant.
func skillLifecycleOf(state string) string {
	if state == "" {
		return "active"
	}
	return strings.ToLower(state)
}

// skillInstalledOnLine names the agents holding a skill, each with the
// credentials it still lacks for it: "viktor, alex (missing GITHUB_TOKEN)".
func skillInstalledOnLine(agents []skillInstallation) string {
	if len(agents) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(agents))
	for _, a := range agents {
		part := a.AgentSlug
		if len(a.MissingCredentials) > 0 {
			part += " (missing " + strings.Join(a.MissingCredentials, ", ") + ")"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

// skillInstallation is one installed_on entry: an agent of this workspace
// holding the skill, and the credentials it needs but does not hold.
type skillInstallation struct {
	AgentSlug          string   `json:"agent_slug" yaml:"agent_slug"`
	MissingCredentials []string `json:"missing_credentials" yaml:"missing_credentials"`
}

func init() {
	skillListCmd.Flags().String("lifecycle", "", "Filter by curator lifecycle state (active, stale, archived, deprecated)")
	skillListCmd.Flags().String("category", "", "Filter by category (CODING, DATA, DEVOPS, ...)")
	skillListCmd.Flags().String("source", "", "Filter by source (BUNDLED, CUSTOM, GENERATED, MARKETPLACE, MANAGED)")
	skillListCmd.Flags().String("vendor", "", "Filter by vendor namespace (e.g. anthropic, community)")
	skillListCmd.Flags().String("maturity", "", "Filter by maturity (OFFICIAL, CURATED, COMMUNITY, EXPERIMENTAL)")
	skillListCmd.Flags().String("runtime", "", "Filter by runtime (INSTRUCTIONS, SCRIPT, MCP, HYBRID)")
	skillListCmd.Flags().String("search", "", "Substring match on name / display_name / description")
	skillListCmd.Flags().Bool("installed", false, "Only show skills installed on at least one agent in the workspace")
	skillListCmd.Flags().String("installed-for", "", "Only show skills installed on this agent (slug or ID)")

	skillImportCmd.Flags().String("file", "", "Path to local SKILL.md file (single skill)")
	skillImportCmd.Flags().String("repo", "", "Git URL to clone and walk for **/SKILL.md (bulk import)")
	skillImportCmd.Flags().String("ref", "", "Git ref (branch/tag) — only with --repo; defaults to repo's default branch")
	skillImportCmd.Flags().StringSlice("paths", nil, "Glob filters relative to repo root — only with --repo")
	skillImportCmd.Flags().String("vendor", "", "Override vendor namespace for imported skills (defaults to 'community')")
	skillImportCmd.Flags().Bool("unsafe-license", false, "Skip the SPDX license allowlist (use with caution)")
	skillImportCmd.Flags().Bool("dry-run", false, "Walk and parse but don't write to DB")

	skillAssignCmd.Flags().StringSlice("to-agents", nil, "Comma-separated agent slugs/IDs to assign (alternative to positional)")
	skillAssignCmd.Flags().String("to-crew", "", "Crew slug/ID — assign to every agent in this crew")
	skillUnassignCmd.Flags().StringSlice("to-agents", nil, "Comma-separated agent slugs/IDs to unassign")
	skillUnassignCmd.Flags().String("to-crew", "", "Crew slug/ID — unassign from every agent in this crew")

	skillCreateCmd.Flags().String("slug", "", "Skill slug (kebab-case identifier)")
	skillCreateCmd.Flags().String("prompt", "", "Free-form description of what the skill should do")
	skillCreateCmd.Flags().String("model", "", "Override LLM model (default: the catalog's Anthropic default)")
	skillCreateCmd.Flags().Bool("print", false, "Print generated SKILL.md to stdout instead of summary")

	skillCmd.AddCommand(skillListCmd)
	skillCmd.AddCommand(skillGetCmd)
	skillCmd.AddCommand(skillImportCmd)
	skillCmd.AddCommand(skillCreateCmd)
	skillCmd.AddCommand(skillAssignCmd)
	skillCmd.AddCommand(skillUnassignCmd)
}
