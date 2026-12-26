package main

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// notifyChannelCmd groups outbound notification-channel operations
// (issue #850, extended by #1412). A channel is a delivery target — an
// e-mail address, a signed webhook, or a chat/push destination (Discord,
// Slack, Telegram, ntfy, …) — either workspace-wide (admin-managed) or personal
// (a member's own). Workspace channels feed the legacy run-terminal
// broadcast (events) AND the #1412 category x channel preference matrix;
// personal channels are usable only in their owner's own matrix (see
// `crewship notify prefs`).
//
// Workspace-channel writes require ADMIN/OWNER; a personal channel
// (--personal) is self-service for any role (enforced server-side).
var notifyChannelCmd = &cobra.Command{
	Use:     "notifychannel",
	Aliases: []string{"notify-channel"},
	Short:   "Manage outbound notification channels (email, webhook, chat and push)",
	Long: `Create, list, delete, and test outbound notification channels.

Three delivery mechanisms:
  - email:   sends via the instance mailer (must be configured)
  - webhook: POSTs a JSON payload signed with X-Crewship-Signature
             (HMAC-SHA256 of the body, "sha256=<hex>")
  - chat:    Discord, Slack, Telegram, ntfy, Gotify, Pushover, Mattermost,
             Matrix, Teams, Google Chat, Opsgenie. Pick one with --provider
             and fill in its fields with --field key=value.

A channel is either WORKSPACE-scoped (admin-managed, feeds both the legacy
run-terminal broadcast and the #1412 preference matrix for every member the
admin allowlists) or PERSONAL (--personal; a member's own channel, usable
only in their own preference matrix — see 'crewship notify prefs').

Examples:
  crewship notifychannel add --type webhook --url https://hooks.example.com/crewship
  crewship notifychannel add --type email --to ops@example.com
  crewship notifychannel add --type chat --provider slack \
      --field webhook_url=https://hooks.slack.com/services/T0/B0/XXX --personal
  crewship notifychannel list
  crewship notifychannel providers
  crewship notifychannel providers --provider telegram
  crewship notifychannel test-draft --type chat --provider ntfy --field topic=my-alerts
  crewship notifychannel deliveries --status failed
  crewship notifychannel test nch_abc123
  crewship notifychannel rm nch_abc123 --yes`,
}

// notifyChannelCreateResult is `notifychannel add`'s machine payload: the row
// plus the shown-once secret. Named rather than anonymous so the json/yaml key
// parity guard can cover it.
type notifyChannelCreateResult struct {
	NotifyChannelRow `json:",inline" yaml:",inline"`
	Secret           string `json:"secret,omitempty" yaml:"secret,omitempty"`
}

// NotifyChannelRow mirrors the rendered/JSON columns.
type NotifyChannelRow struct {
	ID          string   `json:"id" yaml:"id"`
	Type        string   `json:"type" yaml:"type"`
	Provider    string   `json:"provider,omitempty" yaml:"provider,omitempty"`
	URL         string   `json:"url,omitempty" yaml:"url,omitempty"`
	To          string   `json:"to,omitempty" yaml:"to,omitempty"`
	Events      []string `json:"events,omitempty" yaml:"events,omitempty"`
	Enabled     bool     `json:"enabled" yaml:"enabled"`
	CreatedBy   string   `json:"created_by,omitempty" yaml:"created_by,omitempty"`
	CreatedAt   string   `json:"created_at,omitempty" yaml:"created_at,omitempty"`
	Scope       string   `json:"scope,omitempty" yaml:"scope,omitempty"`
	OwnerUserID string   `json:"owner_user_id,omitempty" yaml:"owner_user_id,omitempty"`
	Categories  []string `json:"categories,omitempty" yaml:"categories,omitempty"`
	MinPriority string   `json:"min_priority,omitempty" yaml:"min_priority,omitempty"`
}

var notifyChannelListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the workspace's notification channels",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get("/api/v1/notification-channels")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body struct {
			Channels []NotifyChannelRow `json:"channels" yaml:"channels"`
		}
		if err := readListJSON(resp, &body, "channels"); err != nil {
			return err
		}
		f := newFormatter()
		headers := []string{"ID", "TYPE", "SCOPE", "TARGET", "CATEGORIES", "ENABLED", "CREATED"}
		rows := make([][]string, 0, len(body.Channels))
		for _, c := range body.Channels {
			target := c.URL
			switch c.Type {
			case "email":
				target = c.To
			case "shoutrrr":
				target = c.Provider // the service url itself is never returned by List
			}
			scope := c.Scope
			if scope == "" {
				scope = "workspace"
			}
			cats := "all"
			if len(c.Categories) > 0 {
				cats = strings.Join(c.Categories, ",")
			}
			rows = append(rows, []string{
				f.ShortID(c.ID, truncateString(c.ID, 24)),
				c.Type,
				scope,
				truncateString(target, 32),
				truncateString(cats, 24),
				fmt.Sprintf("%v", c.Enabled),
				c.CreatedAt,
			})
		}
		return f.Auto(body.Channels, headers, rows)
	},
}

var notifyChannelAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add an email, webhook, or chat/push notification channel",
	Long: `Add a notification channel.

  --type webhook            requires --url (signed JSON POST)
  --type email              requires --to
  --type chat               requires --provider and one --field per form input

Run 'crewship notifychannel providers' to see every provider and the fields
it needs, then pass them as --field key=value:

  crewship notifychannel add --type chat --provider discord \
      --field webhook_url=https://discord.com/api/webhooks/123/abc

Advanced: --url still accepts a pre-composed delivery URL instead of --field,
for scripting and for restoring a channel from a backup.

By default a channel is WORKSPACE-scoped (admin-managed, requires ADMIN/OWNER).
Pass --personal to add your OWN channel instead — any member may add a personal
channel; it is only usable in YOUR preference matrix (see 'crewship notify prefs').

--categories restricts a WORKSPACE channel to a subset of the notification
categories. Omit for "every category".

` + categoryHelp(),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		typ, _ := cmd.Flags().GetString("type")
		urlFlag, _ := cmd.Flags().GetString("url")
		to, _ := cmd.Flags().GetString("to")
		secret, _ := cmd.Flags().GetString("secret")
		events, _ := cmd.Flags().GetStringSlice("events")
		provider, _ := cmd.Flags().GetString("provider")
		personal, _ := cmd.Flags().GetBool("personal")
		categories, _ := cmd.Flags().GetStringSlice("categories")
		minPriority, _ := cmd.Flags().GetString("min-priority")
		fieldFlags, _ := cmd.Flags().GetStringArray("field")
		switch typ {
		case "webhook":
			if urlFlag == "" {
				return fmt.Errorf("--url is required for a webhook channel")
			}
		case "email":
			if to == "" {
				return fmt.Errorf("--to is required for an email channel")
			}
		case "chat", "shoutrrr":
			// "shoutrrr" is the library's name and leaked into the CLI as a
			// flag VALUE, which makes it API surface — it keeps working as a
			// hidden alias so existing scripts don't break, but "chat" is
			// what we document.
			typ = "shoutrrr"
			if provider == "" {
				return fmt.Errorf("--provider is required for a chat channel " +
					"(run 'crewship notifychannel providers' to list them)")
			}
			if len(fieldFlags) == 0 && urlFlag == "" {
				return fmt.Errorf("give the provider's fields with --field key=value "+
					"(run 'crewship notifychannel providers --provider %s' to see which), "+
					"or pass a pre-composed --url", provider)
			}
		default:
			return fmt.Errorf("--type must be 'email', 'webhook', or 'chat'")
		}

		fields, err := parseFieldFlags(fieldFlags)
		if err != nil {
			return err
		}

		client := newAPIClient()
		resp, err := client.Post("/api/v1/notification-channels", map[string]any{
			"type": typ, "url": urlFlag, "to": to, "secret": secret, "events": events,
			"provider": provider, "shoutrrr_url": urlFlag, "fields": fields, "personal": personal,
			"categories": categories, "min_priority": minPriority,
		})
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var created notifyChannelCreateResult
		if err := cli.ReadJSON(resp, &created); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(created, func() {
			cli.PrintSuccess(fmt.Sprintf("Notification channel created: %s (%s)", created.ID, created.Type))
			if created.Scope == "user" {
				fmt.Println("Scope: personal (only usable in your own preference matrix)")
			}
			if len(created.Events) > 0 {
				fmt.Printf("Notifies on: %s\n", strings.Join(created.Events, ", "))
			}
			if created.Secret != "" {
				switch created.Type {
				case "shoutrrr":
					fmt.Printf("\nService URL (shown once — store it now):\n  %s\n", created.Secret)
				default:
					fmt.Printf("\nWebhook signing secret (shown once — store it now):\n  %s\n", created.Secret)
					fmt.Println("\nVerify inbound requests: X-Crewship-Signature = \"sha256=\" + HMAC_SHA256(body, secret)")
				}
			}
		})
	},
}

