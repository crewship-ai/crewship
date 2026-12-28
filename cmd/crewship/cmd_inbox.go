package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// inboxCmd is the CLI mirror of the /inbox web surface — the unified
// "stuff that needs the human" feed introduced in migration v85.
//
// Crewship is CLI-first: everything the UI exposes must have a
// scriptable equivalent so workspace operators can pipe-glue the
// inbox into their own automation (cron + jq + crewship inbox list,
// for example, to ping Slack when an unread waitpoint piles up).
//
// All four state transitions (read / unread / resolved) live here so
// a script can fully drive the inbox without ever hitting the web UI.
var inboxCmd = &cobra.Command{
	Use:   "inbox",
	Short: "List and triage human-in-the-loop inbox items (waitpoints, escalations, failed runs, messages)",
	Long: `Manage the unified human-in-the-loop inbox — the canonical "things needing
your attention" feed. Backed by inbox_items (migration v85), populated
write-through by waitpoint creation, escalation creation, and run-
failure handlers.

The inbox is the CLI counterpart of the /inbox web page. Same items,
same lifecycle (unread → read → resolved), and the same kind taxonomy
(waitpoint, escalation, failed_run, message).

See also: 'crewship notifychannel' for where those items are delivered
OUTWARD — email, webhook, chat and push. The inbox is the origin, the
journal is the record, a channel is the way out.

Examples:
  crewship inbox list                       # show unread items
  crewship inbox list --state all           # include resolved
  crewship inbox list --kind waitpoint      # narrow by kind
  crewship inbox list --format json | jq    # script-friendly output
  crewship inbox list --all                 # walk every page, not just the first
  crewship inbox list --offset 50           # skip the first 50 rows
  crewship inbox list --cursor <cursor>     # resume after the cursor a page printed
  crewship inbox list --state all --query deploy --space action   # search on the server
  crewship inbox read <id>                  # mark as read
  crewship inbox resolve <id> --action acknowledged   # messages / failed runs
  crewship inbox unread <id>                # flip back to unread

'resolve' applies to the kinds the inbox OWNS — message, failed_run, and an
orphaned waitpoint/escalation whose backing record is already gone. A LIVE
waitpoint or escalation is decided at its source, so that the decision reaches
the run rather than just closing a row; 'inbox resolve' on one is refused, and
tells you which command to run instead. See 'crewship inbox resolve --help'.

Status:
  list      — live (GET /api/v1/inbox)
  get       — live (GET /api/v1/inbox/{id})
  read      — live (PATCH /api/v1/inbox/{id} state=read; every kind)
  unread    — live (PATCH /api/v1/inbox/{id} state=unread)
  resolve   — live (PATCH /api/v1/inbox/{id} state=resolved; inbox-owned kinds)
  archive   — live (PATCH /api/v1/inbox/{id} state=resolved action=archived)`,
}

