package manifest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/composio"
)

// Planning for notification channels, their agent grants, and the Composio
// key.
//
// The rule that shapes all of it: a secret is only ever read from the run's
// CredentialSource, never from the manifest. That means a channel can be
// UNPLANNABLE — the file declares it, but this run has no value for it — and
// the honest response is to skip it and say so. Creating it anyway would put
// an enabled row in the workspace that looks configured and delivers nowhere,
// which is worse than an absent one because nobody goes looking for it.

// planNotifications appends the workspace's channel, grant and Composio items.
func (pb *planBuilder) planNotifications(ctx context.Context, ws *WorkspaceDocument) error {
	if ws.Spec.Composio != nil && ws.Spec.Composio.APIKeyFromEnv != "" {
		pb.planComposioKey(ws.Spec.Composio.APIKeyFromEnv)
	}

	if len(ws.Spec.NotificationChannels) == 0 {
		return nil
	}

	remote, err := pb.client.ListNotificationChannels(ctx)
	if err != nil {
		// A workspace that has never had a channel can 404 or answer with an
		// empty body depending on how the route is wired; neither is a reason
		// to abort a plan that is mostly about crews and agents.
		//
		// Anything else IS. This used to swallow every error and carry on with
		// remote = nil, so a 500, a timeout or an expired token read as "no
		// channels exist" — and every declared channel planned as a create.
		// Re-running apply during a blip duplicated the workspace's Slack,
		// Discord and webhook channels, and channels have no slug to
		// reconcile them by afterwards. A plan that cannot tell "there are
		// none" from "I could not look" is not one to act on.
		if !isNotFound(err) {
			return fmt.Errorf("list notification channels: %w", err)
		}
		remote = nil
	}

	for i := range ws.Spec.NotificationChannels {
		pb.planNotificationChannel(&ws.Spec.NotificationChannels[i], remote)
	}
	return nil
}