var notifyChannelUpdateCmd = &cobra.Command{
	Use:   "update <id>",
	Short: "Change a channel's enabled state, category allowlist, priority floor or events",
	Long: `Update a notification channel in place. Only the flags you pass are sent;
everything else on the channel is left untouched.

  crewship notifychannel update nch_abc123 --enabled=false
  crewship notifychannel update nch_abc123 --min-priority high
  crewship notifychannel update nch_abc123 --categories chat.replies,security.alerts
  crewship notifychannel update nch_abc123 --categories ""     # back to every category
  crewship notifychannel update nch_abc123 --events failed,completed

Workspace channels need ADMIN/OWNER; a personal channel can be updated by its
owner (enforced server-side).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		fl := cmd.Flags()
		body := map[string]any{}
		if fl.Changed("enabled") {
			v, _ := fl.GetBool("enabled")
			body["enabled"] = v
		}
		if fl.Changed("categories") {
			v, _ := fl.GetStringSlice("categories")
			if v == nil {
				v = []string{}
			}
			body["categories"] = v
		}
		if fl.Changed("min-priority") {
			v, _ := fl.GetString("min-priority")
			body["min_priority"] = v
		}
		if fl.Changed("events") {
			v, _ := fl.GetStringSlice("events")
			if v == nil {
				v = []string{}
			}
			body["events"] = v
		}
		if len(body) == 0 {
			return fmt.Errorf("nothing to update: pass at least one of --enabled, --categories, --min-priority, --events")
		}
		id := args[0]
		segment, err := guestCLIPathSegment(id)
		if err != nil {
			return err
		}
		resp, err := newAPIClient().Patch("/api/v1/notification-channels/"+segment, body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		resp.Body.Close()
		cli.PrintSuccess(fmt.Sprintf("Notification channel updated: %s", id))
		return nil
	},
}

var notifyChannelTestCmd = &cobra.Command{
	Use:   "test <id>",
	Short: "Send a synthetic test notification to one channel",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		id := args[0]
		client := newAPIClient()
		resp, err := client.Post("/api/v1/notification-channels/"+url.PathEscape(id)+"/test", nil)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("Test notification sent to %s", id))
		return nil
	},
}

var notifyChannelRmCmd = &cobra.Command{
	Use:     "rm <id>",
	Aliases: []string{"delete", "remove"},
	Short:   "Delete a notification channel",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		id := args[0]
		if err := confirmAction(cmd, fmt.Sprintf("Delete notification channel %s?", id)); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Delete("/api/v1/notification-channels/" + url.PathEscape(id))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("Notification channel deleted: %s", id))
		return nil
	},
}

// notifyChannelProvidersEnableCmd / …DisableCmd flip the instance-wide
// allowlist. The API for this shipped without a CLI, while the guide already
// told operators to disable a provider with `notifychannel providers` — which
// only ever listed. Every /api/v1 route gets a command; this is that route's.
//
// The gate is a CREATE-time check, not a kill switch: disabling a provider
// stops new channels being made on it and leaves existing ones delivering. The
// output says so, because "disabled" reads like "switched off" and an operator
// who believed that would think alerts had stopped when they had not.
func notifyProviderToggle(enabled bool) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		provider := strings.TrimSpace(args[0])
		client := newAPIClient()
		resp, err := client.Patch("/api/v1/notification-providers/"+url.PathEscape(provider),
			map[string]any{"enabled": enabled})
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body struct {
			Provider string `json:"provider" yaml:"provider"`
			Enabled  bool   `json:"enabled" yaml:"enabled"`
		}
		if err := cli.ReadJSON(resp, &body); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(body, func() {
			if body.Enabled {
				fmt.Printf("%s enabled — new channels may be created on it.\n", body.Provider)
				return
			}
			fmt.Printf("%s disabled — new channels on it are refused.\n", body.Provider)
			fmt.Println("Nothing more leaves through this provider — existing channels included.")
		})
	}
}

var notifyChannelProvidersEnableCmd = &cobra.Command{
	Use:   "enable <provider>",
	Short: "Allow delivery through a provider again (ADMIN+)",
	Args:  cobra.ExactArgs(1),
	RunE:  notifyProviderToggle(true),
}

var notifyChannelProvidersDisableCmd = &cobra.Command{
	Use:   "disable <provider>",
	Short: "Stop all delivery through a provider (ADMIN+)",
	Long: `Disable a provider instance-wide.

This is the kill switch. Nothing more leaves through the provider — every
channel already using it stops delivering, and new ones are refused. It is the
switch to reach for when something is going somewhere it should not.

Delivery fails closed while disabled: a send returns an error naming the
provider rather than silently dropping the message.`,
	Args: cobra.ExactArgs(1),
	RunE: notifyProviderToggle(false),
}

// notifyChannelProvidersCmd lists the chat/push providers this instance
// supports, the form fields each needs, and whether it is admin-enabled.
var notifyChannelProvidersCmd = &cobra.Command{
	Use:   "providers",
	Short: "List chat/push providers and the fields each one needs",
	Long: `List every provider this instance supports and whether it is enabled.

Pass --provider <name> to print that provider's form: which fields it needs,
what each one is, and where to find the value. Those field keys are what
'notifychannel add --field key=value' expects.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get("/api/v1/notification-providers")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body struct {
			Providers []notifyProviderRow `json:"providers" yaml:"providers"`
		}
		if err := readListJSON(resp, &body, "providers"); err != nil {
			return err
		}
		f := newFormatter()

		// Detail view: one provider's form, so a user can fill it in without
		// leaving the terminal or guessing field names.
		if want, _ := cmd.Flags().GetString("provider"); want != "" {
			for _, p := range body.Providers {
				if !strings.EqualFold(p.Provider, want) {
					continue
				}
				return f.AutoHuman(p, func() {
					fmt.Printf("%s — %s\n", p.Label, p.Blurb)
					if p.Category != "" {
						fmt.Printf("category: %s\n", p.Category)
					}
					if !p.Enabled {
						fmt.Println("(disabled on this instance)")
					}
					fmt.Println()
					for _, fl := range p.Fields {
						req := "optional"
						if fl.Required {
							req = "required"
						}
						fmt.Printf("  --field %s=…  (%s)\n", fl.Key, req)
						fmt.Printf("      %s\n", fl.Label)
						if fl.Help != "" {
							fmt.Printf("      %s\n", fl.Help)
						}
						if fl.HelpURL != "" {
							fmt.Printf("      %s\n", fl.HelpURL)
						}
						fmt.Println()
					}
				})
			}
			return fmt.Errorf("unknown provider %q (run 'crewship notifychannel providers' to list them)", want)
		}

		headers := []string{"PROVIDER", "NAME", "CATEGORY", "ENABLED", "FIELDS"}
		rows := make([][]string, 0, len(body.Providers))
		for _, p := range body.Providers {
			keys := make([]string, 0, len(p.Fields))
			for _, fl := range p.Fields {
				if fl.Required {
					keys = append(keys, fl.Key)
				}
			}
			rows = append(rows, []string{
				p.Provider, p.Label, p.Category, fmt.Sprintf("%v", p.Enabled), strings.Join(keys, ", "),
			})
		}
		return f.Auto(body.Providers, headers, rows)
	},
}

