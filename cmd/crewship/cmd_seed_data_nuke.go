package main

// Phase 0: tear down every workspace-scoped row before re-seeding.
// Extracted from cmd_seed_data.go for readability — independent of the
// per-entity seeders.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// nukeDecision is the pure confirmation policy for `seed --nuke`, extracted so
// the branch matrix is unit-testable without a real TTY/stdin. The wipe deletes
// ALL workspace contents, so the gate is strict:
//   - yes=true                  → proceed (CI / scripted resets)
//   - not interactive, no --yes → refuse (never wipe unattended)
//   - interactive               → typed input must equal the workspace slug,
//     and the slug must be known (non-empty)
func nukeDecision(yes, interactive bool, typed, wsSlug string) error {
	if yes {
		return nil
	}
	if !interactive {
		return errors.New("refusing to nuke in a non-interactive session without --yes")
	}
	if wsSlug == "" || strings.TrimSpace(typed) != wsSlug {
		return errors.New("aborted: workspace slug did not match")
	}
	return nil
}

// confirmNuke prints a blast-radius summary (what / where / how much) and gates
// the wipe behind a typed-slug confirmation. --yes bypasses the prompt for CI.
// Counts are best-effort — a failed lookup shows 0 but never weakens the gate.
func confirmNuke(cmd *cobra.Command, client *cli.Client, server string) error {
	yes, _ := cmd.Flags().GetBool("yes")
	wsName, wsSlug := nukeWorkspaceIdentity(client)
	crews := nukeCount(client, "/api/v1/crews")
	agents := nukeCount(client, "/api/v1/agents")

	fmt.Fprintf(os.Stderr, "\n⚠️  NUKE permanently deletes ALL contents of workspace %q (%s)\n", wsName, wsSlug)
	fmt.Fprintf(os.Stderr, "    on %s — %d crew(s), %d agent(s), plus every issue, project,\n", server, crews, agents)
	fmt.Fprintln(os.Stderr, "    label, page, pipeline, schedule, webhook, credential, inbox item,")
	fmt.Fprintln(os.Stderr, "    escalation, and each crew's docker container(s)+volumes (cached")
	fmt.Fprintln(os.Stderr, "    images are kept). This cannot be undone.")

	if yes {
		fmt.Fprintln(os.Stderr, "    --yes set; proceeding without prompt.")
		return nukeDecision(true, false, "", wsSlug)
	}
	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	if !interactive {
		return nukeDecision(false, false, "", wsSlug)
	}
	fmt.Fprintf(os.Stderr, "\nType the workspace slug %q to confirm the wipe: ", wsSlug)
	typed, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return nukeDecision(false, true, typed, wsSlug)
}

// nukeWorkspaceIdentity resolves the active workspace's (name, slug) for the
// confirmation summary. Returns ("the active workspace", "") when it can't be
// determined — nukeDecision then refuses an interactive confirm (empty slug).
//
// Fail-closed by design: we MUST NOT fall back to the first workspace in the
// list. The actual wipe is wsCtx-bound to client.WorkspaceID server-side; if
// we showed the operator a different workspace's slug to type, they'd confirm
// against the wrong identity and still wipe the active one. An empty slug
// forces the user to pass --yes explicitly (CI/scripts), which is the safer
// degradation than a misleading prompt.
func nukeWorkspaceIdentity(client *cli.Client) (name, slug string) {
	resp, err := client.Get("/api/v1/workspaces")
	if err != nil {
		return "the active workspace", ""
	}
	var wss []workspaceSummary
	if err := cli.ReadJSON(resp, &wss); err != nil || len(wss) == 0 {
		return "the active workspace", ""
	}
	n, s := findActiveWorkspace(wss, client.WorkspaceID)
	if s == "" {
		return "the active workspace", ""
	}
	return n, s
}

// workspaceSummary is the subset of the /workspaces list shape that the nuke
// confirmation gate needs. Named so findActiveWorkspace is unit-testable.
type workspaceSummary struct {
	ID   string `json:"id" yaml:"id"`
	Name string `json:"name" yaml:"name"`
	Slug string `json:"slug" yaml:"slug"`
}