var inboxListCmd = &cobra.Command{
	Use:   "list",
	Short: "List inbox items",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()

		state, _ := cmd.Flags().GetString("state")
		kind, _ := cmd.Flags().GetString("kind")
		limit, _ := cmd.Flags().GetInt("limit")
		offset, _ := cmd.Flags().GetInt("offset")
		fetchAll, _ := cmd.Flags().GetBool("all")
		cursor, _ := cmd.Flags().GetString("cursor")
		if cursor != "" && cmd.Flags().Changed("offset") {
			return errors.New("--cursor and --offset cannot be combined")
		}

		q := url.Values{}
		q.Set("workspace_id", cli.ResolveWorkspace(flagWorkspace, cliCfg))
		if err := setInboxFilterParams(cmd, client, q, false); err != nil {
			return err
		}
		if state != "" && state != "all" {
			q.Set("state", state)
		} else if state == "all" {
			q.Set("state", "all")
		}
		if kind != "" {
			q.Set("kind", kind)
		}
		if limit > 0 {
			q.Set("limit", fmt.Sprintf("%d", limit))
		}
		// Field tags carry explicit yaml:"..." matching each json:"..." tag —
		// gopkg.in/yaml.v3 does NOT fall back to a json tag when no yaml
		// tag is present, it lowercases the raw Go field name instead
		// (SourceID -> "sourceid" rather than "source_id"). Without the
		// yaml tag, --format yaml and --format json return the same data
		// under different key casing (#1211).
		type inboxPage struct {
			Rows []struct {
				ID             string                 `json:"id" yaml:"id"`
				Kind           string                 `json:"kind" yaml:"kind"`
				SourceID       string                 `json:"source_id" yaml:"source_id"`
				Title          string                 `json:"title" yaml:"title"`
				BodyMD         string                 `json:"body_md" yaml:"body_md"`
				Warning        string                 `json:"warning,omitempty" yaml:"warning,omitempty"`
				SenderType     string                 `json:"sender_type" yaml:"sender_type"`
				SenderName     string                 `json:"sender_name" yaml:"sender_name"`
				AvatarSeed     string                 `json:"avatar_seed,omitempty" yaml:"avatar_seed,omitempty"`
				AvatarStyle    string                 `json:"avatar_style,omitempty" yaml:"avatar_style,omitempty"`
				State          string                 `json:"state" yaml:"state"`
				Priority       string                 `json:"priority" yaml:"priority"`
				Blocking       bool                   `json:"blocking" yaml:"blocking"`
				Payload        map[string]interface{} `json:"payload" yaml:"payload"`
				CreatedAt      string                 `json:"created_at" yaml:"created_at"`
				ResolvedAction string                 `json:"resolved_action" yaml:"resolved_action"`
				// See the note on the `get` struct below: the API sends these,
				// the CLI used to drop them.
				TargetRole string `json:"target_role,omitempty" yaml:"target_role,omitempty"`
				ResolvedBy string `json:"resolved_by_user_id,omitempty" yaml:"resolved_by_user_id,omitempty"`
				ResolvedAt string `json:"resolved_at,omitempty" yaml:"resolved_at,omitempty"`
				// §12 attention contract (work package B10, #2364) — see
				// internal/inbox.WriteThreaded. Omitted for a kind that
				// has not adopted the contract yet.
				ThreadKey      string `json:"thread_key,omitempty" yaml:"thread_key,omitempty"`
				AttentionClass string `json:"attention_class,omitempty" yaml:"attention_class,omitempty"`
				Actions        []struct {
					ID           string `json:"id" yaml:"id"`
					Label        string `json:"label" yaml:"label"`
					Effect       string `json:"effect,omitempty" yaml:"effect,omitempty"`
					Irreversible bool   `json:"irreversible,omitempty" yaml:"irreversible,omitempty"`
				} `json:"actions,omitempty" yaml:"actions,omitempty"`
			} `json:"rows" yaml:"rows"`
			Count       int  `json:"count" yaml:"count"`
			UnreadCount int  `json:"unread_count" yaml:"unread_count"`
			HasMore     bool `json:"has_more" yaml:"has_more"`
			// NextCursor resumes the walk (--cursor); the server sets it with has_more.
			NextCursor string `json:"next_cursor,omitempty" yaml:"next_cursor,omitempty"`
		}

		// The API grew offset/has_more pagination for the web inbox, which
		// walks every page on load. Without --offset/--all the CLI could not
		// reach past the first --limit rows, so the two clients disagreed
		// about what "the whole feed" is and a scripted triage job silently
		// worked on a prefix.
		//
		// The walk is keyset-paged: each request resumes from the previous
		// page's next_cursor, so a row that is added or resolved mid-walk
		// cannot shift the window. --offset still works for a single page.
		var body inboxPage
		acc := body.Rows[:0]
		seen := map[string]bool{}
		for page := 0; ; page++ {
			if page >= maxListPages {
				return fmt.Errorf("inbox stopped after %d pages with more items remaining; no results printed", maxListPages)
			}
			if cursor != "" && seen[cursor] {
				return fmt.Errorf("inbox returned a repeated cursor")
			}
			if cursor != "" {
				seen[cursor] = true
				q.Del("offset")
				q.Set("cursor", cursor)
			} else if offset > 0 {
				q.Set("offset", fmt.Sprintf("%d", offset))
			}
			resp, err := client.Get("/api/v1/inbox?" + q.Encode())
			if err != nil {
				return err
			}
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			body = inboxPage{}
			if err := readListJSON(resp, &body, "rows"); err != nil {
				return err
			}
			acc = append(acc, body.Rows...)
			nextCursor := body.NextCursor
			if !body.HasMore && nextCursor == "" {
				break
			}
			if nextCursor == "" && (len(body.Rows) == 0 || cursor != "") {
				return fmt.Errorf("inbox reports more items without a usable continuation")
			}
			if !fetchAll {
				if nextCursor != "" {
					fmt.Fprintf(os.Stderr, "more items: resume with --cursor %s\n", nextCursor)
				} else {
					fmt.Fprintf(os.Stderr, "more items: resume with --offset %d\n", offset+len(body.Rows))
				}
				break
			}
			if body.NextCursor == "" {
				// A server without cursors: fall back to the offset walk.
				offset += len(body.Rows)
				cursor = ""
				continue
			}
			cursor = body.NextCursor
		}
		body.Rows = acc
		body.Count = len(acc)

		f := newFormatter()
		// "quiet" suppresses table output entirely so a script can
		// pipe the exit status without parsing rows. Match approvals'
		// + journal's behavior so cross-command UX stays consistent.
		if f.Format == "quiet" {
			return nil
		}
		return f.AutoHuman(body.Rows, func() {
			// Table output — color the STATE column so an unread waitpoint
			// is impossible to miss when the user is scanning a 50-row feed.
			// Same chip idiom as approvals.
			for _, r := range body.Rows {
				stateColor := cli.Gray
				switch r.State {
				case "unread":
					stateColor = cli.Yellow
				case "read":
					stateColor = cli.Cyan
				case "resolved":
					stateColor = cli.Green
				}
				kindColor := cli.Dim
				switch r.Kind {
				case "waitpoint":
					kindColor = cli.Yellow
				case "escalation":
					kindColor = cli.Red
				case "failed_run":
					kindColor = cli.Red
				case "message":
					kindColor = cli.Cyan
				}
				fmt.Printf("%s%-32s%s  %s[%-8s]%s  %s%-10s%s  %s%-9s%s  %-16s  %s\n",
					cli.Dim, truncateString(r.ID, 32), cli.Reset,
					stateColor, r.State, cli.Reset,
					kindColor, r.Kind, cli.Reset,
					cli.Bold, r.Priority, cli.Reset,
					truncateString(r.SenderName, 16),
					truncateString(r.Title, 60),
				)
			}
			fmt.Printf("\n%s%d items · %d unread%s\n", cli.Dim, body.Count, body.UnreadCount, cli.Reset)
			// The web Inbox shows sites agents asked for next to these
			// items; they live in their own list, so show them here too.
			if kind == "" && state != "resolved" {
				printPendingNetworkRequests(client)
			}
		})
	},
}

var inboxReadCmd = &cobra.Command{
	Use:   "read <id>",
	Short: "Mark an inbox item as read (still visible, just no longer unread)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return patchInboxState(args[0], "read", "")
	},
}

var inboxUnreadCmd = &cobra.Command{
	Use:   "unread <id>",
	Short: "Flip an inbox item back to unread",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return patchInboxState(args[0], "unread", "")
	},
}

var inboxResolveCmd = &cobra.Command{
	Use:   "resolve <id>",
	Short: "Mark an inbox item resolved",
	Long: `Mark an inbox item as resolved. The optional --action records what
the user did so the audit trail records the decision shape, not just
"someone closed it":

  approved | denied | retried | cancelled | acknowledged | dismissed

WHICH KINDS THIS APPLIES TO

  message, failed_run              — always; the inbox owns these rows
  waitpoint, escalation            — only when the backing record is already
                                     gone (an orphan the sweep left behind).
                                     A LIVE one is refused with 409.

That refusal is the design, not a gap. This is the inbox-side resolve only: it
does NOT call the source endpoint, so resolving a live waitpoint here would
close the row and leave the routine parked forever, waiting for a decision that
never reached it. The decision has to be made where it drives the run.

For a live item, use the source command — 'inbox resolve' prints the exact one
when it refuses:

  crewship routine waitpoints approve <token>   # the waitpoint the run is on
  crewship routine waitpoints reject <token>
  crewship approvals approve <id>               # waitpoints via approvals queue
  crewship approvals deny <id>                  # (both incl. ephemeral-hire reviews)
  crewship escalation resolve <id> ...          # escalations via escalation lifecycle
  crewship hire approve <agent-id>              # ephemeral-hire PENDING_REVIEW waitpoints

'crewship inbox read <id>' works on every kind, and is what you want when you
have dealt with an item at its source and just want it out of the unread feed.

Examples:
  crewship inbox resolve <id> --action acknowledged   # a message
  crewship inbox resolve <id> --action retried        # a failed run
  crewship inbox resolve <id>                         # generic resolve, no action`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		action, _ := cmd.Flags().GetString("action")
		return patchInboxState(args[0], "resolved", action)
	},
}