// notifyProviderRow mirrors the providers-registry response, including each
// provider's form definition — the CLI renders the same questions as the UI
// rather than carrying its own copy of the provider list.
type notifyProviderRow struct {
	Provider string `json:"provider" yaml:"provider"`
	Label    string `json:"label" yaml:"label"`
	Blurb    string `json:"blurb" yaml:"blurb"`
	// Category is the catalog section: chat | push | incident. It is the one
	// piece of routing advice the list can give — Opsgenie pages an on-call
	// rota, Discord posts into a room — so it is a column, not a footnote.
	Category string `json:"category" yaml:"category"`
	Enabled  bool   `json:"enabled" yaml:"enabled"`
	Fields   []struct {
		Key      string `json:"key" yaml:"key"`
		Label    string `json:"label" yaml:"label"`
		Required bool   `json:"required" yaml:"required"`
		Help     string `json:"help" yaml:"help"`
		HelpURL  string `json:"help_url" yaml:"help_url"`
	} `json:"fields" yaml:"fields"`
}

// parseFieldFlags turns repeated --field key=value flags into a map.
func parseFieldFlags(flags []string) (map[string]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(flags))
	for _, raw := range flags {
		// SplitN so a value containing '=' (a URL with a query string, which
		// Google Chat webhooks always have) survives intact.
		parts := strings.SplitN(raw, "=", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
			return nil, fmt.Errorf("--field must be key=value, got %q", raw)
		}
		out[strings.TrimSpace(parts[0])] = parts[1]
	}
	return out, nil
}