// findActiveWorkspace returns the (name, slug) of the workspace whose id matches
// activeID, or ("", "") if no workspace matches. Fail-closed by design: a
// no-match must NOT fall back to wss[0], because the wipe is wsCtx-bound to
// activeID server-side — showing the operator a different workspace's slug to
// type would let them confirm under a false identity and still wipe the active
// one. The empty-slug return forces nukeDecision to refuse unless --yes is set.
//
// Defensive against bad data: an empty activeID never matches anything (the
// wipe context is unknown — never gamble), and rows with empty IDs are skipped
// (a malformed /workspaces row whose id is "" would otherwise false-match an
// empty activeID and reopen the fail-closed path). Both guards are unit-tested
// because this is the single thing between an operator and a workspace wipe.
func findActiveWorkspace(wss []workspaceSummary, activeID string) (name, slug string) {
	if activeID == "" {
		return "", ""
	}
	for _, w := range wss {
		if w.ID == "" {
			continue
		}
		if w.ID == activeID {
			return w.Name, w.Slug
		}
	}
	return "", ""
}

// nukeCount returns len() of a list endpoint, best-effort (0 on any error).
func nukeCount(client *cli.Client, path string) int {
	resp, err := client.Get(path)
	if err != nil {
		return 0
	}
	var items []json.RawMessage
	if err := cli.ReadJSON(resp, &items); err != nil {
		return 0
	}
	return len(items)
}