// tierReason names the credential tier that forces a second approver, using
// the label the SERVER sent. The CLI deliberately keeps no copy of which tier
// that is: against a server whose tier table has moved, a locally-derived "L4"
// would be a confident wrong answer.
// fourEyesAgent names the agent the four-eyes rule is about: whoever OWNS it
// cannot resolve. The payload's agent_name is authoritative because the server
// compares against agents.created_by_user_id of the REQUESTING agent, and on a
// keeper credential escalation the sender is the keeper rather than that agent.
// Falls back to the sender for the escalations-backed flow, where the two are
// the same, and to a description when neither is known.
func fourEyesAgent(payload map[string]any, sender string) string {
	if payload != nil {
		if name, ok := payload["agent_name"].(string); ok && name != "" {
			return name
		}
	}
	if sender != "" {
		return sender
	}
	return "the agent that raised this"
}

func tierReason(label string) string {
	if label == "" {
		return "the credential's tier"
	}
	return label + " credentials"
}

// inboxGetCmd is the read-detail counterpart of `inbox list`: it fetches
// ONE item with its full body + payload (the context the list view
// omits), giving the CLI parity with the web detail pane. An agent
// triaging via CLI uses this to read the change plan / escalation context
// before deciding. Backed by GET /api/v1/inbox/{id}.
var inboxGetCmd = &cobra.Command{
	Use:   "get <id>",
	Short: "Show a single inbox item with its full body and context",
	Long: `Fetch one inbox item by id, including its markdown body and the
structured payload (Context) that 'inbox list' leaves out. This is the
CLI counterpart of the web detail pane.

Examples:
  crewship inbox get <id>
  crewship inbox get <id> --format json | jq .payload`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		path := "/api/v1/inbox/" + url.PathEscape(args[0]) +
			"?workspace_id=" + url.QueryEscape(cli.ResolveWorkspace(flagWorkspace, cliCfg))
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		// See the matching comment on inboxListCmd's row struct above —
		// explicit yaml tags are required here for the same reason (#1211).
		var item struct {
			ID             string                 `json:"id" yaml:"id"`
			Kind           string                 `json:"kind" yaml:"kind"`
			SourceID       string                 `json:"source_id" yaml:"source_id"`
			Title          string                 `json:"title" yaml:"title"`
			BodyMD         string                 `json:"body_md" yaml:"body_md"`
			Warning        string                 `json:"warning,omitempty" yaml:"warning,omitempty"`
			SenderType     string                 `json:"sender_type" yaml:"sender_type"`
			SenderName     string                 `json:"sender_name" yaml:"sender_name"`
			AvatarSeed     string                 `json:"avatar_seed,omitempty" yaml:"avatar_seed,omitempty"`
			AvatarStyle    string                 `json:"avatar_style,omitempty" yaml:"avatar_style,omitempty"`
			State          string                 `json:"state" yaml:"state"`
			Priority       string                 `json:"priority" yaml:"priority"`
			Blocking       bool                   `json:"blocking" yaml:"blocking"`
			ResolvedAction string                 `json:"resolved_action" yaml:"resolved_action"`
			CreatedAt      string                 `json:"created_at" yaml:"created_at"`
			Payload        map[string]interface{} `json:"payload" yaml:"payload"`
			// The API has always sent these three; the CLI dropped them, so an
			// operator (or an agent) driving through the CLI could not see who a
			// row was addressed to, who closed it, or when. Addressing is the
			// difference between "someone else may take this" and "only I can",
			// and it is what the target-role/decider contract is checked against.
			TargetRole string `json:"target_role,omitempty" yaml:"target_role,omitempty"`
			ResolvedBy string `json:"resolved_by_user_id,omitempty" yaml:"resolved_by_user_id,omitempty"`
			ResolvedAt string `json:"resolved_at,omitempty" yaml:"resolved_at,omitempty"`
			// §12 attention contract (work package B10, #2364) — see
			// internal/inbox.WriteThreaded. Omitted for a kind that has not
			// adopted the contract yet.
			ThreadKey      string `json:"thread_key,omitempty" yaml:"thread_key,omitempty"`
			AttentionClass string `json:"attention_class,omitempty" yaml:"attention_class,omitempty"`
			// Detail-only, waitpoint/escalation only: whether a row still exists
			// that can decide this. A pointer for the same reason the server's
			// is — false ("checked, the gate is live") must survive the trip,
			// because it is what predicts the 409 `inbox resolve` would answer.
			SourceMissing *bool `json:"source_missing,omitempty" yaml:"source_missing,omitempty"`
			Actions       []struct {
				ID           string `json:"id" yaml:"id"`
				Label        string `json:"label" yaml:"label"`
				Effect       string `json:"effect,omitempty" yaml:"effect,omitempty"`
				Irreversible bool   `json:"irreversible,omitempty" yaml:"irreversible,omitempty"`
			} `json:"actions,omitempty" yaml:"actions,omitempty"`
			// Four-eyes on a credential escalation (#1574), as the server
			// computes it at read time. The CLI is the third surface offering a
			// resolve on this row, and it was the third one saying nothing about
			// the refusal that resolve would answer with.
			SecondApproverRequired     bool   `json:"second_approver_required,omitempty" yaml:"second_approver_required,omitempty"`
			SecondApproverByWorkspace  bool   `json:"second_approver_by_workspace,omitempty" yaml:"second_approver_by_workspace,omitempty"`
			SecondApproverByTier       bool   `json:"second_approver_by_tier,omitempty" yaml:"second_approver_by_tier,omitempty"`
			SecondApproverOwnerUnknown bool   `json:"second_approver_owner_unknown,omitempty" yaml:"second_approver_owner_unknown,omitempty"`
			SecondApproverNoRequester  bool   `json:"second_approver_requester_unknown,omitempty" yaml:"second_approver_requester_unknown,omitempty"`
			RequestingAgentSlug        string `json:"requesting_agent_slug,omitempty" yaml:"requesting_agent_slug,omitempty"`
			SecurityLevelLabel         string `json:"security_level_label,omitempty" yaml:"security_level_label,omitempty"`
			// Evidence is the facts block: the consequences of granting this
			// credential, as query results rather than advice. Pointers all the way
			// down because absent ("the query failed, nobody knows") and
			// exists:false ("we looked, there is none") are different answers, and
			// flattening them turns a database outage into an argument.
			Evidence *struct {
				LastBackup *struct {
					Exists   bool   `json:"exists" yaml:"exists"`
					AgeHours int    `json:"age_hours" yaml:"age_hours"`
					Scope    string `json:"scope" yaml:"scope"`
				} `json:"last_backup,omitempty" yaml:"last_backup,omitempty"`
				NarrowerCredential *struct {
					Exists        bool   `json:"exists" yaml:"exists"`
					Name          string `json:"name,omitempty" yaml:"name,omitempty"`
					SecurityLevel int    `json:"security_level,omitempty" yaml:"security_level,omitempty"`
				} `json:"narrower_credential,omitempty" yaml:"narrower_credential,omitempty"`
			} `json:"evidence,omitempty" yaml:"evidence,omitempty"`
		}
		if err := cli.ReadJSON(resp, &item); err != nil {
			return err
		}

		f := newFormatter()
		if f.Format == "quiet" {
			return nil
		}
		return f.AutoHuman(item, func() {
			// Human detail view.
			fmt.Printf("%s%s%s\n", cli.Bold, item.Title, cli.Reset)
			fmt.Printf("%s%s · %s · %s%s\n", cli.Dim, item.Kind, item.State, item.Priority, cli.Reset)
			from := item.SenderName
			if from == "" {
				from = item.SenderType
			}
			if from != "" {
				fmt.Printf("%sfrom %s%s\n", cli.Dim, from, cli.Reset)
			}
			fmt.Printf("%sid %s%s\n", cli.Dim, item.ID, cli.Reset)
			// What is being approved, on its own labelled line and above the
			// body: the Context dump at the bottom is a key/value list nobody
			// should have to mine for the one fact that decides the verdict.
			if link, ok := item.Payload["link_url"].(string); ok && link != "" {
				fmt.Printf("%slink%s        %s\n", cli.Dim, cli.Reset, link)
			}
			if name, ok := item.Payload["credential_name"].(string); ok && name != "" {
				fmt.Printf("%scredential%s  %s\n", cli.Dim, cli.Reset, name)
			}
			if item.ResolvedAction != "" {
				fmt.Printf("%sresolved · %s%s\n", cli.Green, item.ResolvedAction, cli.Reset)
			}
			// Same placement and reason as the four-eyes notice below: this
			// decides whether `inbox resolve` will work on this row at all.
			// Silent when the server did not run the probe (a list-only kind,
			// or a pre-#2225 server) rather than guessing, and silent for
			// resolved items — `inbox resolve <id>` writes state "resolved"
			// with an empty resolved_action, so ResolvedAction alone cannot
			// distinguish them from fresh rows.
			if item.SourceMissing != nil && item.State != "resolved" {
				if *item.SourceMissing {
					fmt.Printf("%ssource gone · nothing left to decide this — `crewship inbox resolve %s` dismisses it%s\n",
						cli.Yellow, item.ID, cli.Reset)
				} else {
					fmt.Printf("%ssource live · decide it at the source (`crewship inbox resolve` answers 409 and prints the command)%s\n",
						cli.Dim, cli.Reset)
				}
			}
			// Before the body, because it decides whether resolving this from
			// here will work at all. Silent against a pre-#1574 server rather
			// than guessing — the CLI has no copy of the rule to guess with.
			if item.SecondApproverRequired {
				why := "workspace policy"
				switch {
				case item.SecondApproverByTier && item.SecondApproverByWorkspace:
					why = "workspace policy + " + tierReason(item.SecurityLevelLabel)
				case item.SecondApproverByTier:
					why = tierReason(item.SecurityLevelLabel)
				}
				// The agent that ASKED, not the sender: on a keeper credential
				// escalation the keeper raises the item, and nobody answers for it.
				who := fourEyesAgent(item.Payload, from)
				fmt.Printf("%s2nd approver required · %s%s\n", cli.Yellow, why, cli.Reset)
				note := fourEyesNote(who, item.SecondApproverNoRequester, item.SecondApproverOwnerUnknown)
				fmt.Printf("%s%s%s\n", cli.Dim, note, cli.Reset)
			}
			// Before the body for the same reason the four-eyes notice is: these
			// decide whether to press the button, and the body is the model's case
			// for the verdict it already reached.
			if ev := item.Evidence; ev != nil {
				fmt.Printf("\n%sChecked against the database — not the agent's account%s\n", cli.Dim, cli.Reset)
				if b := ev.LastBackup; b != nil {
					if b.Exists {
						// The scope qualifier travels with the number: backup_catalog is
						// scoped to a workspace, never a table, and "6h ago" read as
						// "this table can be restored" is the invention to avoid.
						fmt.Printf("  last backup          %dh ago (%s-wide, not this table)\n", b.AgeHours, b.Scope)
					} else {
						fmt.Printf("  last backup          %snone recorded%s\n", cli.Yellow, cli.Reset)
					}
				}
				if n := ev.NarrowerCredential; n != nil {
					if n.Exists {
						fmt.Printf("  narrower credential  %s (L%d)\n", n.Name, n.SecurityLevel)
					} else {
						fmt.Printf("  narrower credential  none for this provider\n")
					}
				}
			}
			if item.Warning != "" {
				fmt.Printf("\n%s\n", item.Warning)
			}
			if item.BodyMD != "" {
				fmt.Printf("\n%s\n", item.BodyMD)
			}
			if len(item.Payload) > 0 {
				fmt.Printf("\n%sContext:%s\n", cli.Bold, cli.Reset)
				for k, v := range item.Payload {
					fmt.Printf("  %s%-18s%s %v\n", cli.Dim, k, cli.Reset, v)
				}
			}
		})
	},
}