var notifyChannelTestDraftCmd = &cobra.Command{
	Use:   "test-draft",
	Short: "Send a test notification without saving a channel",
	Long: `Verify a provider's settings BEFORE creating the channel.

Takes the same --type/--provider/--field flags as 'add', sends one test
notification, and stores nothing. Use it to confirm a"Channel type: email | webhook | chat (required)"URL or token
is right instead of saving a channel and finding out later.

  crewship notifychannel test-draft --type chat --provider"Provider name for --type chat (see 'notifychannel providers')"\
      --field webhook_url=https://discord.com/api/webhooks/123/abc`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		typ, _ := cmd.Flags().GetString("type")
		if typ == "chat" {
			typ = "shoutrrr"
		}
		provider, _ := cmd.Flags().GetString("provider")
		urlFlag, _ := cmd.Flags().GetString("url")
		to, _ := cmd.Flags().GetString("to")
		secret, _ := cmd.Flags().GetString("secret")
		fieldFlags, _ := cmd.Flags().GetStringArray("field")
		fields, err := parseFieldFlags(fieldFlags)
		if err != nil {
			return err
		}

		client := newAPIClient()
		resp, err := client.Post("/api/v1/notification-channels/test", map[string]any{
			"type": typ, "provider": provider, "fields": fields,
			"url": urlFlag, "shoutrrr_url": urlFlag, "to": to, "secret": secret,
		})
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(map[string]any{"ok": true}, func() {
			cli.PrintSuccess("Test notification sent — nothing was saved")
		})
	},
}