// nukeData deletes every workspace-scoped DB ENTITY — issues, projects, labels,
// agents, credentials, integrations, pipeline webhooks/schedules/pipelines, and
// crews — via the per-entity DELETE endpoints. It deliberately does NOT touch
// inbox items, escalations, or docker runtimes; those are separate teardown
// pieces the `nuke all` path composes AROUND this one (and, crucially, BEFORE
// it, since deleting crews here would orphan the crew-scoped teardowns).
// Returns the aggregated per-entity failures; a non-nil error is reserved for a
// hard context cancellation, on which the caller should abort entirely.
func nukeData(ctx context.Context, client *cli.Client) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var failures []string

	// Delete issues — paginate through the full result set. A single
	// limit=500 request would leave any issue past the first page behind
	// and block later project/crew deletion.
	const pageLimit = 500
	totalDeleted := 0
	offset := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := client.Get(fmt.Sprintf("/api/v1/issues?limit=%d&offset=%d", pageLimit, offset))
		if err != nil {
			failures = append(failures, fmt.Sprintf("list issues (offset=%d): %v", offset, err))
			break
		}
		if err := cli.CheckError(resp); err != nil {
			failures = append(failures, fmt.Sprintf("list issues (offset=%d): %v", offset, err))
			break
		}
		var issues []issueItem
		if err := cli.ReadJSON(resp, &issues); err != nil {
			failures = append(failures, fmt.Sprintf("decode issues (offset=%d): %v", offset, err))
			break
		}
		if len(issues) == 0 {
			break
		}
		deletedOnPage := 0
		for _, iss := range issues {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if iss.Identifier == nil {
				continue
			}
			// Transition through a valid status path from the issue's CURRENT
			// state to CANCELLED (only BACKLOG/CANCELLED can be deleted).
			// Using StatusPath("CANCELLED") would always start from BACKLOG,
			// which for an issue already in TODO/IN_PROGRESS/DONE would emit
			// a backward transition the server rejects (e.g. IN_PROGRESS→TODO
			// on its way to BACKLOG→CANCELLED), leaving the issue non-deletable.
			if iss.Status != "BACKLOG" && iss.Status != "CANCELLED" {
				path := seeddata.StatusPathFrom(iss.Status, "CANCELLED")
				if path == nil {
					failures = append(failures, fmt.Sprintf("no transition path %s→CANCELLED for %s", iss.Status, *iss.Identifier))
					fmt.Fprintf(os.Stderr, "  ! nuke: no transition path %s→CANCELLED for %s\n", iss.Status, *iss.Identifier)
					continue
				}
				for _, status := range path {
					r, err := client.Patch(fmt.Sprintf("/api/v1/crews/%s/issues/%s", iss.CrewID, *iss.Identifier), map[string]string{"status": status})
					if err != nil {
						failures = append(failures, fmt.Sprintf("transition %s→%s: %v", *iss.Identifier, status, err))
						fmt.Fprintf(os.Stderr, "  ! nuke transition %s→%s: %v\n", *iss.Identifier, status, err)
						break
					}
					if r.StatusCode >= 300 {
						failures = append(failures, fmt.Sprintf("transition %s→%s: HTTP %d", *iss.Identifier, status, r.StatusCode))
						fmt.Fprintf(os.Stderr, "  ! nuke transition %s→%s: HTTP %d\n", *iss.Identifier, status, r.StatusCode)
						r.Body.Close()
						break
					}
					r.Body.Close()
				}
			}
			r, err := client.Delete(fmt.Sprintf("/api/v1/crews/%s/issues/%s", iss.CrewID, *iss.Identifier))
			if err != nil {
				failures = append(failures, fmt.Sprintf("delete issue %s: %v", *iss.Identifier, err))
				fmt.Fprintf(os.Stderr, "  ! delete issue %s: %v\n", *iss.Identifier, err)
				continue
			}
			if r.StatusCode >= 300 {
				failures = append(failures, fmt.Sprintf("delete issue %s: HTTP %d", *iss.Identifier, r.StatusCode))
				fmt.Fprintf(os.Stderr, "  ! delete issue %s: HTTP %d\n", *iss.Identifier, r.StatusCode)
				r.Body.Close()
				continue
			}
			r.Body.Close()
			totalDeleted++
			deletedOnPage++
		}
		// End conditions:
		// - Partial page (fewer than pageLimit rows) → nothing left to scan.
		// - Full page but zero deletions → every row is undeletable; advance
		//   offset past them so we don't re-fetch the same 500 rows forever.
		// - Full page with deletions → the rows we removed shifted the
		//   result set, so the next page starts at the same offset (0).
		if len(issues) < pageLimit {
			break
		}
		if deletedOnPage == 0 {
			fmt.Fprintf(os.Stderr, "  ! nuke: page at offset=%d had no deletable issues, advancing\n", offset)
			offset += pageLimit
		}
	}
	fmt.Fprintf(os.Stderr, "  Deleted %d issues\n", totalDeleted)

	// Delete pages BEFORE anything that owns a panel.
	//
	// page_panels.owner_crew_id is `REFERENCES crews(id) ON DELETE RESTRICT`,
	// so a workspace holding pages cannot have its crews deleted — the crew
	// delete fails and takes the rest of the cleanup's ordering with it. The
	// RESTRICT is deliberate (a page must never lose a panel to a cascade
	// nobody saw), which makes this ordering a consequence of the schema
	// rather than a preference.
	//
	// Pages key by SLUG, like pipelines below.
	if err := nukeListBySlug(ctx, client, "/api/v1/pages", "/api/v1/pages/"); err != nil {
		failures = append(failures, fmt.Sprintf("pages: %v", err))
	}

	// Delete projects
	if err := nukeList(ctx, client, "/api/v1/projects", "/api/v1/projects/"); err != nil {
		failures = append(failures, fmt.Sprintf("projects: %v", err))
	}

	// Delete labels
	if err := nukeList(ctx, client, "/api/v1/labels", "/api/v1/labels/"); err != nil {
		failures = append(failures, fmt.Sprintf("labels: %v", err))
	}

	// Delete agents (this also removes bindings, credential assignments, skill assignments)
	if err := nukeList(ctx, client, "/api/v1/agents", "/api/v1/agents/"); err != nil {
		failures = append(failures, fmt.Sprintf("agents: %v", err))
	}

	// Delete credentials
	if err := nukeList(ctx, client, "/api/v1/credentials", "/api/v1/credentials/"); err != nil {
		failures = append(failures, fmt.Sprintf("credentials: %v", err))
	}

	// Delete integrations
	if err := nukeCrewIntegrations(ctx, client); err != nil {
		failures = append(failures, fmt.Sprintf("integrations: %v", err))
	}

	// Delete routine triggers + routines. Order matters: webhooks and
	// schedules FK back to the pipeline row, so they go first.
	// The routine endpoints are workspace-scoped (no implicit-ws
	// variant), so we compose the URLs from the client's resolved ID.
	ws := client.GetWorkspaceID()
	if ws != "" {
		if err := nukeList(ctx, client,
			"/api/v1/workspaces/"+ws+"/pipeline-webhooks",
			"/api/v1/workspaces/"+ws+"/pipeline-webhooks/",
		); err != nil {
			failures = append(failures, fmt.Sprintf("pipeline-webhooks: %v", err))
		}
		if err := nukeList(ctx, client,
			"/api/v1/workspaces/"+ws+"/pipeline-schedules",
			"/api/v1/workspaces/"+ws+"/pipeline-schedules/",
		); err != nil {
			failures = append(failures, fmt.Sprintf("pipeline-schedules: %v", err))
		}
		// Pipelines key by slug, not ID — use nukeListBySlug.
		if err := nukeListBySlug(ctx, client,
			"/api/v1/workspaces/"+ws+"/pipelines",
			"/api/v1/workspaces/"+ws+"/pipelines/",
		); err != nil {
			failures = append(failures, fmt.Sprintf("pipelines: %v", err))
		}
	}

	// Delete crews
	if err := nukeList(ctx, client, "/api/v1/crews", "/api/v1/crews/"); err != nil {
		failures = append(failures, fmt.Sprintf("crews: %v", err))
	}

	return failures, nil
}