// inboxArchiveCmd is the CLI mirror of the web "Archive" action — the
// Gmail-style "get it out of my inbox without making a decision" move.
// It's resolve with a dedicated resolved_action ("archived") so the
// audit trail distinguishes an archive from an explicit approve/dismiss,
// and the web Archived tab (state=resolved) picks it up. Restore with
// `crewship inbox unread <id>`.
//
// Only non-decision kinds archive: a waitpoint/escalation is source-
// managed (the server 409s a resolved PATCH for those), so this is for
// messages, failed-run notices, and advisories.
var inboxArchiveCmd = &cobra.Command{
	Use:   "archive <id>",
	Short: "Archive an inbox item (clear it from the inbox without a decision)",
	Long: `Archive an inbox item — move it out of the active inbox into the
Archived view without recording an approve/deny/dismiss decision. This
is the CLI counterpart of the web Archive button.

Archiving maps to resolve with action=archived. Restore an archived
item with 'crewship inbox unread <id>'.

Only non-decision items can be archived (messages, failed-run notices,
advisories). Waitpoints, escalations, and ephemeral-hire PENDING_REVIEW
items are source-managed — resolve those through their decision flow
instead: 'crewship approvals approve <id>' or 'crewship approvals deny
<id>' (hire reviews appear there too), 'crewship escalation resolve
<id>', or 'crewship hire approve <agent-id>'.

Examples:
  crewship inbox archive <id>
  crewship inbox unread <id>     # restore an archived item`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return patchInboxState(args[0], "resolved", "archived")
	},
}

