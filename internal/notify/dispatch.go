package notify

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/egresspolicy"
	"github.com/crewship-ai/crewship/internal/httpsafe"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/scrubber"
	"github.com/crewship-ai/crewship/internal/webhook"
	"github.com/nicholas-fedor/shoutrrr/pkg/router"
	"github.com/nicholas-fedor/shoutrrr/pkg/types"
)

// Provider is the seam behind which the shoutrrr delivery mechanism sits
// (issue #1412) — a plain interface so tests can swap in a fake without
// touching the network, mirroring how webhookTransport lets tests swap the
// HTTP round-tripper. Production always uses shoutrrrProvider.
type Provider interface {
	// Send delivers message via the Apprise-style service url (e.g.
	// "slack://hook:TOKEN@webhook"). ctx governs cancellation only —
	// the underlying send is synchronous with no context parameter, so
	// Send runs it in a goroutine and races it against ctx.Done().
	//
	// params carries the fields a service renders NATIVELY rather than as
	// message text — "title" above all, which on a push service is the line
	// that appears on a lock screen. See shoutrrrMessage.
	Send(ctx context.Context, url, message string, params map[string]string) error
}

// shoutrrrProvider is the production Provider: github.com/nicholas-fedor/
// shoutrrr, a maintained fork of the Apprise-style notification library
// that powers Watchtower. Pure Go, MIT-licensed. One dependency buys
// Slack/Discord/Telegram (and, if the category/channel model widens later,
// every other shoutrrr-supported service) without hand-rolling a payload
// format per provider.
type shoutrrrProvider struct{}

// shoutrrrRouter locates a service for a delivery url. The package's own
// default router is unexported and its Send helper hardcodes an empty params
// map, so a title could never reach a service through it.
var shoutrrrRouter = router.ServiceRouter{Timeout: router.DefaultTimeout}