// notifyDeliveryRow is the delivery-log row this CLI decodes and renders.
//
// A named type rather than an anonymous struct inside the command, because
// the anonymous one silently dropped `title` — the API had always returned
// it, nothing failed to compile, and the one question the delivery log exists
// to answer had no answer short of a database shell. A named type is
// something a test can hold.
type notifyDeliveryRow struct {
	ID        string `json:"id" yaml:"id"`
	ChannelID string `json:"channel_id" yaml:"channel_id"`
	UserID    string `json:"user_id" yaml:"user_id"`
	Category  string `json:"category" yaml:"category"`
	// Title is the wording the recipient actually saw, message template
	// included — the log's whole point when someone asks why a notification
	// said something other than they expected.
	Title     string `json:"title" yaml:"title"`
	Status    string `json:"status" yaml:"status"`
	Error     string `json:"error" yaml:"error"`
	Attempts  int    `json:"attempts" yaml:"attempts"`
	CreatedAt string `json:"created_at" yaml:"created_at"`
}

// notifyDeliveryColumns is the rendered table's header, and
// notifyDeliveryCells the matching row. Kept adjacent so a column added to
// one without the other is visible in a single diff.
var notifyDeliveryColumns = []string{
	"ID", "CHANNEL", "USER", "CATEGORY", "TITLE", "STATUS", "ATTEMPTS", "CREATED",
}

func notifyDeliveryCells(f *cli.Formatter, d notifyDeliveryRow) []string {
	return []string{
		f.ShortID(d.ID, truncateString(d.ID, 20)), truncateString(d.ChannelID, 20), truncateString(d.UserID, 16),
		d.Category, truncateString(d.Title, 36), d.Status,
		fmt.Sprintf("%d", d.Attempts), d.CreatedAt,
	}
}

// notifyChannelDeliveriesCmd surfaces the delivery log — "why didn't my
// notification arrive?" Admin-only server-side (see NotifyDeliveriesHandler).
var notifyChannelDeliveriesCmd = &cobra.Command{
	Use:   "deliveries",
	Short: "Show the outbound notification delivery log (admin only)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		status, _ := cmd.Flags().GetString("status")
		channelID, _ := cmd.Flags().GetString("channel")
		category, _ := cmd.Flags().GetString("category")
		limit, _ := cmd.Flags().GetInt("limit")

		q := url.Values{}
		if status != "" {
			q.Set("status", status)
		}
		if channelID != "" {
			q.Set("channel_id", channelID)
		}
		if category != "" {
			q.Set("category", category)
		}
		if limit > 0 {
			q.Set("limit", fmt.Sprintf("%d", limit))
		}
		path := "/api/v1/notification-deliveries"
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}

		client := newAPIClient()
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body struct {
			Deliveries []notifyDeliveryRow `json:"deliveries" yaml:"deliveries"`
		}
		if err := readListJSON(resp, &body, "deliveries"); err != nil {
			return err
		}
		f := newFormatter()
		if limit <= 0 || limit > 500 {
			limit = 100
		}
		warnHistoryLimit(len(body.Deliveries), limit, 500)
		rows := make([][]string, 0, len(body.Deliveries))
		for _, d := range body.Deliveries {
			rows = append(rows, notifyDeliveryCells(f, d))
		}
		return f.Auto(body.Deliveries, notifyDeliveryColumns, rows)
	},
}