// inboxActCmd — POST /api/v1/inbox/{id}/act (B15, #2389): perform one of a
// run_needs_human card's actions. `answer` is the one that resumes the run:
// the input becomes a comment on the issue and is delivered to the agent's
// session as its next delivery; the run continues from its checkpoint.
var inboxActCmd = &cobra.Command{
	Use:   "act <id> <answer|take_over|dismiss>",
	Short: "Act on a NEEDS_HUMAN card: answer the agent (resumes the run), take over, or dismiss",
	Long: `Act on a run_needs_human inbox card — the card a run raises when it
reports outcome NEEDS_HUMAN (blocked on a decision, input or credential).

  answer     --input is required. Your text is posted as a comment on the
             issue and delivered to the SAME agent session that asked; the
             run resumes from its checkpoint with your answer as the next
             delivery. One delivery, one run.
  take_over  You continue the work yourself. The agent's session goes idle.
  dismiss    No further work now. The agent's session goes idle.

Every action writes a receipt on the issue's event log (inbox_acted: who,
which action, the session's agent_version, and for answer the delivery
and run it produced) and resolves the card in place — the same thread,
no new card. Acting twice is refused (409).

Only run_needs_human cards accept actions here. Waitpoints and
escalations are decided through their own commands ('crewship routine
waitpoints approve', 'crewship escalation resolve').

Examples:
  crewship inbox act <id> answer --input "Use the staging bucket, not prod"
  crewship inbox act <id> take_over
  crewship inbox act <id> dismiss`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		input, _ := cmd.Flags().GetString("input")
		client := newAPIClient()
		path := "/api/v1/inbox/" + url.PathEscape(args[0]) + "/act?workspace_id=" +
			url.QueryEscape(cli.ResolveWorkspace(flagWorkspace, cliCfg))
		resp, err := client.Post(path, map[string]string{"action": args[1], "input": input})
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			ID          string `json:"id" yaml:"id"`
			State       string `json:"state" yaml:"state"`
			Action      string `json:"action" yaml:"action"`
			QueuePaused bool   `json:"queue_paused,omitempty" yaml:"queue_paused,omitempty"`
			Receipt     struct {
				DeliveryID    string `json:"delivery_id" yaml:"delivery_id"`
				RunID         string `json:"run_id" yaml:"run_id"`
				DispatchState string `json:"dispatch_state" yaml:"dispatch_state"`
				Seq           int    `json:"seq" yaml:"seq"`
				AgentVersion  *int64 `json:"agent_version" yaml:"agent_version"`
			} `json:"receipt" yaml:"receipt"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		if cli.ResolveFormat(flagFormat, cliCfg) == "json" {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(out)
		}
		switch out.Action {
		case "answer":
			if out.Receipt.DispatchState == "queued" {
				behind := "the run in progress"
				if out.Receipt.RunID != "" {
					behind = "run " + out.Receipt.RunID
				}
				cli.PrintSuccess(fmt.Sprintf("Answered %s → waits until %s ends; receipt seq %d", out.ID, behind, out.Receipt.Seq))
				break
			}
			run := out.Receipt.RunID
			if run == "" {
				run = "(not known)"
			}
			cli.PrintSuccess(fmt.Sprintf("Answered %s → delivered to the agent's session (%s), run %s; receipt seq %d",
				out.ID, out.Receipt.DispatchState, run, out.Receipt.Seq))
			if out.QueuePaused {
				fmt.Fprintln(os.Stderr, "The run waits for an administrator to resume the queue.")
			}
		default:
			cli.PrintSuccess(fmt.Sprintf("%s on %s → card resolved, session idle; receipt seq %d", out.Action, out.ID, out.Receipt.Seq))
		}
		return nil
	},
}

// patchInboxState issues a PATCH to /api/v1/inbox/{id} with the new
// state + optional resolved_action. Shared by all three transition
// subcommands so the request shape stays in one place.
func patchInboxState(id, state, action string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	if err := requireWorkspace(); err != nil {
		return err
	}
	client := newAPIClient()

	body := map[string]string{"state": state}
	if action != "" {
		body["resolved_action"] = action
	}
	path := "/api/v1/inbox/" + url.PathEscape(id) + "?workspace_id=" + url.QueryEscape(cli.ResolveWorkspace(flagWorkspace, cliCfg))
	resp, err := client.Patch(path, body)
	if err != nil {
		return err
	}
	if err := cli.CheckError(resp); err != nil {
		return inboxSourceHint(client, id, err)
	}
	cli.PrintSuccess(fmt.Sprintf("Inbox %s → %s", id, state))
	return nil
}

// inboxSourceHint turns the server's 409 into a command the caller can run.
//
// The refusal itself is correct and deliberate (inbox_handler.go): a LIVE
// waitpoint or escalation must be decided at its source, because that is what
// makes the decision drive the run — resolving it in the inbox would close the
// row and leave the routine parked forever. Only a source-LESS row (an orphan
// whose backing record is gone) may be dismissed from here.
//
// What the CLI got wrong was stopping at the refusal. The error names an
// internal endpoint path, which is not something an operator can run, and the
// token the source command needs is one GET away. `routine run` already prints
// the same pair of commands when it parks on a waitpoint; this makes the inbox
// answer in the same shape.
//
// Best-effort throughout: the ORIGINAL error is always returned, decorated
// where possible. A failed enrichment must not replace a real conflict with a
// lookup error.
func inboxSourceHint(client *cli.Client, id string, err error) error {
	var apiErr *cli.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		return err
	}

	kind, _ := apiErr.Extensions["kind"].(string)
	sourceID := ""
	// The 409 body echoes the kind but not the source id, and the source id
	// IS the token the follow-up command takes, so fetch the row for it.
	if resp, gerr := client.Get("/api/v1/inbox/" + url.PathEscape(id) +
		"?workspace_id=" + url.QueryEscape(cli.ResolveWorkspace(flagWorkspace, cliCfg))); gerr == nil {
		if cli.CheckError(resp) == nil {
			var item struct {
				Kind     string `json:"kind" yaml:"kind"`
				SourceID string `json:"source_id" yaml:"source_id"`
			}
			if cli.ReadJSON(resp, &item) == nil {
				sourceID = item.SourceID
				if kind == "" {
					kind = item.Kind
				}
			}
		}
	}

	var hint string
	switch kind {
	case "waitpoint":
		token := sourceID
		if token == "" {
			token = "<token>"
		}
		hint = fmt.Sprintf(
			"\nThis is a live waitpoint: the decision has to reach the run, so it is made at the source.\n"+
				"  approve: crewship routine waitpoints approve %s --comment \"LGTM\"\n"+
				"  reject:  crewship routine waitpoints reject %s\n"+
				"  mark it read here instead: crewship inbox read %s",
			token, token, id)
	case "escalation":
		target := sourceID
		if target == "" {
			target = "<escalation-id>"
		}
		hint = fmt.Sprintf(
			"\nThis is a live escalation: resolving it in the inbox would close the row without answering it.\n"+
				"  approve: crewship escalation resolve %s --action approve\n"+
				"  reject:  crewship escalation resolve %s --action reject\n"+
				"  mark it read here instead: crewship inbox read %s",
			target, target, id)
	default:
		return err
	}
	return fmt.Errorf("%w%s", err, hint)
}

// inboxCountCmd is the scriptable mirror of GET /api/v1/inbox/count —
// the bell-badge endpoint. Returns a single integer (or the full JSON
// object if --format json is set) so a shell can branch on the unread
// volume without parsing the full list payload.
//
// Note: client-side filters (--crew/--workspace/--priority/--blocking)
// were considered but the server doesn't filter inbox by any of those
// today — kind + state are the only supported narrowing parameters.
// We don't synthesise client-side filtering because the list endpoint
// caps at 500 rows, so a slow filter would silently miss items beyond
// the cap. If the server grows real filters, add the flags here.
var inboxCountCmd = &cobra.Command{
	Use:   "count",
	Short: "Print the number of unread inbox items (bell-badge endpoint)",
	Long: `Return the count of unread items in the workspace inbox. Backed by
GET /api/v1/inbox/count — cheaper than 'inbox list' for polling loops
that only need the bell-badge number.

Examples:
  crewship inbox count                  # prints the integer
  crewship inbox count --format json    # {"unread_count": N}`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get("/api/v1/inbox/count")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body struct {
			UnreadCount int `json:"unread_count" yaml:"unread_count"`
		}
		if err := cli.ReadJSON(resp, &body); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(body, func() {
			fmt.Println(body.UnreadCount)
		})
	},
}