// seedNuke is the full-teardown entry point kept under its historical name so
// `crewship seed --nuke` (cmd_seed.go) and its tests keep working — it delegates
// to nukeAll, the single orchestrator shared with the `crewship nuke all`
// subcommand.
func seedNuke(ctx context.Context, client *cli.Client) error {
	return nukeAll(ctx, client)
}

// nukeAll is the full workspace teardown: DB entities + inbox + escalations +
// crew docker runtimes. Order matters — escalations and runtimes are
// crew-scoped and MUST run while the crews still exist, so they go BEFORE
// nukeData (which deletes the crew rows last). Inbox is independent. Every
// piece feeds one aggregated "workspace cleanup had N failures" error so a
// partial teardown is fully reported rather than failing fast.
func nukeAll(ctx context.Context, client *cli.Client) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Nuking workspace contents...")

	var failures []string

	// Crew docker runtimes FIRST, and nothing else if they fail. The server
	// enumerates the workspace's LIVE crews (deleted_at IS NULL): once the crew
	// rows are deleted below, nothing can find their runtimes again. So an
	// unavailable or partial teardown stops the nuke here, with every crew
	// still in place for a retry, instead of reporting success over orphaned
	// containers. Cached images are preserved (no rebuild forced on reseed).
	if _, err := nukeRuntimes(ctx, client); err != nil {
		return fmt.Errorf("crew runtimes: %w — nothing else was deleted; crews are kept so the nuke can be retried", err)
	}

	// Escalations next — they carry a workspace_id but NO foreign key, so a
	// crew delete never cascades to them; clear them while the crews (needed to
	// enumerate) still exist.
	if err := nukeEscalations(ctx, client, ""); err != nil {
		failures = append(failures, fmt.Sprintf("escalations: %v", err))
	}
	// Inbox is independent of crews (failed-run spam, resolved escalations,
	// messages) — no per-entity delete cascades to it.
	if err := nukeInbox(ctx, client, ""); err != nil {
		failures = append(failures, fmt.Sprintf("inbox: %v", err))
	}

	// Keeper decision history — same ordering constraint as escalations above,
	// and for a sharper reason: keeper_requests has no workspace_id at all, so
	// once the agents are gone nothing can find the rows to delete.
	if err := nukeKeeperRequests(ctx, client); err != nil {
		failures = append(failures, fmt.Sprintf("keeper requests: %v", err))
	}

	// DB entities last — this is the step that deletes the crew rows.
	dataFailures, err := nukeData(ctx, client)
	if err != nil {
		return err // hard context cancellation
	}
	failures = append(failures, dataFailures...)

	if len(failures) > 0 {
		return fmt.Errorf("workspace cleanup had %d failures: %s", len(failures), strings.Join(failures, "; "))
	}

	cli.PrintSuccess("Workspace contents cleaned")
	return nil
}

