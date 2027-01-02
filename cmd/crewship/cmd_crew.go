package main

import (
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

var crewCmd = &cobra.Command{
	Use:   "crew",
	Short: "Manage crews",
}

var crewListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all crews in the workspace",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		limit, _ := cmd.Flags().GetInt("limit")
		offset, _ := cmd.Flags().GetInt("offset")
		search, _ := cmd.Flags().GetString("q")
		q := url.Values{}
		setListPaging(q, limit, offset)
		if search != "" {
			q.Set("q", search)
		}
		path := "/api/v1/crews"
		if len(q) > 0 {
			path += "?" + q.Encode()
		}

		client := newAPIClient()
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		if resp.Header.Get("X-Crew-Access-Mode") == "restricted" {
			return printSharedCrewList(resp)
		}

		var crews []struct {
			ID                     string  `json:"id" yaml:"id"`
			Name                   string  `json:"name" yaml:"name"`
			Slug                   string  `json:"slug" yaml:"slug"`
			Description            *string `json:"description" yaml:"description"`
			MemoryMB               int     `json:"container_memory_mb" yaml:"container_memory_mb"`
			CPUs                   float64 `json:"container_cpus" yaml:"container_cpus"`
			NetworkMode            string  `json:"network_mode" yaml:"network_mode"`
			AllowCodexOuterSandbox bool    `json:"allow_codex_outer_sandbox" yaml:"allow_codex_outer_sandbox"`
			// #1648: the configured mode is not necessarily the effective
			// one. Missing on an older server, where the zero value would
			// read as "not enforced" and mark every crew — so it is a
			// pointer, and absent means "this server does not report it".
			NetworkModeEnforced *bool   `json:"network_mode_enforced" yaml:"network_mode_enforced"`
			RuntimeImage        *string `json:"runtime_image" yaml:"runtime_image"`
			CachedImage         *string `json:"cached_image" yaml:"cached_image"`
			Count               struct {
				Agents  int `json:"agents" yaml:"agents"`
				Members int `json:"members" yaml:"members"`
			} `json:"_count" yaml:"_count"`
		}
		if err := readListJSON(resp, &crews); err != nil {
			return err
		}

		showRuntime, _ := cmd.Flags().GetBool("runtime")

		f := newFormatter()
		headers := []string{"SLUG", "NAME", "AGENTS", "NETWORK", "MEMORY", "CPUS"}
		if showRuntime {
			headers = append(headers, "RUNTIME", "CACHED", "PROVISIONED")
		}
		var rows [][]string
		for _, c := range crews {
			nm := networkModeDisplay(c.NetworkMode, c.NetworkModeEnforced)
			row := []string{
				c.Slug, c.Name,
				fmt.Sprintf("%d", c.Count.Agents),
				nm,
				fmt.Sprintf("%dMB", c.MemoryMB),
				fmt.Sprintf("%.1f", c.CPUs),
			}
			if showRuntime {
				runtime := "—"
				if c.RuntimeImage != nil && *c.RuntimeImage != "" {
					runtime = truncateImageRef(*c.RuntimeImage)
				}
				cached := "—"
				provisioned := "no"
				if c.CachedImage != nil && *c.CachedImage != "" {
					cached = truncateImageRef(*c.CachedImage)
					provisioned = "yes"
				}
				row = append(row, runtime, cached, provisioned)
			}
			rows = append(rows, row)
		}
		defer printListFooter(f, readListMeta(resp), len(crews))
		return f.Auto(crews, headers, rows)
	},
}

// networkModeDisplay renders a crew's egress policy for a terminal, marking it
// when the server reports that its container provider does not apply it
// (#1648). The bare configured value used to be the only thing printed, which
// is how `crewship crew get` came to agree with the dashboard and the crews
// row about a fence none of them was checking.
//
// enforced == nil means the server did not report it (older daemon) — the
// value prints unadorned rather than being guessed at in either direction.
func networkModeDisplay(mode string, enforced *bool) string {
	if mode == "" {
		mode = "free"
	}
	if enforced != nil && !*enforced {
		return mode + " (NOT ENFORCED)"
	}
	return mode
}

// truncateImageRef shortens a container image reference for display by stripping
// the registry/path prefix and, for cache images, truncating the long hash tag.
// Examples:
//
//	mcr.microsoft.com/devcontainers/javascript-node:22-bookworm -> javascript-node:22-bookworm
//	crewship-cache:02be226ac713abcd -> cache:02be226a