func init() {
	notifyChannelAddCmd.Flags().String("type", "", "Channel type: email | webhook | chat (required)")
	notifyChannelAddCmd.Flags().String("url", "", "Webhook URL, or a pre-composed delivery URL for --type chat (advanced)")
	notifyChannelAddCmd.Flags().String("to", "", "Destination email address (required for --type email)")
	notifyChannelAddCmd.Flags().String("secret", "", "Webhook signing secret (optional; auto-generated when blank)")
	notifyChannelAddCmd.Flags().StringSlice("events", nil, "Run outcomes to notify on: failed, completed, or all (default: failed) — legacy #850 path")
	notifyChannelAddCmd.Flags().String("provider", "", "Provider name for --type chat (see 'notifychannel providers')")
	notifyChannelAddCmd.Flags().Bool("personal", false, "Create a personal channel owned by you, instead of a workspace-wide one (any role)")
	notifyChannelAddCmd.Flags().StringSlice("categories", nil, "Admin category allowlist for a workspace channel (default: every category)")
	notifyChannelAddCmd.Flags().String("min-priority", "", "Priority floor: low | medium | high | urgent (default: low)")

	notifyChannelAddCmd.Flags().StringArray("field", nil,
		"Provider form field as key=value; repeatable (see 'notifychannel providers --provider <name>')")

	notifyChannelProvidersCmd.Flags().String("provider", "", "Show one provider's form fields instead of the list")

	notifyChannelTestDraftCmd.Flags().String("type", "", "Channel type: email | webhook | chat (required)")
	notifyChannelTestDraftCmd.Flags().String("provider", "", "Provider name (required for --type chat)")
	notifyChannelTestDraftCmd.Flags().StringArray("field", nil, "Provider form field as key=value; repeatable")
	notifyChannelTestDraftCmd.Flags().String("url", "", "Webhook URL, or a pre-composed delivery URL for --type chat")
	notifyChannelTestDraftCmd.Flags().String("to", "", "Destination email address (for --type email)")
	notifyChannelTestDraftCmd.Flags().String("secret", "", "Webhook signing secret (optional)")

	notifyChannelRmCmd.Flags().Bool("yes", false, "Skip confirmation prompt")

	notifyChannelDeliveriesCmd.Flags().String("status", "", "Filter: pending | sent | failed | dropped_pref | dropped_rate")
	notifyChannelDeliveriesCmd.Flags().String("channel", "", "Filter by channel id")
	notifyChannelDeliveriesCmd.Flags().String("category", "", "Filter by category")
	notifyChannelDeliveriesCmd.Flags().Int("limit", 0, "Max rows (default: server default, 100)")

	notifyChannelCmd.AddCommand(notifyChannelListCmd)
	notifyChannelCmd.AddCommand(notifyChannelAddCmd)
	notifyChannelUpdateCmd.Flags().Bool("enabled", false, "Enable (--enabled) or disable (--enabled=false) the channel")
	notifyChannelUpdateCmd.Flags().StringSlice("categories", nil, "Replace the admin category allowlist (empty string = every category)")
	notifyChannelUpdateCmd.Flags().String("min-priority", "", "Priority floor: low | medium | high | urgent")
	notifyChannelUpdateCmd.Flags().StringSlice("events", nil, "Replace subscribed run outcomes: failed, completed, or all — legacy #850 path")
	notifyChannelCmd.AddCommand(notifyChannelUpdateCmd)
	notifyChannelCmd.AddCommand(notifyChannelTestCmd)
	notifyChannelCmd.AddCommand(notifyChannelRmCmd)
	notifyChannelCmd.AddCommand(notifyChannelProvidersCmd)
	notifyChannelProvidersCmd.AddCommand(notifyChannelProvidersEnableCmd)
	notifyChannelProvidersCmd.AddCommand(notifyChannelProvidersDisableCmd)
	notifyChannelCmd.AddCommand(notifyChannelTestDraftCmd)

	notifyChannelAgentsAllowCmd.Flags().String("agent", "", "Agent id to allow (required)")
	notifyChannelAgentsDenyCmd.Flags().String("agent", "", "Agent id to revoke (required)")
	notifyChannelAgentsCmd.AddCommand(notifyChannelAgentsListCmd)
	notifyChannelAgentsCmd.AddCommand(notifyChannelAgentsAllowCmd)
	notifyChannelAgentsCmd.AddCommand(notifyChannelAgentsDenyCmd)
	notifyChannelCmd.AddCommand(notifyChannelAgentsCmd)
	notifyChannelCmd.AddCommand(notifyChannelDeliveriesCmd)
}