func nukeList(ctx context.Context, client *cli.Client, listPath, deletePrefix string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resp, err := client.Get(listPath)
	if err != nil {
		return fmt.Errorf("GET %s: %w", listPath, err)
	}
	// Surface a non-2xx (e.g. 403 not-a-member) as a clear HTTP error instead
	// of letting ReadJSON try to decode the error body into []item and report
	// a confusing "cannot unmarshal object into []…".
	if err := cli.CheckError(resp); err != nil {
		return fmt.Errorf("GET %s: %w", listPath, err)
	}
	var items []struct {
		ID string `json:"id" yaml:"id"`
	}
	if err := cli.ReadJSON(resp, &items); err != nil {
		return fmt.Errorf("decode %s: %w", listPath, err)
	}
	var failures []string
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := client.Delete(deletePrefix + item.ID)
		if err != nil {
			failures = append(failures, fmt.Sprintf("DELETE %s%s: %v", deletePrefix, item.ID, err))
			continue
		}
		if r.StatusCode >= 300 {
			failures = append(failures, fmt.Sprintf("DELETE %s%s: HTTP %d", deletePrefix, item.ID, r.StatusCode))
		}
		r.Body.Close()
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d delete failures: %s", len(failures), strings.Join(failures, "; "))
	}
	return nil
}

// nukeListBySlug is nukeList for endpoints that key on slug rather
// than id (pipelines).
func nukeListBySlug(ctx context.Context, client *cli.Client, listPath, deletePrefix string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resp, err := client.Get(listPath)
	if err != nil {
		return fmt.Errorf("GET %s: %w", listPath, err)
	}
	if err := cli.CheckError(resp); err != nil {
		return fmt.Errorf("GET %s: %w", listPath, err)
	}
	var items []struct {
		Slug string `json:"slug" yaml:"slug"`
	}
	if err := cli.ReadJSON(resp, &items); err != nil {
		return fmt.Errorf("decode %s: %w", listPath, err)
	}
	var failures []string
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.Slug == "" {
			// A row with no slug can't be addressed by the slug-based
			// delete path, so it would survive the nuke. Surface it as a
			// failure instead of silently leaving it behind.
			failures = append(failures, fmt.Sprintf("DELETE %s<empty-slug>: row has no slug — remove it manually", deletePrefix))
			continue
		}
		r, err := client.Delete(deletePrefix + item.Slug)
		if err != nil {
			failures = append(failures, fmt.Sprintf("DELETE %s%s: %v", deletePrefix, item.Slug, err))
			continue
		}
		if r.StatusCode >= 300 {
			failures = append(failures, fmt.Sprintf("DELETE %s%s: HTTP %d", deletePrefix, item.Slug, r.StatusCode))
		}
		r.Body.Close()
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d delete failures: %s", len(failures), strings.Join(failures, "; "))
	}
	return nil
}

func nukeCrewIntegrations(ctx context.Context, client *cli.Client) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resp, err := client.Get("/api/v1/integrations/crews")
	if err != nil {
		return fmt.Errorf("GET /api/v1/integrations/crews: %w", err)
	}
	if err := cli.CheckError(resp); err != nil {
		return fmt.Errorf("GET /api/v1/integrations/crews: %w", err)
	}
	var items []struct {
		ID     string `json:"id" yaml:"id"`
		CrewID string `json:"crew_id" yaml:"crew_id"`
	}
	if err := cli.ReadJSON(resp, &items); err != nil {
		return fmt.Errorf("decode integrations: %w", err)
	}
	var failures []string
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := client.Delete(fmt.Sprintf("/api/v1/crews/%s/integrations/%s", item.CrewID, item.ID))
		if err != nil {
			failures = append(failures, fmt.Sprintf("DELETE crew %s integration %s: %v", item.CrewID, item.ID, err))
			continue
		}
		if r.StatusCode >= 300 {
			failures = append(failures, fmt.Sprintf("DELETE crew %s integration %s: HTTP %d", item.CrewID, item.ID, r.StatusCode))
		}
		r.Body.Close()
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d delete failures: %s", len(failures), strings.Join(failures, "; "))
	}
	return nil
}