func truncateImageRef(ref string) string {
	// Strip registry/path prefix — keep only the last path segment.
	name := ref
	if idx := strings.LastIndex(ref, "/"); idx >= 0 {
		name = ref[idx+1:]
	}
	// For crewship-cache images, shorten long hash tags to 8 chars.
	if strings.HasPrefix(name, "crewship-cache:") {
		tag := strings.TrimPrefix(name, "crewship-cache:")
		// An installation-owned tag is <namespace>-<hash>; the namespace is
		// the same for every image here, the hash is what tells them apart.
		if i := strings.LastIndexByte(tag, '-'); i >= 0 {
			tag = tag[i+1:]
		}
		if len(tag) > 8 {
			tag = tag[:8]
		}
		return "cache:" + tag
	}
	return name
}

var crewGetCmd = &cobra.Command{
	Use:   "get <slug-or-id>",
	Short: "Show crew details",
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
		resp, _, err := getByRef(client, "/api/v1/crews/", args[0], resolveCrewID)
		if err != nil {
			return err
		}

		if resp.Header.Get("X-Crew-Access-Mode") == "restricted" {
			return printSharedCrewDetail(resp)
		}

		var crew struct {
			ID                     string  `json:"id" yaml:"id"`
			Name                   string  `json:"name" yaml:"name"`
			Slug                   string  `json:"slug" yaml:"slug"`
			Description            *string `json:"description" yaml:"description"`
			Color                  *string `json:"color" yaml:"color"`
			Icon                   *string `json:"icon" yaml:"icon"`
			MemoryMB               int     `json:"container_memory_mb" yaml:"container_memory_mb"`
			CPUs                   float64 `json:"container_cpus" yaml:"container_cpus"`
			TTLHours               *int    `json:"container_ttl_hours" yaml:"container_ttl_hours"`
			NetworkMode            string  `json:"network_mode" yaml:"network_mode"`
			AllowCodexOuterSandbox bool    `json:"allow_codex_outer_sandbox" yaml:"allow_codex_outer_sandbox"`
			// #1648: configured vs effective. See networkModeDisplay.
			NetworkModeEnforced         *bool    `json:"network_mode_enforced" yaml:"network_mode_enforced"`
			NetworkModeUnenforcedReason string   `json:"network_mode_unenforced_reason" yaml:"network_mode_unenforced_reason"`
			NetworkApplyState           string   `json:"network_apply_state,omitempty" yaml:"network_apply_state,omitempty"`
			NetworkApplyError           string   `json:"network_apply_error,omitempty" yaml:"network_apply_error,omitempty"`
			AllowedDomains              []string `json:"allowed_domains" yaml:"allowed_domains"`
			// #1377: the API has always returned this; the CLI projection
			// dropped it, so `crew get` couldn't answer "is private egress on?"
			// — the one question the flag exists to answer.
			AllowPrivateEndpoints bool   `json:"allow_private_endpoints" yaml:"allow_private_endpoints"`
			CreatedAt             string `json:"created_at" yaml:"created_at"`
		}
		if err := cli.ReadJSON(resp, &crew); err != nil {
			return err
		}

		f := newFormatter()
		desc := "-"
		if crew.Description != nil {
			desc = *crew.Description
		}
		domainsStr := "-"
		if len(crew.AllowedDomains) > 0 {
			domainsStr = strings.Join(crew.AllowedDomains, ", ")
		}
		// #1648 owns the mode string (configured vs effective); the empty-mode
		// "free" fallback moved into networkModeDisplay.
		networkMode := networkModeDisplay(crew.NetworkMode, crew.NetworkModeEnforced)
		// #1662: a null column and an explicit 0 both rendered "Never stop",
		// and for a null column that is now false — the server applies its
		// own default. Reporting "Never stop" four hours before the reaper
		// stops the container is exactly how the missing default was found.
		//
		// The number is deliberately not printed for the null case: it lives
		// on the server, the CLI can be a different version, and a guessed
		// figure would be worse than no figure.
		ttlStr := "Server default"
		switch {
		case crew.TTLHours == nil:
		case *crew.TTLHours <= 0:
			ttlStr = "Never stop"
		default:
			ttlStr = fmt.Sprintf("%d hours", *crew.TTLHours)
		}
		// Name the instance ceiling on the "on" line: the crew flag alone does
		// nothing without CREWSHIP_ALLOW_PRIVATE_ENDPOINTS, and that AND is the
		// most common "I enabled it and it's still blocked" surprise.
		privateEndpointsStr := "blocked (RFC1918 / loopback / link-local)"
		if crew.AllowPrivateEndpoints {
			privateEndpointsStr = "allowed (also needs CREWSHIP_ALLOW_PRIVATE_ENDPOINTS on the server)"
		}
		pairs := [][]string{
			{"Name", crew.Name},
			{"Slug", crew.Slug},
			{"ID", crew.ID},
			{"Description", desc},
			{"Memory", fmt.Sprintf("%dMB", crew.MemoryMB)},
			{"CPUs", fmt.Sprintf("%.1f", crew.CPUs)},
			{"TTL", ttlStr},
			{"Network Mode", networkMode},
		}
		if crew.NetworkApplyState != "" {
			pairs = append(pairs, []string{"Network policy", crew.NetworkApplyState})
		}
		if crew.NetworkApplyError != "" {
			pairs = append(pairs, []string{"Network policy error", crew.NetworkApplyError})
		}
		// The reason goes on its own line rather than into the mode string:
		// it is a sentence, and an operator who sees NOT ENFORCED needs to
		// know what is missing before they can decide whether to move the
		// crew or accept it.
		if crew.NetworkModeEnforced != nil && !*crew.NetworkModeEnforced && crew.NetworkModeUnenforcedReason != "" {
			pairs = append(pairs, []string{"Why Not Enforced", crew.NetworkModeUnenforcedReason})
		}
		pairs = append(pairs,
			[]string{"Allowed Domains", domainsStr},
			[]string{"Private Endpoints", privateEndpointsStr},
			[]string{"Created", crew.CreatedAt},
		)
		return f.AutoDetail(crew, pairs)
	},
}

