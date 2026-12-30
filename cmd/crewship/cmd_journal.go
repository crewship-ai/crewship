package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// journalCmd is the CLI surface over the Crew Journal read API. The
// list view is the top-level command; subcommands cover single-entry
// fetch (`get`), priority annotation (`priority`), and result counts
// (`count`). The live tail flag (`--follow`) shares the polling loop
// with the SSE endpoint so a remote reader keeps pace with new entries
// without the client having to retry timestamps.
var journalCmd = &cobra.Command{
	Use:   "journal",
	Short: "View the Crew Journal event stream",
	Long: `Read the Crew Journal — the canonical append-only event stream for every
observable action in the platform. Filter by crew, agent, mission, entry
type, severity, actor, priority, trace, or time window.

Examples:
  crewship journal
  crewship journal --crew backend-team --since 24h
  crewship journal --severity warn,error
  crewship journal --type peer.escalation,keeper.decision --lines 100
  crewship journal --follow                  # live tail via SSE
  crewship journal --mission MIS-42 --format json
  crewship journal --query "OOMKilled" --since 24h
  crewship journal --priority permanent,high
  crewship journal --trace-id <run-id>       # one AGENT run's spans
  crewship journal --run-id <run-id>        # one run, agent or routine
  crewship journal get j_abc                  # single entry
  crewship journal count --severity error    # total matching count`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()

		lines, _ := cmd.Flags().GetInt("lines")
		crewFlag, _ := cmd.Flags().GetString("crew")
		agentID, _ := cmd.Flags().GetString("agent")
		missionID, _ := cmd.Flags().GetString("mission")
		traceID, _ := cmd.Flags().GetString("trace-id")
		runID, _ := cmd.Flags().GetString("run-id")
		typeFilter, _ := cmd.Flags().GetString("type")
		excludeType, _ := cmd.Flags().GetString("exclude-type")
		severityFilter, _ := cmd.Flags().GetString("severity")
		actorFilter, _ := cmd.Flags().GetString("actor-type")
		priorityFilter, _ := cmd.Flags().GetString("priority")
		queryStr, _ := cmd.Flags().GetString("query")
		since, _ := cmd.Flags().GetString("since")
		follow, _ := cmd.Flags().GetBool("follow")

		// Client-side validation for the small enum sets. The server
		// will also reject these but the local message is more useful
		// than "400 invalid parameter".
		if err := validateCSV("severity", severityFilter, validSeverities); err != nil {
			return err
		}
		if err := validateCSV("actor-type", actorFilter, validActorTypes); err != nil {
			return err
		}
		if err := validateCSV("priority", priorityFilter, validPriorities); err != nil {
			return err
		}
		// --type / --exclude-type are deliberately NOT validated against an
		// allowlist: there are 116 entry types and new ones ship with the
		// features that emit them, so an allowlist here would reject a valid
		// filter every time the server got ahead of the CLI.
		//
		// A wildcard is the one thing worth refusing. entry_type compiles to
		// `entry_type IN (...)` (internal/journal/queries.go) — there is no
		// LIKE, prefix or glob path — so `--type approval.*` matches nothing
		// and exits 0. The operator asking "who disarmed this gate" then reads
		// an empty page as "nobody ever did", which is the worst possible
		// wrong answer from an audit surface. `-q` is no escape either: the
		// FTS5 index covers summary + payload, never entry_type, so no
		// amount of prefix matching there reaches this filter.
		if err := rejectTypeWildcard("type", typeFilter); err != nil {
			return err
		}
		if err := rejectTypeWildcard("exclude-type", excludeType); err != nil {
			return err
		}
		if lines < 1 || lines > 500 {
			return fmt.Errorf("--lines must be between 1 and 500 (got %d)", lines)
		}

		q := url.Values{}
		q.Set("limit", fmt.Sprintf("%d", lines))
		// Both references go to the server as typed. Since #2206 the
		// journal handler resolves an id, a slug or a display name itself
		// (resolveJournalRefs), which is the contract the help text
		// promises. --crew used to be resolved here first, by slug only,
		// so `--crew Backend` answered "crew not found" for a name the
		// server would have matched.
		if crewFlag != "" {
			q.Set("crew_id", crewFlag)
		}
		if agentID != "" {
			q.Set("agent_id", agentID)
		}
		if missionID != "" {
			q.Set("mission_id", missionID)
		}
		if traceID != "" {
			q.Set("trace_id", traceID)
		}
		if runID != "" {
			q.Set("run_id", runID)
		}
		if typeFilter != "" {
			q.Set("entry_type", typeFilter)
		}
		if excludeType != "" {
			q.Set("exclude_entry_type", excludeType)
		}
		if severityFilter != "" {
			q.Set("severity", severityFilter)
		}
		if actorFilter != "" {
			q.Set("actor_type", actorFilter)
		}
		if priorityFilter != "" {
			q.Set("priority", priorityFilter)
		}
		if queryStr != "" {
			q.Set("q", queryStr)
		}
		if since != "" {
			sinceTime, err := parseSince(since)
			if err != nil {
				return fmt.Errorf("bad --since: %w", err)
			}
			q.Set("since", sinceTime.Format(time.RFC3339))
		}

		if follow {
			return followJournal(client, q)
		}

		path := "/api/v1/journal?" + q.Encode()
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var body struct {
			Entries []map[string]any `json:"entries" yaml:"entries"`
			Count   int              `json:"count" yaml:"count"`
		}
		if err := cli.ReadJSON(resp, &body); err != nil {
			return err
		}

		f := newFormatter()
		return f.AutoHuman(body.Entries, func() {
			// Text formatter: ts | severity-chip | scope | summary
			for _, e := range body.Entries {
				printJournalEntry(e)
			}
		})
	},
}