// nukeInbox hard-deletes inbox items in the workspace via the admin purge
// endpoint. kind == "" clears every item; a non-empty kind
// (waitpoint|escalation|failed_run|message) scopes the wipe. Best-effort within
// the failures[] aggregation: a non-2xx is surfaced but never aborts the rest.
func nukeInbox(ctx context.Context, client *cli.Client, kind string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := "/api/v1/inbox"
	if kind != "" {
		path += "?kind=" + url.QueryEscape(kind)
	}
	r, err := client.Delete(path)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode >= 300 {
		return fmt.Errorf("DELETE %s: HTTP %d", path, r.StatusCode)
	}
	return nil
}

// nukeKeeperRequests clears the keeper decision history and its append-only
// ledger. Like escalations and crew runtimes, it MUST run while the agents still
// exist: keeper_requests has no workspace_id, so the requesting agent is the only
// route from a workspace to its rows — and requesting_agent_id carries no ON
// DELETE CASCADE, so deleting the agents first orphans them instead of removing
// them. 115 rows survived a nuke on dev2 that way, each holding an agent-authored
// intent and the conversation history the judge was shown.
func nukeKeeperRequests(ctx context.Context, client *cli.Client) error {
	_, err := purgeKeeperRequests(ctx, client)
	if errors.Is(err, errKeeperPurgeCountsUnreadable) {
		// The purge succeeded; nuke all reports no counts, so an unreadable
		// body costs it nothing.
		return nil
	}
	return err
}

// errKeeperPurgeCountsUnreadable marks a successful purge whose response did
// not say how many rows went.
var errKeeperPurgeCountsUnreadable = errors.New("keeper requests were purged but the response did not say how many")

// keeperPurgeResult is the DELETE /api/v1/admin/keeper/requests answer.
// Supported is false when the server predates the endpoint (404/405), so the
// explicit `nuke keeper-requests` can say nothing was purged instead of
// claiming success; nuke all keeps tolerating that.
type keeperPurgeResult struct {
	Supported       bool  `json:"-" yaml:"-"`
	DeletedRequests int64 `json:"deleted_requests" yaml:"deleted_requests"`
	DeletedEvents   int64 `json:"deleted_events" yaml:"deleted_events"`
}

func purgeKeeperRequests(ctx context.Context, client *cli.Client) (keeperPurgeResult, error) {
	var res keeperPurgeResult
	if err := ctx.Err(); err != nil {
		return res, err
	}
	const path = "/api/v1/admin/keeper/requests"
	r, err := client.Delete(path)
	if err != nil {
		return res, err
	}
	defer r.Body.Close()
	// A server older than this endpoint answers 404/405. Tolerated the way
	// nukeRuntimes tolerates a docker-less 503: the CLI must keep working against
	// a server that predates it, and the alternative is failing every nuke.
	if r.StatusCode == http.StatusNotFound || r.StatusCode == http.StatusMethodNotAllowed {
		return res, nil
	}
	if r.StatusCode >= 300 {
		return res, fmt.Errorf("DELETE %s: HTTP %d", path, r.StatusCode)
	}
	res.Supported = true
	if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
		// The rows are gone, but how many is unknown: say so rather than
		// report "0 requests, 0 events".
		return res, fmt.Errorf("DELETE %s succeeded but its response could not be read (%v): %w", path, err, errKeeperPurgeCountsUnreadable)
	}
	return res, nil
}