var crewStatusCmd = &cobra.Command{
	Use:   "status <slug-or-id>",
	Short: "Show live crew status (agents, assignments, escalations)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()

		// #1177: fetch crew detail in ONE request on the CUID fast path
		// (verify == fetch); getByRef also returns the resolved id, which
		// drives the follow-up fetches below (reliable for both CUID and slug
		// refs, independent of whether the detail body echoes an "id").
		crewResp, crewID, err := getByRef(client, "/api/v1/crews/", args[0], resolveCrewID)
		if err != nil {
			return err
		}
		var crew struct {
			Name string `json:"name" yaml:"name"`
			Slug string `json:"slug" yaml:"slug"`
		}
		if err := cli.ReadJSON(crewResp, &crew); err != nil {
			return err
		}

		// Fetch agents in crew
		agentsResp, err := client.Get("/api/v1/agents?crew_id=" + crewID)
		if err != nil {
			return err
		}
		var agentsList []crewStatusAgent
		if err := cli.CheckError(agentsResp); err != nil {
			return fmt.Errorf("fetch agents: %w", err)
		}
		if err := cli.ReadJSON(agentsResp, &agentsList); err != nil {
			return fmt.Errorf("parse agents: %w", err)
		}

		// Fetch assignments. --assigned-to and --status go to the server,
		// which filters before it cuts the page (#5603): filtering the rows
		// that came back would miss an older match behind 50 newer ones.
		assignQuery := url.Values{}
		var assignFilter []string
		if ref, _ := cmd.Flags().GetString("assigned-to"); strings.TrimSpace(ref) != "" {
			assignQuery.Set("assigned_to", strings.TrimSpace(ref))
			assignFilter = append(assignFilter, "assigned to "+strings.TrimSpace(ref))
		}
		if statuses, _ := cmd.Flags().GetString("status"); strings.TrimSpace(statuses) != "" {
			assignQuery.Set("status", strings.TrimSpace(statuses))
			assignFilter = append(assignFilter, "status "+strings.TrimSpace(statuses))
		}
		assignPath := "/api/v1/crews/" + crewID + "/assignments"
		if len(assignQuery) > 0 {
			assignPath += "?" + assignQuery.Encode()
		}
		assignResp, err := client.Get(assignPath)
		if err != nil {
			return err
		}
		var assignmentsList []crewStatusAssignment
		if err := cli.CheckError(assignResp); err != nil {
			return fmt.Errorf("fetch assignments: %w", err)
		}
		if err := cli.ReadJSON(assignResp, &assignmentsList); err != nil {
			return fmt.Errorf("parse assignments: %w", err)
		}

		// Fetch escalations
		escResp, err := client.Get("/api/v1/crews/" + crewID + "/escalations")
		if err != nil {
			return err
		}
		var escalationsList []crewStatusEscalation
		if err := cli.CheckError(escResp); err != nil {
			return fmt.Errorf("fetch escalations: %w", err)
		}
		if err := cli.ReadJSON(escResp, &escalationsList); err != nil {
			return fmt.Errorf("parse escalations: %w", err)
		}

		// The three lists are always slices, never nil: a crew with no agents
		// is a real state (freshly created) and `.agents | length` must
		// answer 0 rather than fail.
		if agentsList == nil {
			agentsList = []crewStatusAgent{}
		}
		if assignmentsList == nil {
			assignmentsList = []crewStatusAssignment{}
		}
		openEscalations := []crewStatusEscalation{}
		for _, e := range escalationsList {
			if e.Status == "PENDING" || e.Status == "OPEN" {
				openEscalations = append(openEscalations, e)
			}
		}

		// The machine view carries ALL assignments and the untruncated task
		// text. The human view shows the last five with the task cut at 60
		// runes, which is a screen-space decision — a caller asking for JSON
		// is not looking at a screen.
		result := crewStatusResult{
			Slug:             crew.Slug,
			Name:             crew.Name,
			Agents:           agentsList,
			Assignments:      assignmentsList,
			OpenEscalations:  openEscalations,
			AgentCount:       len(agentsList),
			AssignmentCount:  len(assignmentsList),
			OpenEscalationsN: len(openEscalations),
		}

		return resolvedFormatter(cmd).AutoHuman(result, func() {
			fmt.Printf("%sCrew: %s%s (%s)\n\n", cli.Bold, crew.Name, cli.Reset, crew.Slug)

			fmt.Printf("%sAGENTS (%d):%s\n", cli.Bold, len(agentsList), cli.Reset)
			if len(agentsList) > 0 {
				// Pinned to "table" on purpose: this is a sub-section of a
				// compound human view, reached only from the human branch.
				w := cli.NewFormatter("table")
				headers := []string{"SLUG", "ROLE", "STATUS"}
				var rows [][]string
				for _, a := range agentsList {
					rows = append(rows, []string{a.Slug, a.AgentRole, a.Status})
				}
				w.Table(headers, rows)
			} else {
				fmt.Println("  No agents")
			}

			assignHeading := "last 5"
			if len(assignFilter) > 0 {
				assignHeading += ", " + strings.Join(assignFilter, ", ")
			}
			fmt.Printf("\n%sASSIGNMENTS (%s):%s\n", cli.Bold, assignHeading, cli.Reset)
			if len(assignmentsList) > 0 {
				limit := 5
				if len(assignmentsList) < limit {
					limit = len(assignmentsList)
				}
				for _, a := range assignmentsList[:limit] {
					to := "-"
					if a.AssignedToSlug != nil {
						to = *a.AssignedToSlug
					}
					task := a.Task
					if utf8.RuneCountInString(task) > 60 {
						task = string([]rune(task)[:57]) + "..."
					}
					status := a.Status
					if a.Status == "QUEUED" && a.QueuedReason != nil {
						status += " (" + *a.QueuedReason + ")"
					}
					fmt.Printf("  %s%-24s%s %s -> %s: %q\n", statusColor(a.Status), status, cli.Reset, a.AssignedBySlug, to, task)
				}
			} else {
				fmt.Println("  No assignments")
			}

			fmt.Printf("\n%sESCALATIONS (open):%s\n", cli.Bold, cli.Reset)
			for _, e := range openEscalations {
				fmt.Printf("  %s%s%s\n", cli.Yellow, e.Reason, cli.Reset)
			}
			if len(openEscalations) == 0 {
				fmt.Println("  None")
			}
		})
	},
}