// inboxCountsResponse mirrors GET /api/v1/inbox/counts.
type inboxCountsResponse struct {
	Total  int                         `json:"total" yaml:"total"`
	Unread int                         `json:"unread" yaml:"unread"`
	Spaces inboxSpaceCounts            `json:"spaces" yaml:"spaces"`
	ByKind map[string]inboxSpaceCounts `json:"by_kind" yaml:"by_kind"`
	// Facet counts over the same rows: active items per attention class, and
	// items per deadline bucket (soon overlaps the others).
	ByAttention map[string]int `json:"by_attention" yaml:"by_attention"`
	ByDeadline  map[string]int `json:"by_deadline" yaml:"by_deadline"`
}

// inboxFilterFlags are the server-side search and filter flags shared by
// `inbox list` and `inbox counts`: one vocabulary, so a count and the rows it
// labels are asked the same question.
func addInboxFilterFlags(c *cobra.Command) {
	c.Flags().StringP("query", "q", "", "Search title, body, sender, kind and the crew/agent names")
	c.Flags().String("space", "", "Only one space: action|updates|history")
	c.Flags().Bool("unread", false, "Only items unread for you")
	c.Flags().String("attention", "", "Only active items of one attention class: decision|input|review|repair")
	c.Flags().String("deadline", "", "Only items by deadline: hour|today|soon|none")
	c.Flags().String("crew", "", "Only items about one crew (slug or id)")
	c.Flags().String("agent", "", "Only items about one agent (id, slug or name)")
	c.Flags().String("day-end", "", "End of \"today\" for the deadline buckets, RFC 3339 (default: the end of your local day)")
}

// inboxLocalDayEnd is the last millisecond of now's calendar day in now's own
// zone, as RFC 3339 — what the web inbox sends (endOfLocalDay in
// inbox-v2-derive.ts). Without it the server ends "today" at midnight UTC,
// which for anyone east or west of Greenwich is not today.
func inboxLocalDayEnd(now time.Time) string {
	end := time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, 999_000_000, now.Location())
	return end.Format(time.RFC3339Nano)
}

// setInboxFilterParams copies the filter flags that were set into q. --crew
// is resolved to the id the server filters on (a slug matched nothing).
// withDayEnd says whether this request reads a "today" deadline bucket — the
// counts always do (by_deadline), the list only for --deadline today — and
// then the caller's local end of day goes with it unless --day-end overrides.
func setInboxFilterParams(cmd *cobra.Command, client *cli.Client, q url.Values, withDayEnd bool) error {
	for flag, param := range map[string]string{"query": "q", "space": "space", "attention": "attention",
		"deadline": "deadline", "agent": "agent"} {
		if v, _ := cmd.Flags().GetString(flag); v != "" {
			q.Set(param, v)
		}
	}
	if v, _ := cmd.Flags().GetBool("unread"); v {
		q.Set("unread", "true")
	}
	if crew, _ := cmd.Flags().GetString("crew"); strings.TrimSpace(crew) != "" {
		id, err := resolveCrewID(client, crew)
		if err != nil {
			// Historical inbox rows retain the ID after a crew is deleted.
			// Only a not-found CUID may pass through; auth/network failures
			// and unresolved slugs must remain errors.
			if !looksLikeCUID(crew) || cli.ExitCodeFor(err) != cli.ExitNotFound {
				return err
			}
			id = crew
		}
		q.Set("crew", id)
	}
	dayEnd, _ := cmd.Flags().GetString("day-end")
	if dayEnd != "" {
		if _, err := time.Parse(time.RFC3339, dayEnd); err != nil {
			return fmt.Errorf("invalid --day-end %q: want RFC 3339, e.g. 2026-10-29T23:59:59+01:00", dayEnd)
		}
	}
	if withDayEnd || q.Get("deadline") == "today" {
		if dayEnd == "" {
			dayEnd = inboxLocalDayEnd(time.Now())
		}
		q.Set("day_end", dayEnd)
	}
	return nil
}