// isNotFound reports whether err is a 404 from the API.
//
// The distinction it draws is the whole point of the callers that use it: a
// route answering "there is nothing here" is information, and a route
// answering 500, 401 or nothing at all is the absence of information. Treating
// the second as the first is how a planner decides to create things that
// already exist.
func isNotFound(err error) bool {
	var apiErr *cli.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

// planComposioKey sets the workspace's Composio project key.
func (pb *planBuilder) planComposioKey(envVar string) {
	value, ok := pb.opts.Secrets.ValueFor(envVar)
	if !ok {
		pb.plan.Warnings = append(pb.plan.Warnings, fmt.Sprintf(
			"composio: %s is not set, so the API key was left alone — pass --from-env or --secrets-file to configure managed tools",
			envVar))
		return
	}
	pb.appendItem(ActionUpdate, "composio", "api-key (from "+envVar+")",
		func(ctx context.Context, c *Client, _ Options) error {
			return c.SetComposioAPIKey(ctx, value)
		})
}

// planNotificationChannel plans one channel plus its agent grants.
func (pb *planBuilder) planNotificationChannel(ch *NotificationChannel, remote []NotifyChannelResponse) {
	// Look for the channel BEFORE asking whether its secret is available.
	//
	// The secret is only needed to CREATE one: matching uses type, provider
	// and to-address, all declared in the manifest, and the destination of an
	// existing channel is deliberately never patched. Checking for the secret
	// first meant a re-apply without --from-env returned here and never
	// reached the agent grants and preferences declared alongside the
	// channel — reporting "needs SLACK_WEBHOOK_URL", which reads as "the
	// channel was not created" rather than "your pairing was dropped".
	if existing := matchRemoteChannel(ch, remote); existing != nil {
		// Identity is (type, provider, destination) — the server has no slug
		// column for channels — so a match means "this channel is already
		// here". Only the parts a manifest owns are patched; the destination
		// is not, because re-sending a secret that already works is churn
		// with a blast radius.
		id := existing.ID
		patch := map[string]any{}
		if len(ch.Categories) > 0 && !sameStrings(ch.Categories, existing.Cats) {
			patch["categories"] = ch.Categories
		}
		if ch.Enabled != nil && *ch.Enabled != existing.Enabled {
			patch["enabled"] = *ch.Enabled
		}
		if len(patch) == 0 {
			pb.appendItem(ActionUnchanged, "notification_channel", ch.Slug, nil)
		} else {
			pb.appendItem(ActionUpdate, "notification_channel", ch.Slug,
				func(ctx context.Context, c *Client, _ Options) error {
					return c.PatchNotificationChannel(ctx, id, patch)
				})
		}
		pb.planChannelGrants(ch, func(context.Context, *Client) (string, error) { return id, nil })
		pb.planChannelPrefs(ch, func(context.Context, *Client) (string, error) { return id, nil })
		return
	}

	// Not there — so it has to be created, and creating needs the
	// destination. Reported rather than silently dropped: an operator who ran
	// without --from-env needs to know which variables would have been read,
	// and the plan is where they are looking.
	body, missing := pb.notificationBody(ch)
	if len(missing) > 0 {
		sort.Strings(missing)
		pb.plan.Skipped = append(pb.plan.Skipped, fmt.Sprintf(
			"notification channel %s (needs %s — pass --from-env or --secrets-file)",
			ch.Slug, strings.Join(missing, ", ")))
		return
	}

	// The id is only known at exec time, so the grants that follow read it
	// from this cell rather than from a value captured at plan time.
	created := new(string)
	pb.appendItem(ActionCreate, "notification_channel", ch.Slug,
		func(ctx context.Context, c *Client, _ Options) error {
			out, err := c.CreateNotificationChannel(ctx, body)
			if err != nil {
				return err
			}
			*created = out.ID
			return nil
		})
	channelID := func(context.Context, *Client) (string, error) {
		if *created == "" {
			return "", fmt.Errorf("channel %q was not created, so its grants cannot be applied", ch.Slug)
		}
		return *created, nil
	}
	pb.planChannelGrants(ch, channelID)
	pb.planChannelPrefs(ch, channelID)
}

// planChannelPrefs routes categories to this channel for the applying user.
//
// Its own item, like the grants: a channel that exists but delivers nothing is
// the failure mode this exists to prevent, and folding it into the create
// would hide which half went wrong.
func (pb *planBuilder) planChannelPrefs(ch *NotificationChannel, channelID func(context.Context, *Client) (string, error)) {
	if len(ch.DeliverToMe) == 0 {
		return
	}
	cats := append([]string(nil), ch.DeliverToMe...)
	pb.appendItem(ActionCreate, "notification_pref", ch.Slug+" → me",
		func(ctx context.Context, c *Client, _ Options) error {
			id, err := channelID(ctx, c)
			if err != nil {
				return err
			}
			return c.RouteCategoriesToChannel(ctx, id, cats)
		})
}

// planChannelGrants appends one item per agent allowed to post to the channel.
//
// Separate items on purpose: a pairing is gated on the CHANNEL's own authority
// and can be refused independently, so folding it into the create would make
// that refusal read as the channel having failed.
func (pb *planBuilder) planChannelGrants(ch *NotificationChannel, channelID func(context.Context, *Client) (string, error)) {
	for _, agentSlug := range ch.Agents {
		slug := agentSlug
		pb.appendItem(ActionCreate, "notification_grant", ch.Slug+":"+slug,
			func(ctx context.Context, c *Client, _ Options) error {
				id, err := channelID(ctx, c)
				if err != nil {
					return err
				}
				agentID, err := c.FindAgentIDBySlug(ctx, slug)
				if err != nil {
					return fmt.Errorf("grant %s to %s: %w", ch.Slug, slug, err)
				}
				return c.AllowAgentOnChannel(ctx, id, agentID)
			})
	}
}

// notificationBody builds the create body, reading every secret from the run's
// source. The second return names the environment variables that had no value,
// which is what makes the channel unplannable.
func (pb *planBuilder) notificationBody(ch *NotificationChannel) (map[string]any, []string) {
	body := map[string]any{}
	var missing []string

	switch ch.Type {
	case "email":
		body["type"] = "email"
		body["to"] = ch.To
	case "webhook":
		body["type"] = "webhook"
		url, ok := pb.opts.Secrets.ValueFor(ch.URLFromEnv)
		if !ok {
			missing = append(missing, ch.URLFromEnv)
		}
		body["url"] = url
	case "chat":
		// "shoutrrr" is the value the server stores for every chat and push
		// destination — the delivery library's own name, which predates the
		// provider catalogue. The manifest says "chat"; the wire says this.
		body["type"] = "shoutrrr"
		body["provider"] = ch.Provider
		fields := map[string]string{}
		for field, envVar := range ch.FieldsFromEnv {
			v, ok := pb.opts.Secrets.ValueFor(envVar)
			if !ok {
				missing = append(missing, envVar)
				continue
			}
			fields[field] = v
		}
		body["fields"] = fields
	}

	if len(ch.Categories) > 0 {
		body["categories"] = ch.Categories
	}
	if ch.MinPriority != "" && ch.MinPriority != "low" {
		body["min_priority"] = ch.MinPriority
	}
	return body, missing
}

// matchRemoteChannel finds the existing row this declaration refers to.
//
// Channels have no slug server-side, so identity is what a person would use:
// the transport plus where it points. For chat that is (type, provider) —
// the delivery URL is never returned by the list endpoint, so it cannot take
// part, which is why two Discord channels in one workspace are not
// distinguishable from a manifest today. That limit is deliberate rather than
// hidden: a second one is a second slug the server cannot tell apart, and
// guessing would be worse than declining to.
func matchRemoteChannel(ch *NotificationChannel, remote []NotifyChannelResponse) *NotifyChannelResponse {
	for i := range remote {
		r := &remote[i]
		if r.Scope == "user" {
			continue // personal channels belong to their owner, not the manifest
		}
		switch ch.Type {
		case "email":
			if r.Type == "email" && r.To == ch.To {
				return r
			}
		case "webhook":
			// The URL is a secret the manifest does not hold, so a webhook is
			// matched on transport alone. One declared webhook per workspace.
			if r.Type == "webhook" {
				return r
			}
		case "chat":
			if r.Type == "shoutrrr" && r.Provider == ch.Provider {
				return r
			}
		}
	}
	return nil
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// planComposioGrants appends one item per toolkit an agent is granted.
//
// A grant for a toolkit nobody has connected is legitimate and must not fail
// the apply: the account behind it is a per-user OAuth handshake no manifest
// can perform, and the grant takes effect the moment someone connects. The
// refusal is downgraded to a warning so a demo manifest lands cleanly on an
// instance where the browser step has not happened yet.
//
// A bind replaces the agent's whole set, so all of an agent's grants go in one
// request together with what it already has: apply adds and changes, it never
// takes an app away. agentID is empty for an agent this plan creates.
func (pb *planBuilder) planComposioGrants(ctx context.Context, agentID, agentSlug string, grants []ComposioToolkitGrant) error {
	if len(grants) == 0 {
		return nil
	}
	var existing []ComposioBinding
	if agentID != "" {
		var err error
		if existing, err = pb.client.ListAgentToolkits(ctx, agentID); err != nil {
			return fmt.Errorf("read the composio apps agent %q already has: %w", agentSlug, err)
		}
	}
	skip := func(toolkit, why string) {
		pb.plan.Skipped = append(pb.plan.Skipped, fmt.Sprintf("composio grant %s → %s (%s)", agentSlug, toolkit, why))
	}

	users := map[string]bool{}
	for _, b := range existing {
		if b.UserID != "" {
			users[b.UserID] = true
		}
	}
	for _, g := range grants {
		if g.UserID != "" {
			users[g.UserID] = true
		}
	}

	var changed []ComposioApp
	userID := ""
	seen := map[string]bool{}
	for _, g := range grants {
		app := ComposioApp{Toolkit: strings.ToLower(strings.TrimSpace(g.Toolkit)), Mode: g.Mode}
		if app.Mode == "" {
			app.Mode = "read"
		}
		if app.Mode == "custom" {
			app.Tools = g.Tools
		}
		if seen[app.Toolkit] {
			skip(app.Toolkit, "declared more than once — the first one counts")
			continue
		}
		seen[app.Toolkit] = true
		satisfied := composioGrantSatisfied(existing, app)
		switch {
		case len(users) > 1 && (!satisfied || g.UserID != ""):
			// An agent acts as one Composio user; choosing one here would move
			// its other apps to somebody else's accounts.
			skip(app.Toolkit, "the agent's grants name different user_ids — an agent acts as one Composio user")
		case satisfied:
			// Re-binding a grant that already matches is churn: the plan would
			// never settle, and "apply until it says nothing changed" is the
			// whole contract.
			pb.appendItem(ActionUnchanged, "composio_grant", agentSlug+":"+app.Toolkit, nil)
		case g.UserID == "":
			// Decided HERE, not by trying. The bind endpoint requires a user_id,
			// so a grant without one cannot succeed — planning a create for it
			// meant the server refused, the refusal was downgraded to a warning
			// nobody saw (Exec-time warnings land on Apply's internal plan, not
			// the printed one), and the run reported "1 created" for a grant
			// that never existed. Every apply, forever.
			skip(app.Toolkit, "no user_id — connect an account in Integrations → Tools, then set user_id on the grant")
		default:
			userID = g.UserID
			changed = append(changed, app)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if _, err := composioAppSet(existing, changed, userID); err != nil {
		for _, app := range changed {
			skip(app.Toolkit, err.Error())
		}
		return nil
	}

	// One request for the whole set, sent by whichever item runs first.
	var (
		sent bool
		res  error
	)
	bind := func(ctx context.Context, c *Client, _ Options) error {
		if sent {
			return res
		}
		sent = true
		res = pb.bindComposioApps(ctx, c, agentID, agentSlug, userID, existing, changed)
		return res
	}
	for _, app := range changed {
		pb.appendItem(ActionCreate, "composio_grant", agentSlug+":"+app.Toolkit, bind)
	}
	return nil
}

// bindComposioApps sends the planned change for an agent that still holds what
// the plan was made from.
func (pb *planBuilder) bindComposioApps(ctx context.Context, c *Client, agentID, agentSlug, userID string, planned []ComposioBinding, changed []ComposioApp) error {
	if agentID == "" {
		var err error
		if agentID, err = c.FindAgentIDBySlug(ctx, agentSlug); err != nil {
			return fmt.Errorf("composio grant for %s: %w", agentSlug, err)
		}
	}
	// The server compares again as it writes. This read also covers an older
	// server, which would take the request without comparing.
	now, err := c.ListAgentToolkits(ctx, agentID)
	if err != nil {
		return fmt.Errorf("read the composio apps agent %q already has: %w", agentSlug, err)
	}
	if !sameComposioBindings(planned, now) {
		return fmt.Errorf("composio grant for %s: %w", agentSlug, errComposioChangedElsewhere)
	}
	apps, err := composioAppSet(planned, changed, userID)
	if err != nil {
		return fmt.Errorf("composio grant for %s: %w", agentSlug, err)
	}
	if err := c.BindAgentApps(ctx, agentID, userID, apps, planned); err != nil {
		if composioNeedsAccount(err) {
			pb.plan.Warnings = append(pb.plan.Warnings, fmt.Sprintf(
				"composio: %s is not granted its apps yet — no connected account to act as. Connect one in Integrations → Tools, then set user_id on the grant and re-apply.",
				agentSlug))
			return nil
		}
		return fmt.Errorf("composio grant for %s: %w", agentSlug, err)
	}
	return nil
}

func sameComposioBindings(a, b []ComposioBinding) bool {
	if len(a) != len(b) {
		return false
	}
	held := map[ComposioBinding]bool{}
	for _, x := range a {
		held[x] = true
	}
	for _, x := range b {
		if !held[x] {
			return false
		}
		delete(held, x)
	}
	return true
}

// composioAppSet is what the agent already has plus the changed apps, which win
// over an existing grant of the same app. It fails when an existing grant could
// not be repeated as it is.
func composioAppSet(existing []ComposioBinding, changed []ComposioApp, userID string) ([]ComposioApp, error) {
	replaced := map[string]bool{}
	for _, app := range changed {
		replaced[app.Toolkit] = true
	}
	var out []ComposioApp
	for _, b := range existing {
		if b.UserID != userID {
			return nil, fmt.Errorf("the agent already acts as another Composio user")
		}
		if replaced[b.Toolkit] {
			continue
		}
		// An unnamed app or an unknown scope: the server would drop the one and
		// read the other as full access.
		if b.Toolkit == "" || b.Mode == "" {
			return nil, fmt.Errorf("the agent has an older grant that cannot be carried over — save its access once in Integrations → Tools")
		}
		out = append(out, ComposioApp{Toolkit: b.Toolkit, Mode: b.Mode})
	}
	return append(out, changed...), nil
}

// composioGrantSatisfied reports whether the agent already holds this grant at
// this scope. Mode is compared too: widening read to full is a real change. A
// declared tool list counts as held only when the server can say so; until then
// it is sent on every apply, because a list taken for the same by mistake would
// leave the agent with the tools of the old one.
func composioGrantSatisfied(existing []ComposioBinding, app ComposioApp) bool {
	for _, b := range existing {
		if b.Toolkit == app.Toolkit && b.Mode == app.Mode {
			return app.Mode != "custom" || len(app.Tools) == 0 || b.ToolsHash == composio.ToolsHash(app.Tools)
		}
	}
	return false
}

// composioNeedsAccount reports whether the refusal was "nothing is connected
// yet" rather than a real failure. Matched on the message because the endpoint
// answers 400 for both, and a manifest that cannot tell them apart would
// either mask genuine errors or fail every fresh instance.
func composioNeedsAccount(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no connected account") ||
		strings.Contains(msg, "not connected") ||
		strings.Contains(msg, "connect an account") ||
		// "user_id is required" is the same condition wearing a different
		// message: the user id IS the connected account's identity, so a
		// manifest that omits it is describing a grant that cannot be made
		// until somebody connects one. A portable file cannot carry an
		// instance-specific id, so this must not fail the apply.
		strings.Contains(msg, "user_id is required")
}