func (shoutrrrProvider) Send(ctx context.Context, rawURL, message string, params map[string]string) error {
	errCh := make(chan error, 1)
	go func() {
		// shoutrrr.Send is Locate + service.Send with an EMPTY params map,
		// so it can never carry a native title. Doing the same two steps
		// here is what makes params reachable at all.
		svc, err := shoutrrrRouter.Locate(rawURL)
		if err != nil {
			errCh <- fmt.Errorf("locating service for notification url: %w", err)
			return
		}
		p := types.Params(params)
		errCh <- svc.Send(message, &p)
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// provider is the package-level Provider — swappable for tests via
// SetProviderForTesting, exactly like webhookTransport.
var provider Provider = shoutrrrProvider{}

// SetProviderForTesting swaps the shoutrrr Provider so tests can assert on
// what would have been sent without making a real network call. Returns a
// restore func.
func SetProviderForTesting(p Provider) func() {
	prev := provider
	provider = p
	return func() { provider = prev }
}

// webhookTransport is the http.RoundTripper used for all outbound webhook
// deliveries. It defaults to an SSRF-safe transport whose DialContext
// re-resolves the host at connect time and refuses any private / loopback /
// link-local IP — the runtime defence against a channel URL that RESOLVES to
// RFC1918 / 169.254.169.254 (cloud metadata IMDS) even if it looked public at
// channel-create time (DNS-rebind / split-horizon SSRF). Before #1367 the
// dispatcher used a bare http.Client with NO SSRF guard at all.
//
// It is a package var (not a const) so the test binary can swap in a
// loopback-allowing transport — httptest servers bind 127.0.0.1, which
// SafeTransport blocks. Production code never reassigns it; see TestMain in
// this package for the test override.
var webhookTransport http.RoundTripper = httpsafe.SafeTransport()
var webhookTransportMu sync.RWMutex

// SetWebhookTransportForTesting swaps the webhook transport — normally the
// SSRF-safe SafeTransport, which blocks loopback — so tests in OTHER packages
// (e.g. the internal/api notify-channel handler test) can deliver to an
// httptest server on 127.0.0.1. Returns a restore func. Production never calls
// it; this package's own tests use the TestMain override instead.
func SetWebhookTransportForTesting(rt http.RoundTripper) func() {
	webhookTransportMu.Lock()
	prev := webhookTransport
	webhookTransport = rt
	webhookTransportMu.Unlock()
	return func() {
		webhookTransportMu.Lock()
		webhookTransport = prev
		webhookTransportMu.Unlock()
	}
}

// Event types. These mirror the run terminal states the dispatcher fires
// on and become the "event" field of the webhook payload.
const (
	EventRunCompleted = "run.completed"
	EventRunFailed    = "run.failed"
)

// outputPreviewCap bounds the (scrubbed) output snippet carried in a
// notification so a large run deliverable can't bloat an e-mail or
// webhook body.
const outputPreviewCap = 1024

// NotificationEvent is the terminal-run fact a Dispatcher fans out.
type NotificationEvent struct {
	Type        string // EventRunCompleted | EventRunFailed
	WorkspaceID string
	RunID       string
	RoutineSlug string
	Status      string
	// AuthorCrewID is the crew that authored the routine whose run fired
	// this event. It keys the crew egress allowlist (#1367): a webhook
	// delivery is gated on the SAME crews.network_mode/allowed_domains dial
	// the sidecar proxy enforces for that crew's agents, so a restricted
	// crew cannot exfiltrate through a notify channel a non-allowlisted host.
	// Empty = no crew scope (e.g. a manual `notifychannel test` send) → the
	// gate allows, the SSRF guard still applies.
	AuthorCrewID  string
	OutputPreview string // raw; scrubbed + capped by the dispatcher
	TriggeredBy   string

	// link opens the run in the app. Set for a run whose output is left out.
	link string
}

// webhookPayload is the JSON POSTed to a webhook channel and the bytes
// the HMAC signs.
type webhookPayload struct {
	Event         string `json:"event"`
	RunID         string `json:"run_id"`
	Routine       string `json:"routine"`
	Status        string `json:"status"`
	OutputPreview string `json:"output_preview,omitempty"`
	TriggeredBy   string `json:"triggered_by,omitempty"`
	URL           string `json:"url,omitempty"`
}

// ChannelLister is the slice of ChannelStore the dispatcher needs. An
// interface keeps the dispatcher testable without a DB.
type ChannelLister interface {
	ListEnabled(ctx context.Context, workspaceID string) ([]Channel, error)
}

// Dispatcher delivers NotificationEvents to a workspace's enabled
// channels. Delivery is best-effort: a failing channel is logged and
// retried, but never surfaces an error to the run that triggered it.
type Dispatcher struct {
	lister      ChannelLister
	mail        mailer.Mailer
	scrub       *scrubber.Scrubber
	db          *sql.DB // crew egress-policy source (#1367); nil = no crew gate
	logger      *slog.Logger
	maxAttempts int
	baseBackoff time.Duration

	// publicURL is where this instance is reachable from a browser. It is
	// the ONE place that knows it: producers build app-relative link paths
	// and delivery resolves them here, so no producing package has to learn
	// about reverse proxies, hostnames or schemes. Empty = links are
	// delivered relative, which is honest about not knowing rather than
	// guessing a host and emitting links that 404.
	publicURL string

	// providerGate answers "is this shoutrrr provider enabled on this
	// instance". It is the SAME toggle the channel-create path checks, read
	// on the way out as well — a switch labelled enable/disable has to mean
	// "nothing leaves through this provider", or it lies at exactly the
	// moment someone reaches for it to stop a leak. Enforcing it only at
	// create time left every channel made before the switch delivering.
	//
	// nil = no gate (embedded use, tests): previous behaviour, everything
	// delivers.
	providerGate func(ctx context.Context, provider string) (bool, error)

	// privateRun answers "is this run's content private to a person's chat".
	// nil = nobody can tell, so with a database the output is left out.
	privateRun func(ctx context.Context, workspaceID, runID string) (bool, error)
}

// SetPrivateRun wires the audience of a run into delivery. This package cannot
// ask internal/chataudience itself without an import cycle.
func (d *Dispatcher) SetPrivateRun(fn func(ctx context.Context, workspaceID, runID string) (bool, error)) {
	d.privateRun = fn
}

// SetProviderGate wires the instance-wide provider toggle into delivery.
func (d *Dispatcher) SetProviderGate(fn func(ctx context.Context, provider string) (bool, error)) {
	d.providerGate = fn
}

// checkProviderEnabled fails CLOSED. The gate exists to stop data leaving; if
// its state cannot be read, holding the message is the safe direction and the
// caller gets an error it can retry or surface, rather than a silent send.
func (d *Dispatcher) checkProviderEnabled(ctx context.Context, provider string) error {
	if d.providerGate == nil {
		return nil
	}
	enabled, err := d.providerGate(ctx, provider)
	if err != nil {
		return fmt.Errorf("notify: cannot determine whether provider %q is enabled: %w", provider, err)
	}
	if !enabled {
		return fmt.Errorf("notify: provider %q is disabled on this instance", provider)
	}
	return nil
}

// publicURLEnv names the browser-reachable base URL of this instance, e.g.
// "https://crewship.example.com". Deep links in notifications are resolved
// against it.
//
// It is read from the environment rather than threaded through every
// constructor because four production sites build a Dispatcher, and a site
// that forgot to pass it would not fail — it would quietly emit relative
// links no chat client can open. Same reasoning, and the same shape, as
// mailer.NewFromEnv resolving SMTP.
const publicURLEnv = "CREWSHIP_PUBLIC_URL"

// WithPublicURL overrides the browser-reachable base URL used to make deep
// links absolute. Wiring code holding the value from config should call this;
// it takes precedence over publicURLEnv. Returns the dispatcher for chaining.
func (d *Dispatcher) WithPublicURL(u string) *Dispatcher {
	d.publicURL = strings.TrimSpace(u)
	return d
}

// ProviderSettingKey names the app_settings row that holds the instance-wide
// enable/disable toggle for one shoutrrr provider. Exported so the handler
// that writes the toggle and the dispatcher that reads it cannot drift onto
// two different keys.
func ProviderSettingKey(provider string) string {
	return "notify.provider." + provider + ".enabled"
}

// DefaultProviderGate reads ProviderSettingKey from app_settings, defaulting
// to enabled when no row exists — a freshly-upgraded instance should not need
// an admin to opt every provider back in.
func DefaultProviderGate(db *sql.DB) func(ctx context.Context, provider string) (bool, error) {
	return func(ctx context.Context, provider string) (bool, error) {
		var value string
		err := db.QueryRowContext(ctx,
			`SELECT value FROM app_settings WHERE key = ?`, ProviderSettingKey(provider)).Scan(&value)
		if err == sql.ErrNoRows {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return value == "true", nil
	}
}

// NewDispatcher wires a dispatcher. A nil mailer degrades e-mail delivery
// to a logged no-op (webhook channels still work). db is the control-plane
// handle the webhook path resolves the crew egress allowlist from (#1367);
// pass nil only in unit paths with no crew policy to enforce.
//
// When db is present the provider gate is installed HERE rather than left to
// the caller. Four production sites build a Dispatcher and only one of them
// remembered to call SetProviderGate, so switching a provider off stopped
// delivery on one path and not the other two — a kill switch that works
// depending on which code sent the message is not a kill switch. Callers that
// genuinely want no gate pass a nil db or override with SetProviderGate.
func NewDispatcher(lister ChannelLister, mail mailer.Mailer, logger *slog.Logger, db *sql.DB) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	if mail == nil {
		mail = mailer.Disabled{}
	}
	d := &Dispatcher{
		lister:      lister,
		mail:        mail,
		scrub:       scrubber.New(),
		db:          db,
		logger:      logger,
		maxAttempts: 3,
		baseBackoff: 200 * time.Millisecond,
		publicURL:   strings.TrimSpace(os.Getenv(publicURLEnv)),
	}
	if db != nil {
		d.providerGate = DefaultProviderGate(db)
	}
	return d
}

// webhookClient builds the http.Client for one delivery via the shared gated
// constructor: SSRF-safe transport + a CheckRedirect that re-validates EVERY
// hop against both the SSRF guard and the crew allowlist — a permissive first
// host cannot 3xx-bounce into a private IP or a host outside the crew's
// allowed_domains. Using egresspolicy.Client (rather than hand-rolling the
// CheckRedirect) is what keeps this path in lockstep with hooks / http-steps by
// construction.
func (d *Dispatcher) webhookClient(crewID string) *http.Client {
	webhookTransportMu.RLock()
	transport := webhookTransport
	webhookTransportMu.RUnlock()
	return egresspolicy.Client(egresspolicy.DBChecker(d.db, crewID), egresspolicy.Options{
		Timeout:   15 * time.Second,
		Schemes:   []string{"http", "https"},
		Transport: transport,
	})
}

// Dispatch fans an event out to every enabled channel in the workspace.
// It scrubs and caps the output preview once, then delivers per channel.
// Errors are logged, never returned — this runs off a run's terminal
// path and must not fail it.
func (d *Dispatcher) Dispatch(ctx context.Context, ev NotificationEvent) {
	if ev.WorkspaceID == "" {
		return
	}
	channels, err := d.lister.ListEnabled(ctx, ev.WorkspaceID)
	if err != nil {
		d.logger.Warn("notify: list channels", "error", err, "workspace_id", ev.WorkspaceID)
		return
	}
	if len(channels) == 0 {
		return
	}
	ev = d.forChannels(ctx, ev)
	ev.OutputPreview = d.scrubPreview(ev.OutputPreview)
	for _, ch := range channels {
		if !ch.Wants(ev.Type) {
			continue // channel not subscribed to this event type
		}
		if err := d.deliver(ctx, ch, ev); err != nil {
			d.logger.Warn("notify: delivery failed",
				"error", err, "channel_id", ch.ID, "type", ch.Type, "run_id", ev.RunID)
		}
	}
}

// PrivateOutputNote stands in for output that a channel may not get.
const PrivateOutputNote = "The output is not included, because it can come from a private conversation. Open the run in Crewship to read it."

// forChannels leaves the output of a run from a person's chat out of its
// notice: a channel reaches people nobody checked against that chat. They get
// a link instead, and the app shows the run to those who may read it. A run
// whose audience cannot be read is treated the same.
func (d *Dispatcher) forChannels(ctx context.Context, ev NotificationEvent) NotificationEvent {
	if d.db == nil || ev.RunID == "" {
		return ev
	}
	private := true
	if d.privateRun != nil {
		var err error
		if private, err = d.privateRun(ctx, ev.WorkspaceID, ev.RunID); err != nil {
			d.logger.Warn("notify: run audience", "error", err, "run_id", ev.RunID)
			private = true
		}
	}
	if private {
		if ev.OutputPreview != "" && !strings.HasPrefix(ev.OutputPreview, PrivateOutputNote) {
			ev.OutputPreview = PrivateOutputNote
		}
		if link := AbsoluteLink(d.publicURL, "/activity?run="+url.QueryEscape(ev.RunID)); !strings.Contains(ev.OutputPreview, link) {
			ev.link = link
		}
	}
	return ev
}

// DispatchOne delivers to a single (already-resolved, decrypted) channel.
// Used by the `notifychannel test` path. Errors ARE returned here so the
// CLI can report whether the test send worked.
func (d *Dispatcher) DispatchOne(ctx context.Context, ch Channel, ev NotificationEvent) error {
	ev.OutputPreview = d.scrubPreview(ev.OutputPreview)
	return d.deliver(ctx, ch, ev)
}

// scrubPreview redacts secrets then caps the snippet.
//
// The two halves are separate because they are separate concerns applied to
// different scopes: EVERY field of a notification is redacted, but only the
// body is capped — truncating a title or a link would corrupt it.
func (d *Dispatcher) scrubPreview(s string) string {
	return capPreview(d.scrubText(s))
}

// scrubText redacts secrets. This is the one redactor; nothing else in the
// package (or outside it) should construct its own.
func (d *Dispatcher) scrubText(s string) string {
	if s == "" {
		return ""
	}
	return d.scrub.Scrub(s)
}

// capPreview bounds a snippet so a large run deliverable can't bloat a
// message. The cap is applied on a rune boundary so a multi-byte UTF-8
// character (emoji, non-Latin text — common in agent output) is never sliced
// mid-rune into invalid UTF-8.
func capPreview(s string) string {
	if len(s) <= outputPreviewCap {
		return s
	}
	// Walk back to the last full rune at/under the byte cap.
	cut := outputPreviewCap
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func (d *Dispatcher) deliver(ctx context.Context, ch Channel, ev NotificationEvent) error {
	return redactDeliveryError(ch, d.deliverEvent(ctx, ch, ev))
}

func (d *Dispatcher) deliverEvent(ctx context.Context, ch Channel, ev NotificationEvent) error {
	switch ch.Type {
	case ChannelWebhook:
		return d.deliverWebhook(ctx, ch, ev)
	case ChannelEmail:
		return d.deliverEmail(ctx, ch, ev)
	case ChannelShoutrrr:
		return d.deliverShoutrrr(ctx, ch, ev)
	default:
		return fmt.Errorf("notify: unknown channel type %q", ch.Type)
	}
}

// deliverShoutrrr sends a run-terminal event through the Provider seam
// (#1412) — added alongside deliverWebhook/deliverEmail, which are
// untouched. ch.Secret carries the decrypted shoutrrr service URL (the
// same secret_enc column the webhook signing secret uses; see
// ChannelStore.Create).
func (d *Dispatcher) deliverShoutrrr(ctx context.Context, ch Channel, ev NotificationEvent) error {
	if err := d.checkProviderEnabled(ctx, ch.Provider); err != nil {
		return err
	}
	if ch.Secret == "" {
		return fmt.Errorf("notify: shoutrrr channel %s has no service url", ch.ID)
	}
	url := ServiceURLForDelivery(ch.Secret)
	message, params := shoutrrrMessage(url,
		fmt.Sprintf("Crewship: routine %s %s (run %s)", ev.RoutineSlug, ev.Status, ev.RunID),
		cmp.Or(ev.OutputPreview, ev.link))

	var lastErr error
	for attempt := 0; attempt < d.maxAttempts; attempt++ {
		if attempt > 0 {
			if err := sleepBackoff(ctx, d.baseBackoff, attempt); err != nil {
				return err
			}
		}
		if err := provider.Send(ctx, url, message, params); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return fmt.Errorf("shoutrrr delivery failed after %d attempts: %w", d.maxAttempts, lastErr)
}

// deliverWebhook POSTs the signed payload with retries. Retries on
// transport errors and 5xx/429; a 4xx (other than 429) is a permanent
// client error and is not retried.
func (d *Dispatcher) deliverWebhook(ctx context.Context, ch Channel, ev NotificationEvent) error {
	body, err := json.Marshal(webhookPayload{
		Event:         ev.Type,
		RunID:         ev.RunID,
		Routine:       ev.RoutineSlug,
		Status:        ev.Status,
		OutputPreview: ev.OutputPreview,
		TriggeredBy:   ev.TriggeredBy,
		URL:           ev.link,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	sig := "sha256=" + webhook.ComputeHMAC(body, ch.Secret)

	// Crew egress allowlist (#1367): a restricted authoring crew cannot
	// deliver to a host outside its allowed_domains. Checked once here,
	// BEFORE the first request is built or sent — no bytes leave for a
	// blocked destination — and re-checked per redirect hop by
	// webhookClient's CheckRedirect. A policy block is permanent, so it
	// short-circuits the retry loop rather than being retried.
	host := ch.URL
	if u, perr := url.Parse(ch.URL); perr == nil {
		host = u.Host
	}
	if err := egresspolicy.Check(ctx, d.db, ev.AuthorCrewID, host); err != nil {
		return fmt.Errorf("crew egress policy: %w", err)
	}
	client := d.webhookClient(ev.AuthorCrewID)

	var lastErr error
	for attempt := 0; attempt < d.maxAttempts; attempt++ {
		if attempt > 0 {
			if err := sleepBackoff(ctx, d.baseBackoff, attempt); err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ch.URL, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "crewship-notify/1")
		req.Header.Set("X-Crewship-Signature", sig)
		req.Header.Set("X-Crewship-Event", ev.Type)

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue // transport error — retry
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("webhook returned %d", resp.StatusCode)
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return lastErr // permanent client error — don't retry
		}
	}
	return fmt.Errorf("webhook failed after %d attempts: %w", d.maxAttempts, lastErr)
}

// deliverEmail sends via the instance mailer. A disabled mailer is a
// logged no-op rather than an error — channel creation already rejects
// e-mail when no transport is configured, so this only trips if the
// transport is removed after a channel was created.
func (d *Dispatcher) deliverEmail(ctx context.Context, ch Channel, ev NotificationEvent) error {
	if !d.mail.Configured() {
		d.logger.Info("notify: email channel skipped, mailer not configured", "channel_id", ch.ID)
		return nil
	}
	subject := fmt.Sprintf("[Crewship] routine %s %s", ev.RoutineSlug, ev.Status)
	text := fmt.Sprintf("Routine: %s\nRun: %s\nStatus: %s\n", ev.RoutineSlug, ev.RunID, ev.Status)
	if ev.OutputPreview != "" {
		text += "\nOutput preview:\n" + ev.OutputPreview + "\n"
	}
	if ev.link != "" {
		text += "\nOpen in Crewship: " + ev.link + "\n"
	}
	htmlBody := "<pre>" + html.EscapeString(text) + "</pre>"

	var lastErr error
	for attempt := 0; attempt < d.maxAttempts; attempt++ {
		if attempt > 0 {
			if err := sleepBackoff(ctx, d.baseBackoff, attempt); err != nil {
				return err
			}
		}
		err := d.mail.Send(ctx, mailer.Message{To: ch.To, Subject: subject, HTML: htmlBody, Text: text})
		if err == nil {
			return nil
		}
		if errors.Is(err, mailer.ErrDisabled) {
			return nil // no transport — treat as no-op
		}
		lastErr = err
	}
	return fmt.Errorf("email failed after %d attempts: %w", d.maxAttempts, lastErr)
}

// sleepBackoff waits baseBackoff * 2^(attempt-1), honoring ctx cancel.
func sleepBackoff(ctx context.Context, base time.Duration, attempt int) error {
	d := base * time.Duration(1<<(attempt-1))
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EventTypeForStatus maps a terminal run status to a notification event
// type. Returns "" for non-terminal or non-notifying statuses.
func EventTypeForStatus(status string) string {
	switch status {
	case "completed":
		return EventRunCompleted
	case "failed":
		return EventRunFailed
	default:
		return ""
	}
}

// sharedScrubber is the one scrubber ScrubText uses. The version this
// replaces compiled seventeen patterns on every call, on a path that runs
// once per delivery.
var sharedScrubber = sync.OnceValue(scrubber.New)

// scrubberOnce exposes the shared instance so a test can prove it is shared.
func scrubberOnce() *scrubber.Scrubber { return sharedScrubber() }

// ScrubText redacts secrets in text that is about to leave the instance by
// some route OTHER than a delivered notification.
//
// DeliverCategoryMessage redacts the whole envelope, but it takes
// CategoryMessage by value — the copy it scrubs is not the caller's. A caller
// that also writes the title to the Activity timeline, or into an error it
// journals, is writing the raw one. Delivery is one egress; the journal is
// another, and it is rendered in the UI, exported, and captured in backups.
//
// This existed before #1518 and was removed there, on the reasoning that the
// envelope scrub had made it redundant. It had not: the agent-send handler
// and the delivery-log journal both kept writing unredacted titles for
// another release. Reinstated with the reason stated, so the next person to
// find it does not draw the same conclusion.
func ScrubText(s string) string {
	if s == "" {
		return ""
	}
	return sharedScrubber().Scrub(s)
}