// notifyChannelAgentsCmd manages which agents may post to a channel on their
// own initiative. Default-deny: an agent has no channels until a human grants
// one, so this command is the only way an agent ever gets to speak on a
// team's Slack.
var notifyChannelAgentsCmd = &cobra.Command{
	Use:   "agents",
	Short: "Manage which agents may send to a notification channel",
	Long: `Agents can send notifications themselves, but only to channels a human
has explicitly paired them with — there is no default access.

  crewship notifychannel agents list <channel-id>
  crewship notifychannel agents allow <channel-id> --agent <agent-id>
  crewship notifychannel agents deny  <channel-id> --agent <agent-id>

Pairing takes the same authority as editing the channel: ADMIN/OWNER for a
workspace channel, ownership for a personal one.`,
}

type notifyChannelAgentRow struct {
	AgentID   string `json:"agent_id" yaml:"agent_id"`
	AgentName string `json:"agent_name,omitempty" yaml:"agent_name,omitempty"`
	AgentSlug string `json:"agent_slug,omitempty" yaml:"agent_slug,omitempty"`
	GrantedBy string `json:"granted_by,omitempty" yaml:"granted_by,omitempty"`
	CreatedAt string `json:"created_at,omitempty" yaml:"created_at,omitempty"`
}

var notifyChannelAgentsListCmd = &cobra.Command{
	Use:   "list <channel-id>",
	Short: "List the agents allowed to send to a channel",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get("/api/v1/notification-channels/" + url.PathEscape(args[0]) + "/agents")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var body struct {
			Agents []notifyChannelAgentRow `json:"agents" yaml:"agents"`
		}
		if err := readListJSON(resp, &body, "agents"); err != nil {
			return err
		}
		f := newFormatter()
		headers := []string{"AGENT", "NAME", "GRANTED BY", "SINCE"}
		rows := make([][]string, 0, len(body.Agents))
		for _, a := range body.Agents {
			name := a.AgentName
			if a.AgentSlug != "" {
				name = a.AgentSlug
			}
			rows = append(rows, []string{f.ShortID(a.AgentID, truncateString(a.AgentID, 24)), name, truncateString(a.GrantedBy, 24), a.CreatedAt})
		}
		return f.Auto(body.Agents, headers, rows)
	},
}

var notifyChannelAgentsAllowCmd = &cobra.Command{
	Use:   "allow <channel-id>",
	Short: "Allow an agent to send to this channel",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		agentID, _ := cmd.Flags().GetString("agent")
		if agentID == "" {
			return fmt.Errorf("--agent is required")
		}
		client := newAPIClient()
		resp, err := client.Post("/api/v1/notification-channels/"+url.PathEscape(args[0])+"/agents",
			map[string]any{"agent_id": agentID})
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(map[string]any{"channel_id": args[0], "agent_id": agentID, "allowed": true}, func() {
			cli.PrintSuccess(fmt.Sprintf("Agent %s may now send to channel %s", agentID, args[0]))
		})
	},
}

var notifyChannelAgentsDenyCmd = &cobra.Command{
	Use:   "deny <channel-id>",
	Short: "Revoke an agent's access to this channel",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		agentID, _ := cmd.Flags().GetString("agent")
		if agentID == "" {
			return fmt.Errorf("--agent is required")
		}
		client := newAPIClient()
		resp, err := client.Delete("/api/v1/notification-channels/" +
			url.PathEscape(args[0]) + "/agents/" + url.PathEscape(agentID))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(map[string]any{"channel_id": args[0], "agent_id": agentID, "allowed": false}, func() {
			cli.PrintSuccess(fmt.Sprintf("Agent %s can no longer send to channel %s", agentID, args[0]))
		})
	},
}