type inboxSpaceCounts struct {
	Action  int `json:"action" yaml:"action"`
	Updates int `json:"updates" yaml:"updates"`
	History int `json:"history" yaml:"history"`
}

// inboxCountsCmd is the scriptable mirror of GET /api/v1/inbox/counts — the
// totals the Inbox page labels its spaces and kind filter with, without
// walking every page of the list.
var inboxCountsCmd = &cobra.Command{
	Use:   "counts",
	Short: "Print inbox totals per space (to handle / updates / history) and per kind",
	Long: `Return how many inbox items you can see in each space and kind. Backed by
GET /api/v1/inbox/counts — one request, same visibility as 'inbox list'.

  to handle   active, with a real action behind it (approvals, proposals, blocking items)
  updates     active, informational
  history     resolved

Counts are inbox items only; approvals-queue rows and issue tasks that the web
page merges in are not included.

The same filters as 'inbox list' (--query, --space, --unread, --attention,
--deadline, --crew, --agent, --kind) narrow the counts to the rows that list
would return. With no filter, by_attention counts active items per attention
class and by_deadline per deadline bucket.

"today" ends at the end of your local day, as on the web page: the CLI sends
it as day_end. --day-end sets another end (RFC 3339), e.g. for a script that
reports on someone else's day.

Examples:
  crewship inbox counts
  crewship inbox counts --attention decision
  crewship inbox counts --format json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		q := url.Values{}
		if err := setInboxFilterParams(cmd, client, q, true); err != nil {
			return err
		}
		if kind, _ := cmd.Flags().GetString("kind"); kind != "" {
			q.Set("kind", kind)
		}
		resp, err := client.Get("/api/v1/inbox/counts?" + q.Encode())
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body inboxCountsResponse
		if err := cli.ReadJSON(resp, &body); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(body, func() {
			fmt.Printf("%d items · %d unread\n\n", body.Total, body.Unread)
			fmt.Printf("%-34s %9s %9s %9s\n", "", "to handle", "updates", "history")
			fmt.Printf("%-34s %9d %9d %9d\n", "all kinds", body.Spaces.Action, body.Spaces.Updates, body.Spaces.History)
			kinds := make([]string, 0, len(body.ByKind))
			for k := range body.ByKind {
				kinds = append(kinds, k)
			}
			sort.Strings(kinds)
			for _, k := range kinds {
				c := body.ByKind[k]
				fmt.Printf("%-34s %9d %9d %9d\n", k, c.Action, c.Updates, c.History)
			}
			printFacet := func(title string, keys []string, m map[string]int) {
				if len(m) == 0 {
					return
				}
				fmt.Printf("\n%s:", title)
				for _, k := range keys {
					fmt.Printf("  %s %d", k, m[k])
				}
				fmt.Println()
			}
			printFacet("attention", []string{"decision", "input", "review", "repair"}, body.ByAttention)
			printFacet("deadline", []string{"hour", "today", "soon", "none"}, body.ByDeadline)
		})
	},
}

// inboxBulkCmd groups multi-item state transitions. It submits the id set to
// the server-side POST /api/v1/inbox/bulk endpoint (one request flips many
// rows) in chunks of 500 — the endpoint's id cap. The server SKIPS, never
// closes, anything that needs an explicit human decision (source-managed
// waitpoints/escalations + blocking rows) on a resolve, and reports
// updated / skipped / not_found counts.
var inboxBulkCmd = &cobra.Command{
	Use:   "bulk",
	Short: "Bulk operations on inbox items (read / resolve)",
	Long: `Apply the same state transition to multiple inbox items in one go.

Backed by POST /api/v1/inbox/bulk — a single request flips the whole set
(chunked at 500 ids per call). On a resolve the server skips decision
items (source-managed waitpoints/escalations and blocking rows) rather
than closing them, and reports updated / skipped / not_found counts.

Examples:
  crewship inbox bulk read --ids id1,id2,id3
  crewship inbox bulk resolve --ids id1,id2 --action acknowledged
  crewship inbox bulk read --all-unread       # mark every unread item read`,
}

var inboxBulkReadCmd = &cobra.Command{
	Use:   "read",
	Short: "Bulk-mark inbox items as read",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runInboxBulk(cmd, "read", "")
	},
}

var inboxBulkResolveCmd = &cobra.Command{
	Use:   "resolve",
	Short: "Bulk-mark inbox items as resolved",
	RunE: func(cmd *cobra.Command, args []string) error {
		action, _ := cmd.Flags().GetString("action")
		return runInboxBulk(cmd, "resolved", action)
	},
}

// inboxBulkChunk matches the server's /inbox/bulk id cap (bulkMaxIDs). A
// larger --ids set is submitted in chunks of this size so the request never
// trips the 400 "too many ids" guard.
const inboxBulkChunk = 500