// nukeEscalations hard-deletes crew escalations. crewFilter == "" enumerates
// every crew in the workspace and clears each one's rows (used by the full
// teardown, before the crew rows are deleted — escalations have no workspace FK
// so nothing else stops them orphaning); a non-empty crewFilter (slug or id)
// targets one crew. Per-crew failures are aggregated, not fatal.
func nukeEscalations(ctx context.Context, client *cli.Client, crewFilter string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	var crewIDs []string
	if crewFilter != "" {
		id, err := resolveCrewID(client, crewFilter)
		if err != nil {
			return err
		}
		crewIDs = []string{id}
	} else {
		resp, err := client.Get("/api/v1/crews")
		if err != nil {
			return fmt.Errorf("GET /api/v1/crews: %w", err)
		}
		if err := cli.CheckError(resp); err != nil {
			return fmt.Errorf("GET /api/v1/crews: %w", err)
		}
		var crews []struct {
			ID string `json:"id" yaml:"id"`
		}
		if err := cli.ReadJSON(resp, &crews); err != nil {
			return fmt.Errorf("decode crews: %w", err)
		}
		for _, c := range crews {
			if c.ID != "" {
				crewIDs = append(crewIDs, c.ID)
			}
		}
	}

	var failures []string
	for _, id := range crewIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := client.Delete("/api/v1/crews/" + id + "/escalations")
		if err != nil {
			failures = append(failures, fmt.Sprintf("DELETE crew %s escalations: %v", id, err))
			continue
		}
		if r.StatusCode >= 300 {
			failures = append(failures, fmt.Sprintf("DELETE crew %s escalations: HTTP %d", id, r.StatusCode))
		}
		r.Body.Close()
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d escalation purge failures: %s", len(failures), strings.Join(failures, "; "))
	}
	return nil
}

// runtimeTeardown is what nukeRuntimes established about the docker side.
type runtimeTeardown string

const (
	runtimeTeardownDone        runtimeTeardown = "removed"
	runtimeTeardownUnsupported runtimeTeardown = "unsupported"
)

// nukeRuntimes tears down every crew's docker container(s)+volumes via the
// server. Crew DB deletion is a soft-delete that never touched docker, so
// without this the runtimes orphan. Cached images are preserved server-side (no
// rebuild forced on reseed).
//
// It fails rather than reports success whenever it cannot vouch for the
// teardown: no runtime provider at all ("unavailable" — docker may simply have
// failed at boot, its runtimes still on the daemon) and a partial teardown
// (any container or volume the server could not remove) are errors. Only a
// provider that never makes docker runtimes ("unsupported") is passed over,
// and then said so.
func nukeRuntimes(ctx context.Context, client *cli.Client) (runtimeTeardown, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r, err := client.Post("/api/v1/admin/prune-crew-runtimes", nil)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	var body struct {
		Reason  string   `json:"reason" yaml:"reason"`
		Removed []string `json:"removed" yaml:"removed"`
		Count   int      `json:"count" yaml:"count"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch {
	case r.StatusCode == http.StatusServiceUnavailable && body.Reason == string(runtimeTeardownUnsupported):
		fmt.Fprintln(os.Stderr, "  ! nuke: this server's container provider does not run docker runtimes; no runtime teardown to do")
		return runtimeTeardownUnsupported, nil
	case r.StatusCode == http.StatusServiceUnavailable:
		return "", fmt.Errorf("crew runtime teardown unavailable: the server has no container runtime provider, so runtimes from an earlier start may still exist")
	case r.StatusCode == http.StatusConflict && body.Count == 0:
		return "", errors.New("crew runtime teardown deferred: wait for active work to finish and verify crew runtime state before retrying")
	case r.StatusCode >= 300:
		return "", fmt.Errorf("crew runtime teardown incomplete (HTTP %d): %d resource(s) removed before the failure; see the server log for the rest", r.StatusCode, body.Count)
	}
	return runtimeTeardownDone, nil
}

// ════════════════════════════════════════════════════════════════════════════
// Phase 2: Crews
// ════════════════════════════════════════════════════════════════════════════