// crewStatusAgent is one agent row in `crew status`.
type crewStatusAgent struct {
	Slug      string `json:"slug" yaml:"slug"`
	AgentRole string `json:"agent_role" yaml:"agent_role"`
	Status    string `json:"status" yaml:"status"`
}

// crewStatusAssignment is one assignment row in `crew status`.
type crewStatusAssignment struct {
	Task           string  `json:"task" yaml:"task"`
	Status         string  `json:"status" yaml:"status"`
	AssignedBySlug string  `json:"assigned_by_slug" yaml:"assigned_by_slug"`
	AssignedToSlug *string `json:"assigned_to_slug" yaml:"assigned_to_slug"`
	// QueuedReason is set only while Status is QUEUED: crew_budget or
	// agent_busy (#2269).
	QueuedReason *string `json:"queued_reason,omitempty" yaml:"queued_reason,omitempty"`
}

// crewStatusEscalation is one escalation row in `crew status`.
type crewStatusEscalation struct {
	Reason string `json:"reason" yaml:"reason"`
	Status string `json:"status" yaml:"status"`
}

// crewStatusResult is the machine-readable form of `crew status`.
//
// The counts are redundant with the arrays and present anyway: a health check
// wants `.open_escalations_count > 0` without pulling the whole payload
// through jq, and it costs three integers.
type crewStatusResult struct {
	Slug             string                 `json:"slug" yaml:"slug"`
	Name             string                 `json:"name" yaml:"name"`
	Agents           []crewStatusAgent      `json:"agents" yaml:"agents"`
	Assignments      []crewStatusAssignment `json:"assignments" yaml:"assignments"`
	OpenEscalations  []crewStatusEscalation `json:"open_escalations" yaml:"open_escalations"`
	AgentCount       int                    `json:"agent_count" yaml:"agent_count"`
	AssignmentCount  int                    `json:"assignment_count" yaml:"assignment_count"`
	OpenEscalationsN int                    `json:"open_escalations_count" yaml:"open_escalations_count"`
}