// runInboxBulk resolves the target id set (either explicit --ids or every
// unread item via --all-unread), then submits them to the server-side
// POST /api/v1/inbox/bulk endpoint in chunks of 500 (the endpoint's id cap).
// One request flips many rows atomically; the server applies the same
// decision-item protection it uses for the web UI (source-managed kinds +
// blocking rows are SKIPPED on resolve, never closed), so the response
// reports updated / skipped / not_found counts which we aggregate.
func runInboxBulk(cmd *cobra.Command, state, action string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	if err := requireWorkspace(); err != nil {
		return err
	}

	idsRaw, _ := cmd.Flags().GetString("ids")
	allUnread, _ := cmd.Flags().GetBool("all-unread")
	if idsRaw == "" && !allUnread {
		return fmt.Errorf("either --ids <csv> or --all-unread is required")
	}
	if idsRaw != "" && allUnread {
		return fmt.Errorf("--ids and --all-unread are mutually exclusive")
	}

	client := newAPIClient()

	// Build the target id list. --all-unread fetches the current unread
	// page (server-side, capped at 500) so a single CLI invocation can
	// clear the queue without the user copy-pasting ids by hand. We leave
	// workspace_id off the query so the client injects the resolved
	// workspace id (CUID) — passing the raw configured value here can be a
	// slug, which is the inbox-403 trap the bulk flow used to hit.
	var ids []string
	if allUnread {
		q := url.Values{}
		q.Set("state", "unread")
		q.Set("limit", fmt.Sprintf("%d", inboxBulkChunk))
		resp, err := client.Get("/api/v1/inbox?" + q.Encode())
		if err != nil {
			return fmt.Errorf("list unread: %w", err)
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body struct {
			Rows []struct {
				ID string `json:"id" yaml:"id"`
			} `json:"rows" yaml:"rows"`
		}
		if err := readListJSON(resp, &body, "rows"); err != nil {
			return err
		}
		for _, r := range body.Rows {
			ids = append(ids, r.ID)
		}
		if len(ids) == 0 {
			cli.PrintSuccess("Inbox is already clean — nothing to do.")
			return nil
		}
		// Server caps the page at 500 and exposes no cursor today. If
		// we hit the cap, refuse to silently miss the tail — make the
		// user re-run after this batch, or narrow with explicit --ids.
		if len(ids) == inboxBulkChunk {
			return fmt.Errorf(
				"hit the %d unread-item page cap; no items were changed because this command cannot tell whether more unread items exist — pass --ids to target a specific subset",
				inboxBulkChunk,
			)
		}
	} else {
		for _, raw := range strings.Split(idsRaw, ",") {
			id := strings.TrimSpace(raw)
			if id != "" {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return fmt.Errorf("--ids parsed to empty list (got %q)", idsRaw)
		}
	}

	totalUpdated, totalSkipped, totalNotFound := 0, 0, 0
	for start := 0; start < len(ids); start += inboxBulkChunk {
		end := start + inboxBulkChunk
		if end > len(ids) {
			end = len(ids)
		}
		reqBody := map[string]interface{}{
			"ids":   ids[start:end],
			"state": state,
		}
		if action != "" {
			reqBody["resolved_action"] = action
		}
		resp, err := client.Post("/api/v1/inbox/bulk", reqBody)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			Updated  int `json:"updated" yaml:"updated"`
			Skipped  int `json:"skipped" yaml:"skipped"`
			NotFound int `json:"not_found" yaml:"not_found"`
		}
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		totalUpdated += out.Updated
		totalSkipped += out.Skipped
		totalNotFound += out.NotFound
	}

	fmt.Printf("\n%s%d updated · %d skipped · %d not found%s\n",
		cli.Dim, totalUpdated, totalSkipped, totalNotFound, cli.Reset)
	return nil
}

func init() {
	inboxListCmd.Flags().String("state", "unread", "Filter by state: unread|read|resolved|all")
	inboxListCmd.Flags().String("kind", "", "Filter by kind: waitpoint|escalation|failed_run|message|memory_consolidation|schedule_missed|schedule_circuit_breaker_tripped|webhook_fire_failed|automation_enqueue_failed|run_needs_human")
	inboxListCmd.Flags().Int("limit", 50, "Max rows to return (server caps at 500)")
	inboxListCmd.Flags().Int("offset", 0, "Skip this many rows (server-side offset pagination)")
	inboxListCmd.Flags().Bool("all", false, "Walk every page until the server reports has_more=false")
	inboxListCmd.Flags().String("cursor", "", "Resume after this cursor (printed after a page that has more; replaces --offset)")
	addInboxFilterFlags(inboxListCmd)
	addInboxFilterFlags(inboxCountsCmd)
	inboxCountsCmd.Flags().String("kind", "", "Only one kind")

	inboxResolveCmd.Flags().String("action", "", "Action recorded with resolution: approved|denied|retried|cancelled|acknowledged|dismissed")

	inboxBulkReadCmd.Flags().String("ids", "", "Comma-separated inbox item IDs")
	inboxBulkReadCmd.Flags().Bool("all-unread", false, "Apply to every currently-unread item (server cap: 500 per call)")
	inboxBulkResolveCmd.Flags().String("ids", "", "Comma-separated inbox item IDs")
	inboxBulkResolveCmd.Flags().Bool("all-unread", false, "Apply to every currently-unread item (server cap: 500 per call)")
	inboxBulkResolveCmd.Flags().String("action", "", "Action recorded with each resolution: approved|denied|retried|cancelled|acknowledged|dismissed")

	inboxBulkCmd.AddCommand(inboxBulkReadCmd)
	inboxBulkCmd.AddCommand(inboxBulkResolveCmd)

	inboxCmd.AddCommand(inboxListCmd)
	inboxCmd.AddCommand(inboxReadCmd)
	inboxCmd.AddCommand(inboxUnreadCmd)
	inboxCmd.AddCommand(inboxGetCmd)
	inboxCmd.AddCommand(inboxResolveCmd)
	inboxActCmd.Flags().String("input", "", "the answer to deliver to the agent (required for answer)")
	inboxCmd.AddCommand(inboxActCmd)
	inboxCmd.AddCommand(inboxArchiveCmd)
	inboxCmd.AddCommand(inboxCountCmd)
	inboxCmd.AddCommand(inboxCountsCmd)
	inboxCmd.AddCommand(inboxBulkCmd)
}

// printPendingNetworkRequests lists the sites agents asked for that the
// caller can approve, as the web Inbox does. Best effort: the inbox list
// does not fail when this list cannot be read.
func printPendingNetworkRequests(client *cli.Client) {
	resp, err := client.Get("/api/v1/network-requests")
	if err != nil {
		return
	}
	if cli.CheckError(resp) != nil {
		return
	}
	var rows []networkRequestRow
	if cli.ReadJSON(resp, &rows) != nil {
		return
	}
	var pending []networkRequestRow
	for _, r := range rows {
		if r.CanApprove && r.State == "pending_approval" {
			pending = append(pending, r)
		}
	}
	if len(pending) == 0 {
		return
	}
	fmt.Printf("\n%sSites waiting for your approval (%d):%s\n", cli.Bold, len(pending), cli.Reset)
	for _, r := range pending {
		who := r.AgentName
		if who == "" {
			who = "an agent"
		}
		fmt.Printf("  %s:%d  %s asked for it in %s · approve: crewship crew network approve %s %s\n",
			r.Host, r.Port, truncateString(who, 24), truncateString(r.CrewName, 24), r.CrewID, r.ID)
	}
}

// fourEyesNote says who may not approve the request and what is left to do.
func fourEyesNote(who string, noRequester, nobodyAnswers bool) string {
	switch {
	case noRequester:
		return "nobody can approve it: it is not recorded who asked. Reject it and let the agent ask again. " +
			"If a schedule, a webhook or an automation started the run, save it again first"
	case nobodyAnswers:
		return "nobody can approve it: nobody answered for " + who + " when it asked. An Owner or Admin can run " +
			"'crewship agent approval-owner set'. Then reject this request and let the agent ask again"
	}
	return "whoever started the run, set up what started it or answers for " + who +
		" cannot approve it, only reject it: someone else has to approve"
}