// parseSince accepts a duration suffix (1h, 24h, 7d) or an RFC3339
// timestamp. Returns the absolute timestamp the API expects.
func parseSince(s string) (time.Time, error) {
	now := time.Now().UTC()
	// Try duration first.
	if strings.HasSuffix(s, "d") {
		days, err := time.ParseDuration(strings.TrimSuffix(s, "d") + "h")
		if err == nil {
			return now.Add(-days * 24), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil {
		return now.Add(-d), nil
	}
	// Fall through to RFC3339.
	return time.Parse(time.RFC3339, s)
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

// journalPriorityCmd marks a journal entry with one of the four
// priority values (permanent / high / pin / normal) — operators
// annotate entries they want surfaced prominently in recall or
// never compacted. Requires OWNER or ADMIN on the caller's
// workspace.
var journalPriorityCmd = &cobra.Command{
	Use:   "priority <entry-id>",
	Short: "Mark a journal entry with a priority (permanent/high/pin/normal)",
	Long: `Annotate a journal entry with an importance marker.

  permanent — never compacted, extracted to learned rules immediately,
              recall importance floored at 0.95. Use sparingly.
  high      — recall importance boosted to 0.85, normal compaction.
  pin       — snapshot to /crew/shared/.memory/pins.md at next
              consolidate run, recall importance 0.80+.
  normal    — clear any existing marker back to default.

Examples:
  crewship journal priority j_abc --mark permanent --reason "FX compliance rule"
  crewship journal priority j_abc --mark pin --reason "team playbook entry"
  crewship journal priority j_abc --mark normal
  crewship journal priority j_abc --mark high --format json   # {"id","priority","previous"}`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		mark, _ := cmd.Flags().GetString("mark")
		reason, _ := cmd.Flags().GetString("reason")
		if mark == "" {
			return fmt.Errorf("--mark is required")
		}
		if _, ok := validPriorities[mark]; !ok {
			return fmt.Errorf("invalid --mark %q (allowed: normal|high|pin|permanent)", mark)
		}

		client := newAPIClient()
		path := fmt.Sprintf("/api/v1/journal/%s/priority", url.PathEscape(args[0]))
		resp, err := client.Post(path, map[string]string{
			"priority": mark,
			"reason":   reason,
		})
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var out struct {
			ID       string `json:"id" yaml:"id"`
			Priority string `json:"priority" yaml:"priority"`
			Previous string `json:"previous" yaml:"previous"`
			Notice   string `json:"notice,omitempty" yaml:"notice,omitempty"`
		}
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		// --format json/yaml/ndjson get the server's answer; the prose
		// line is for a person at a terminal.
		return newFormatter().AutoHuman(out, func() {
			fmt.Printf("Entry %s: priority %s → %s\n", out.ID, out.Previous, out.Priority)
			if out.Notice != "" {
				fmt.Println("Note: " + out.Notice)
			}
		})
	},
}

func init() {
	journalCmd.Flags().Int("lines", 50, "Max entries to fetch (1-500)")
	journalCmd.Flags().String("crew", "", "Filter by crew name, slug or ID")
	journalCmd.Flags().String("agent", "", "Filter by agent name, slug or ID")
	journalCmd.Flags().String("mission", "", "Only entries of one issue (identifier such as ENG-4, or mission ID)")
	journalCmd.Flags().String("trace-id", "", "Filter by run/trace ID — narrows to one run's spans")
	// --trace-id only reaches ad-hoc AGENT runs: routine runs never set
	// trace_id, they stamp actor_id and payload.run_id instead. --run-id
	// matches all three, so it is the flag that works whichever engine ran
	// the work. See journal.Query.RunID.
	journalCmd.Flags().String("run-id", "", "Filter to one run, whichever engine ran it (agent or routine)")
	journalCmd.Flags().String("type", "", "Comma-separated entry types (peer.conversation,keeper.decision,...)")
	journalCmd.Flags().String("exclude-type", "", "Comma-separated entry types to exclude (NOT IN); useful for hiding container.metrics noise")
	journalCmd.Flags().String("severity", "", "Comma-separated severities (info,notice,warn,error)")
	journalCmd.Flags().String("actor-type", "", "Comma-separated actors (agent,user,system,keeper,sidecar,orchestrator)")
	journalCmd.Flags().String("priority", "", "Comma-separated priorities (normal,high,pin,permanent)")
	journalCmd.Flags().StringP("query", "q", "", "Free-text search across summary + payload; terms AND, last one prefix-matches")
	journalCmd.Flags().String("since", "", "Time window (1h, 24h, 7d, or RFC3339)")
	journalCmd.Flags().Bool("follow", false, "Live tail via SSE — Ctrl-C to exit")

	// Count reuses every list filter except --lines/--follow/--cursor.
	// Defining them on the count subcommand directly (rather than
	// inheriting via PersistentFlags on `journal`) keeps the list
	// view's --lines/--follow from polluting `journal count --help`.
	journalCountCmd.Flags().String("crew", "", "Filter by crew name, slug or ID")
	journalCountCmd.Flags().String("agent", "", "Filter by agent name, slug or ID")
	journalCountCmd.Flags().String("mission", "", "Only entries of one issue (identifier such as ENG-4, or mission ID)")
	journalCountCmd.Flags().String("trace-id", "", "Filter by run/trace ID")
	journalCountCmd.Flags().String("run-id", "", "Filter to one run, whichever engine ran it (agent or routine)")
	journalCountCmd.Flags().String("type", "", "Comma-separated entry types")
	journalCountCmd.Flags().String("exclude-type", "", "Comma-separated entry types to exclude")
	journalCountCmd.Flags().String("severity", "", "Comma-separated severities")
	journalCountCmd.Flags().String("actor-type", "", "Comma-separated actors")
	journalCountCmd.Flags().String("priority", "", "Comma-separated priorities")
	journalCountCmd.Flags().StringP("query", "q", "", "Free-text search across summary + payload; terms AND, last one prefix-matches")
	journalCountCmd.Flags().String("since", "", "Time window (1h, 24h, 7d, or RFC3339)")
	journalCountCmd.Flags().String("until", "", "Upper bound (1h, 24h, 7d, or RFC3339)")

	journalPriorityCmd.Flags().String("mark", "", "Priority marker: permanent | high | pin | normal (required)")
	journalPriorityCmd.Flags().String("reason", "", "Short reason recorded alongside the change (shows up in logs)")

	journalCmd.AddCommand(journalGetCmd)
	journalCmd.AddCommand(journalCountCmd)
	journalCmd.AddCommand(journalPriorityCmd)
	journalCmd.AddCommand(journalLookupCmd)
}

// journalLookupCmd hits GET /api/v1/journal/lookup — the lightweight
// reference table the frontend uses to enrich journal entry cards
// (crew chips, agent chips, mission breadcrumbs) without round-tripping
// the join on every list/stream query.
//
// On the CLI, lookup serves two scripting needs:
//
//  1. Resolving cryptic IDs in piped journal output (e.g.
//     `crewship journal --format json | jq '.crew_id'` returns a CUID;
//     join against `crewship journal lookup --format json` to surface
//     the slug + name).
//  2. Deep-link debugging: paste an entry ID from another tool and
//     resolve the surrounding crew/agent/mission context without
//     scrolling the timeline.
//
// The endpoint returns workspace-scoped crews/agents/missions/people; it does
// NOT take a --trace filter (the trace-id filter lives on
// `crewship journal --trace-id <id>` which narrows the entry list).
var journalLookupCmd = &cobra.Command{
	Use:   "lookup",
	Short: "Fetch the workspace crew/agent/mission/people lookup table",
	Long: `Return the same reference table the web timeline uses to render journal
cards with human-readable crew/agent/mission names. Useful for joining
journal output against names in shell pipelines.

Examples:
  crewship journal lookup --format json
  crewship journal lookup --format json | jq '.crews[] | {id, slug, name}'

Tip: to narrow journal entries to a specific run/trace, use
'crewship journal --trace-id <run-id>' (the list endpoint), not lookup.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get("/api/v1/journal/lookup")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var body struct {
			Crews []struct {
				ID    string  `json:"id" yaml:"id"`
				Name  string  `json:"name" yaml:"name"`
				Slug  string  `json:"slug" yaml:"slug"`
				Icon  *string `json:"icon" yaml:"icon"`
				Color *string `json:"color" yaml:"color"`
			} `json:"crews" yaml:"crews"`
			Agents []struct {
				ID     string  `json:"id" yaml:"id"`
				Name   string  `json:"name" yaml:"name"`
				Slug   string  `json:"slug" yaml:"slug"`
				CrewID *string `json:"crew_id" yaml:"crew_id"`
			} `json:"agents" yaml:"agents"`
			Missions []struct {
				ID     string `json:"id" yaml:"id"`
				Title  string `json:"title" yaml:"title"`
				Status string `json:"status" yaml:"status"`
			} `json:"missions" yaml:"missions"`
			// People names who made a change (actor_id on user entries).
			People []struct {
				ID   string `json:"id" yaml:"id"`
				Name string `json:"name" yaml:"name"`
			} `json:"people" yaml:"people"`
		}
		if err := cli.ReadJSON(resp, &body); err != nil {
			return err
		}

		f := newFormatter()
		return f.AutoHuman(body, func() {
			// Text mode renders three short tables. Caps the rendered rows
			// at 50 per section so the output stays scannable; the JSON
			// path returns the full snapshot.
			fmt.Printf("%sCrews (%d)%s\n", cli.Bold, len(body.Crews), cli.Reset)
			for i, c := range body.Crews {
				if i >= 50 {
					fmt.Printf("  %s… +%d more (use --format json for full list)%s\n", cli.Dim, len(body.Crews)-i, cli.Reset)
					break
				}
				fmt.Printf("  %-24s  %-24s  %s\n", truncateString(c.ID, 24), truncateString(c.Slug, 24), c.Name)
			}
			fmt.Printf("\n%sAgents (%d)%s\n", cli.Bold, len(body.Agents), cli.Reset)
			for i, a := range body.Agents {
				if i >= 50 {
					fmt.Printf("  %s… +%d more%s\n", cli.Dim, len(body.Agents)-i, cli.Reset)
					break
				}
				crew := "-"
				if a.CrewID != nil {
					crew = truncateString(*a.CrewID, 16)
				}
				fmt.Printf("  %-24s  %-24s  %-16s  %s\n", truncateString(a.ID, 24), truncateString(a.Slug, 24), crew, a.Name)
			}
			fmt.Printf("\n%sMissions (%d)%s\n", cli.Bold, len(body.Missions), cli.Reset)
			for i, m := range body.Missions {
				if i >= 50 {
					fmt.Printf("  %s… +%d more%s\n", cli.Dim, len(body.Missions)-i, cli.Reset)
					break
				}
				fmt.Printf("  %-24s  %-10s  %s\n", truncateString(m.ID, 24), truncateString(m.Status, 10), m.Title)
			}
			fmt.Printf("\n%sPeople (%d)%s\n", cli.Bold, len(body.People), cli.Reset)
			for i, p := range body.People {
				if i >= 50 {
					fmt.Printf("  %s… +%d more%s\n", cli.Dim, len(body.People)-i, cli.Reset)
					break
				}
				fmt.Printf("  %-24s  %s\n", truncateString(p.ID, 24), p.Name)
			}
		})
	},
}

// followJournal opens the SSE stream and prints entries as they arrive,
// reconnecting on transient failure with bounded backoff. Returns when the
// user hits Ctrl-C.
//
// Last-Event-ID is threaded across reconnects so a brief disconnect resumes
// without dropping or duplicating entries — the server replays from the
// last seen ID. Backoff caps at 30 s; permanent errors (auth, 4xx) bail
// out instead of retrying forever.
func followJournal(client *cli.Client, q url.Values) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	path := "/api/v1/journal/stream?" + q.Encode()
	lastID := ""
	backoff := 1 * time.Second
	const maxBackoff = 30 * time.Second

	for {
		err := client.WithContext(ctx).StreamSSE(ctx, path, lastID, func(e cli.SSEEvent) error {
			if e.Comment != "" && e.Data == "" {
				// Heartbeat — ignore.
				return nil
			}
			if e.ID != "" {
				lastID = e.ID
			}
			if e.Data == "" {
				return nil
			}
			var entry map[string]any
			if err := json.Unmarshal([]byte(e.Data), &entry); err != nil {
				return nil // skip malformed
			}
			printJournalEntry(entry)
			return nil
		})

		if ctx.Err() != nil {
			return nil // user-initiated exit
		}
		if err == nil {
			// Server closed cleanly — try to resume.
			err = fmt.Errorf("stream closed")
		}
		if isPermanentSSEError(err) {
			return err
		}

		fmt.Fprintf(os.Stderr, "%s[reconnecting in %s — %v]%s\n",
			cli.Dim, backoff, err, cli.Reset)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// isPermanentSSEError returns true for errors that won't be fixed by
// reconnecting (auth failure, 4xx responses, malformed URL) — distinguishing
// these from transient network blips matters because retrying them in a
// hot loop spams the server log with noise.
func isPermanentSSEError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "status 401") ||
		strings.Contains(msg, "status 403") ||
		strings.Contains(msg, "status 404") ||
		strings.Contains(msg, "parse URL")
}

// printJournalEntry renders one journal entry as a single line in the
// same format the list view uses, so a `--follow` stream and a one-shot
// `crewship journal` listing render identically. Severity colour-maps
// to the chip (warn=yellow, error=red, notice=cyan, default=gray).
//
// Shared between the list view, the SSE reader, and the `get`
// subcommand — keeping a single formatter means every UI surface stays
// in sync when the format changes.
func printJournalEntry(e map[string]any) {
	ts, _ := e["ts"].(string)
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		ts = t.Format("2006-01-02 15:04:05")
	}
	entryType, _ := e["entry_type"].(string)
	severity, _ := e["severity"].(string)
	summary, _ := e["summary"].(string)
	actor, _ := e["actor_type"].(string)

	color := severityColor(severity)

	fmt.Printf("%s%s%s  %s[%-8s]%s  %s%-22s%s  %s%-10s%s  %s\n",
		cli.Dim, ts, cli.Reset,
		color, severity, cli.Reset,
		cli.Bold, truncateString(entryType, 22), cli.Reset,
		cli.Dim, truncateString(actor, 10), cli.Reset,
		summary)
}

// severityColor maps a severity string to the cli colour token used by
// printJournalEntry. Extracted so the colour table lives in one place
// — historically two copies drifted apart and the `--follow` view
// rendered "notice" rows in a different colour from the list view.
func severityColor(severity string) string {
	switch severity {
	case "warn":
		return cli.Yellow
	case "error":
		return cli.Red
	case "notice":
		return cli.Cyan
	default:
		return cli.Gray
	}
}

// journalGetCmd fetches a single entry by ID. Useful for deep-link
// debugging — paste the ID surfaced by another tool (Slack, Linear, the
// web UI's anchor link) and dump the full entry without scrolling.
var journalGetCmd = &cobra.Command{
	Use:   "get <entry-id>",
	Short: "Fetch a single journal entry by ID",
	Long: `Fetch one journal entry by its stable ID. Output respects --format
(text|json|yaml). The entry is workspace-scoped — IDs from other
workspaces return 404.

Examples:
  crewship journal get j_a1b2c3d4
  crewship journal get j_a1b2c3d4 --format json | jq .payload`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		path := fmt.Sprintf("/api/v1/journal/%s", url.PathEscape(args[0]))
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var entry map[string]any
		if err := cli.ReadJSON(resp, &entry); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(entry, func() {
			printJournalEntry(entry)
			// Indent additional context (payload + refs) under the line so
			// the per-line summary stays scannable in a terminal. Other
			// formats already include them in the structured output.
			if payload, ok := entry["payload"].(map[string]any); ok && len(payload) > 0 {
				b, _ := json.MarshalIndent(payload, "  ", "  ")
				fmt.Printf("  %spayload%s %s\n", cli.Dim, cli.Reset, string(b))
			}
			if refs, ok := entry["refs"].(map[string]any); ok && len(refs) > 0 {
				b, _ := json.MarshalIndent(refs, "  ", "  ")
				fmt.Printf("  %srefs%s    %s\n", cli.Dim, cli.Reset, string(b))
			}
		})
	},
}

// journalCountCmd prints the total count of entries matching filters.
// Same flag set as the list view (minus --lines / --follow), shared
// query-builder helpers below. Useful for shell scripting where you
// need a number, not a wall of rows.
var journalCountCmd = &cobra.Command{
	Use:   "count",
	Short: "Print the total count of entries matching filters",
	Long: `Return the total number of journal entries that match the same filters
the list view accepts. Cursor and limit are ignored — the count is
always over the full result set.

Examples:
  crewship journal count
  crewship journal count --severity error --since 24h
  crewship journal count --type budget.exceeded`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()

		q, err := buildCountQuery(cmd)
		if err != nil {
			return err
		}
		path := "/api/v1/journal/count"
		if encoded := q.Encode(); encoded != "" {
			path += "?" + encoded
		}
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body struct {
			Total  int64 `json:"total" yaml:"total"`
			Capped bool  `json:"capped" yaml:"capped"`
		}
		if err := cli.ReadJSON(resp, &body); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(body, func() {
			fmt.Println(body.Total)
			if body.Capped {
				// Not on stdout: scripts compare the number.
				fmt.Fprintf(cmd.ErrOrStderr(), "Counting stopped at %d. There are more matching entries.\n", body.Total)
			}
		})
	},
}

// buildCountQuery shares filter parsing between the list view and the
// count subcommand. Mirrors the parseJournalQuery surface on the server,
// kept narrow because the count endpoint has no use for cursor/limit.
func buildCountQuery(cmd *cobra.Command) (url.Values, error) {
	crewFlag, _ := cmd.Flags().GetString("crew")
	agentID, _ := cmd.Flags().GetString("agent")
	missionID, _ := cmd.Flags().GetString("mission")
	traceID, _ := cmd.Flags().GetString("trace-id")
	runID, _ := cmd.Flags().GetString("run-id")
	typeFilter, _ := cmd.Flags().GetString("type")
	excludeType, _ := cmd.Flags().GetString("exclude-type")
	severityFilter, _ := cmd.Flags().GetString("severity")
	actorFilter, _ := cmd.Flags().GetString("actor-type")
	priorityFilter, _ := cmd.Flags().GetString("priority")
	queryStr, _ := cmd.Flags().GetString("query")
	since, _ := cmd.Flags().GetString("since")
	until, _ := cmd.Flags().GetString("until")

	if err := validateCSV("severity", severityFilter, validSeverities); err != nil {
		return nil, err
	}
	if err := validateCSV("actor-type", actorFilter, validActorTypes); err != nil {
		return nil, err
	}
	if err := validateCSV("priority", priorityFilter, validPriorities); err != nil {
		return nil, err
	}
	// The same refusal the list view makes, for the same reason and then some:
	// `journal count` prints a bare number, so an unmatchable filter answers
	// `0` with no empty page to give the reader pause — and a number is what
	// gets quoted into an audit answer. See rejectTypeWildcard.
	if err := rejectTypeWildcard("type", typeFilter); err != nil {
		return nil, err
	}
	if err := rejectTypeWildcard("exclude-type", excludeType); err != nil {
		return nil, err
	}

	q := url.Values{}
	// As typed — the server resolves id, slug or display name (see the
	// list command).
	if crewFlag != "" {
		q.Set("crew_id", crewFlag)
	}
	if agentID != "" {
		q.Set("agent_id", agentID)
	}
	if missionID != "" {
		q.Set("mission_id", missionID)
	}
	if traceID != "" {
		q.Set("trace_id", traceID)
	}
	if runID != "" {
		q.Set("run_id", runID)
	}
	if typeFilter != "" {
		q.Set("entry_type", typeFilter)
	}
	if excludeType != "" {
		q.Set("exclude_entry_type", excludeType)
	}
	if severityFilter != "" {
		q.Set("severity", severityFilter)
	}
	if actorFilter != "" {
		q.Set("actor_type", actorFilter)
	}
	if priorityFilter != "" {
		q.Set("priority", priorityFilter)
	}
	if queryStr != "" {
		q.Set("q", queryStr)
	}
	if since != "" {
		t, err := parseSince(since)
		if err != nil {
			return nil, fmt.Errorf("bad --since: %w", err)
		}
		q.Set("since", t.Format(time.RFC3339))
	}
	if until != "" {
		t, err := parseSince(until)
		if err != nil {
			return nil, fmt.Errorf("bad --until: %w", err)
		}
		q.Set("until", t.Format(time.RFC3339))
	}
	return q, nil
}