func statusColor(status string) string {
	switch strings.ToUpper(status) {
	case "COMPLETED":
		return cli.Green
	case "RUNNING", "IN_PROGRESS":
		return cli.Blue
	case "PENDING":
		return cli.Yellow
	case "FAILED", "ERROR":
		return cli.Red
	default:
		return ""
	}
}

func init() {
	crewListCmd.Flags().Bool("runtime", false, "Include runtime image, cached image, and provisioning status columns")
	addListPagingFlags(crewListCmd.Flags(), 0)
	crewListCmd.Flags().String("q", "", "Server-side search on name and slug (case-insensitive substring)")

	crewConnectCmd.Flags().String("direction", "bidirectional", "Connection direction: bidirectional or unidirectional")
	crewConnectCmd.Flags().String("file-access", "none", "Shared-file access in each direction the link allows: none (Work only), read (View files) or read_write (Deliver files)")

	crewStatusCmd.Flags().String("assigned-to", "", "Only assignments to this agent (slug or id, in this workspace)")
	crewStatusCmd.Flags().String("status", "", "Only assignments in these statuses, comma-separated (PENDING, QUEUED, RUNNING, COMPLETED, FAILED, CANCELLED)")

	crewStandupCmd.Flags().String("since", "", "Show activity since (RFC3339, default: 24h ago)")

	crewPeerConvsCmd.Flags().Int("limit", 50, "Number of conversations to show")
	crewPeerConvsCmd.Flags().Int("offset", 0, "Skip this many conversations (next page: --offset <limit>)")
	crewPeerConvsCmd.Flags().String("agent", "", "Only conversations this agent (slug or id) asked or answered")

	crewMemberCmd.AddCommand(crewMemberListCmd)
	crewMemberCmd.AddCommand(crewMemberAddCmd)
	crewMemberCmd.AddCommand(crewMemberRemoveCmd)

	crewCmd.AddCommand(crewListCmd)
	crewCmd.AddCommand(crewGetCmd, crewAccessCmd)
	crewCmd.AddCommand(crewCreateCmd)
	crewCmd.AddCommand(crewUpdateCmd)
	crewCmd.AddCommand(crewDeleteCmd)
	crewCmd.AddCommand(crewStatusCmd)
	crewCmd.AddCommand(crewContainerStatusCmd)
	crewCmd.AddCommand(crewContainersCmd)
	crewCmd.AddCommand(crewServicesCmd)
	crewCmd.AddCommand(crewServiceStatesCmd, crewServiceStateCmd)
	crewCmd.AddCommand(crewCredentialReadinessCmd)
	crewCmd.AddCommand(crewMemberCmd)
	crewCmd.AddCommand(crewConnectCmd)
	crewCmd.AddCommand(crewDisconnectCmd)
	crewCmd.AddCommand(crewConnectionsCmd)
	crewCmd.AddCommand(crewFileAccessCmd)
	crewCmd.AddCommand(crewStandupCmd)
	crewCmd.AddCommand(crewPeerConvsCmd)
	crewCmd.AddCommand(crewSuggestCmd)
}
