package backupplan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/backup/offsite"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/httpsafe"
)

// Track C2 in the run path: limits, the space floor, off-site copies,
// incidents and the heartbeat. service.go calls into these at the points
// named in each doc comment.

// Alerter delivers incidents to people: the router's implementation puts
// an inbox item in front of every instance admin. Raised is called when an
// incident opens or repeats (opened says which) and only for kinds the
// settings' events switch on; Resolved when it closes.
type Alerter interface {
	Raised(ctx context.Context, inc *Incident, opened bool, detail string)
	// Unchanged: the open incident happened again exactly as before. Only a
	// receiver whose last message was not delivered hears about it.
	Unchanged(ctx context.Context, inc *Incident)
	Resolved(ctx context.Context, inc *Incident)
}

// SpaceFunc reports the free and total bytes of the filesystem holding dir.
type SpaceFunc func(dir string) (free, total uint64, err error)

func diskSpace(dir string) (uint64, uint64, error) {
	for dir != "" && dir != string(filepath.Separator) {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		dir = filepath.Dir(dir)
	}
	u, err := diskusage.Usage(dir)
	if err != nil {
		return 0, 0, err
	}
	return u.FreeBytes, u.TotalBytes, nil
}

// MinFreeFraction: a run that would leave less than this share of the disk
// free does not start. MinFreePercentEnv overrides it (0-50, in percent) for
// a host whose disk is shared with other data, and for tests.
const MinFreeFraction = 0.10

// MinFreePercentEnv names the override of MinFreeFraction.
const MinFreePercentEnv = "CREWSHIP_BACKUP_MIN_FREE_PERCENT"

func minFreeFraction() float64 {
	if raw := strings.TrimSpace(os.Getenv(MinFreePercentEnv)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 && n <= 50 {
			return float64(n) / 100
		}
	}
	return MinFreeFraction
}

// StagingNeed estimates the room a run of this scope (and workspace) needs
// while it writes: the sealed staging file and the finished bundle coexist
// until the rename, so twice the largest recent bundle of the same scope
// (the last 14 days, else ever). Zero when nothing of the scope exists yet.
func StagingNeed(entries []backup.CatalogEntry, scope, workspaceID string, now time.Time) int64 {
	var recent, ever int64
	for _, e := range entries {
		if scope == ScopeInstance && e.Scope != string(backup.ScopeInstance) {
			continue
		}
		if scope == ScopeWorkspaces && (e.Scope != string(backup.ScopeWorkspace) || (workspaceID != "" && e.WorkspaceID != workspaceID)) {
			continue
		}
		if e.Size > ever {
			ever = e.Size
		}
		if now.Sub(e.CreatedAt) <= 14*24*time.Hour && e.Size > recent {
			recent = e.Size
		}
	}
	if recent == 0 {
		recent = ever
	}
	return int64(float64(recent) * StagingFactor)
}

// spaceRefusal says why a run must not start for lack of room, or "".
func (s *Service) spaceRefusal(ctx context.Context, r *Run) string {
	dir := s.backupsDir()
	if dir == "" {
		return ""
	}
	space := s.Space
	if space == nil {
		space = diskSpace
	}
	free, total, err := space(dir)
	if err != nil || total == 0 {
		return ""
	}
	entries, err := backup.ListCatalog(ctx, s.DB, "")
	if err != nil {
		return ""
	}
	need := StagingNeed(entries, r.Scope, r.WorkspaceID, s.now())
	return SpaceFloorRefusal(free, total, need)
}

// MinFreePercent is the space floor in force, in percent (the default 10,
// or CREWSHIP_BACKUP_MIN_FREE_PERCENT).
func MinFreePercent() int { return int(minFreeFraction()*100 + 0.5) }

// SpaceFloorRefusal says why a run needing need bytes of staging must not
// start on a disk with free of total bytes left — it would end below the
// space floor — and what to do about it; "" when it may start. total 0
// (unknown) never refuses.
func SpaceFloorRefusal(free, total uint64, need int64) string {
	if total == 0 {
		return ""
	}
	if need < 0 {
		need = 0
	}
	frac := minFreeFraction()
	floor := uint64(float64(total) * frac)
	if uint64(need) <= free && free-uint64(need) >= floor {
		return ""
	}
	return fmt.Sprintf("not enough disk space: the run needs about %s for staging beside the finished backup, %s of %s is free, and a run that would leave less than %d%% free does not start. "+
		"Free space on this disk, keep fewer copies, or, on a host whose disk is shared with other data, lower the floor with %s (0-50, in percent) and restart the server",
		humanBytes(need), humanBytes(int64(free)), humanBytes(int64(total)), MinFreePercent(), MinFreePercentEnv)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTP"[exp])
}

func (s *Service) backupsDir() string {
	if s.BackupsDir != nil {
		d, _ := s.BackupsDir()
		return d
	}
	d, _ := backup.DefaultBackupsDir()
	return d
}

func (s *Service) settings(ctx context.Context) Settings {
	set, err := LoadSettings(ctx, s.DB)
	if err != nil {
		return DefaultSettings()
	}
	return set
}

// ─── Incidents ──────────────────────────────────────────────────────────────

func (s *Service) raise(ctx context.Context, set Settings, planID, kind, message, runID, detail string, bump bool) {
	inc, opened, err := RaiseIncident(ctx, s.DB, planID, kind, message, runID, s.now(), bump)
	if err != nil {
		s.Logger.Warn("backup incident: raise", "plan", planID, "kind", kind, "error", err)
		return
	}
	if !opened && !bump {
		return // a persisting condition, already delivered
	}
	if s.Alerts != nil && set.Events.Wants(kind) {
		s.Alerts.Raised(ctx, inc, opened, detail)
	}
}

// raiseIncomplete counts every incomplete run on the plan's incident. A run
// with the same gaps as the one before is not news: only a receiver that did
// not get the last message is told.
func (s *Service) raiseIncomplete(ctx context.Context, set Settings, r *Run, message string) {
	inc, opened, err := RaiseIncident(ctx, s.DB, r.PlanID, IncidentIncomplete, message, r.ID, s.now(), true)
	if err != nil {
		s.Logger.Warn("backup incident: raise", "plan", r.PlanID, "kind", IncidentIncomplete, "error", err)
		return
	}
	if s.Alerts == nil || !set.Events.Wants(IncidentIncomplete) {
		return
	}
	if !opened && sameGapsAsBefore(ctx, s.DB, r) {
		s.Alerts.Unchanged(ctx, inc)
		return
	}
	s.Alerts.Raised(ctx, inc, opened, "")
}

func (s *Service) resolve(ctx context.Context, planID string, kinds ...string) {
	closed, err := ResolveIncidents(ctx, s.DB, planID, kinds, s.now())
	if err != nil {
		s.Logger.Warn("backup incident: resolve", "plan", planID, "error", err)
		return
	}
	if s.Alerts != nil {
		for _, inc := range closed {
			s.Alerts.Resolved(ctx, inc)
		}
	}
}

// afterRun turns a run's terminal state into incidents: failed runs raise
// (or repeat) the plan's "failed" incident, and so do skipped runs once
// SkipAlertAfter of them come in a row — a single skip stays in history and
// the nights strip without paging anyone; an incomplete run raises
// "incomplete". Called once per terminal state.
//
// Clearing is a statement about the plan, not the run: a plan over several
// workspaces runs once per workspace for one due time (or one manual click),
// so "failed" and "stale" clear, and the heartbeat is pinged, only once every
// run of that group has finished and none of them failed — workspace A coming
// back well must not hide workspace B failing, nor tell the outside monitor
// all is well while B is still running.
func (s *Service) afterRun(ctx context.Context, r *Run, plan *Plan) {
	set := s.settings(ctx)
	label := incidentLabel(plan)
	last := Ago(lastGoodRun(ctx, s.DB, r.PlanID), s.now())
	switch r.Status {
	case StatusSkipped:
		n := consecutiveSkips(ctx, s.DB, r.PlanID, r.WorkspaceID)
		if n < skipAlertAfter() {
			s.Logger.Info("backup run skipped; no incident until it repeats", "run", r.ID, "plan", r.PlanID, "in_a_row", n, "reason", r.Error)
			return
		}
		msg := fmt.Sprintf("%s backup skipped %d times: %s. Last successful backup: %s.", label, n, SkipReason(r.Error), last)
		s.raise(ctx, set, r.PlanID, IncidentFailed, msg, r.ID, r.Error, true)
	case StatusFailed, StatusInterrupted:
		verb := "failed"
		if r.Status == StatusInterrupted {
			verb = "was interrupted twice"
		}
		msg := fmt.Sprintf("%s backup %s. Last successful backup: %s.", label, verb, last)
		s.raise(ctx, set, r.PlanID, IncidentFailed, msg, r.ID, r.Error, true)
	case StatusIncomplete:
		if g := runGroupOutcome(ctx, s.DB, r); !g.pending && !g.bad {
			s.resolve(ctx, r.PlanID, IncidentFailed, IncidentStale)
		}
		msg := fmt.Sprintf("%s backup is incomplete: %s.", label, describeIncomplete(r.Incomplete))
		s.raiseIncomplete(ctx, set, r, msg)
	case StatusDone:
		g := runGroupOutcome(ctx, s.DB, r)
		if g.pending || g.bad {
			s.Logger.Info("backup run done; the plan's outcome waits for the rest of its group", "run", r.ID, "plan", r.PlanID, "pending", g.pending, "failed", g.bad)
			return
		}
		kinds := []string{IncidentFailed, IncidentStale}
		if !g.incomplete {
			kinds = append(kinds, IncidentIncomplete)
		}
		s.resolve(ctx, r.PlanID, kinds...)
		if set.HeartbeatURL != nil && !g.incomplete {
			s.pingHeartbeat(*set.HeartbeatURL)
		}
	}
}

// groupOutcome is where the runs started together with one run stand.
type groupOutcome struct {
	// pending: one of them is still running.
	pending bool
	// bad: one failed, was interrupted or was skipped.
	bad bool
	// incomplete: one finished incomplete.
	incomplete bool
}

// runGroupOutcome looks at every run started together with r — the same due
// time of its plan, or the same manual click — counting each workspace's
// newest attempt: a retry after an interruption stands in for the run it
// retried. When the group cannot be read, r stands alone.
func runGroupOutcome(ctx context.Context, db *sql.DB, r *Run) groupOutcome {
	var rows *sql.Rows
	var err error
	if r.DueAt != nil {
		rows, err = db.QueryContext(ctx, `SELECT id, status, COALESCE(retry_of,'') FROM backup_runs
			WHERE COALESCE(plan_id,'') = ? AND due_at = ?`, r.PlanID, ts(*r.DueAt))
	} else {
		origin := r.ID
		if r.RetryOf != "" {
			origin = r.RetryOf
		}
		var started, trigger string
		if err = db.QueryRowContext(ctx, `SELECT started_at, trigger FROM backup_runs WHERE id = ?`, origin).Scan(&started, &trigger); err == nil {
			rows, err = db.QueryContext(ctx, `SELECT id, status, COALESCE(retry_of,'') FROM backup_runs
				WHERE COALESCE(plan_id,'') = ? AND due_at IS NULL AND trigger = ?
				  AND (started_at = ? OR retry_of IN (SELECT id FROM backup_runs
				       WHERE COALESCE(plan_id,'') = ? AND due_at IS NULL AND trigger = ? AND started_at = ?))`,
				r.PlanID, trigger, started, r.PlanID, trigger, started)
		}
	}
	status := map[string]string{r.ID: r.Status}
	retryOf := map[string]string{}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var id, st, of string
			if rows.Scan(&id, &st, &of) != nil {
				continue
			}
			if id != r.ID {
				status[id] = st
			}
			if of != "" {
				retryOf[id] = of
			}
		}
	}
	if r.RetryOf != "" {
		retryOf[r.ID] = r.RetryOf
	}
	retried := map[string]bool{}
	for _, of := range retryOf {
		retried[of] = true
	}
	var g groupOutcome
	for id, st := range status {
		if retried[id] {
			continue // its retry speaks for it
		}
		switch st {
		case StatusRunning:
			g.pending = true
		case StatusFailed, StatusInterrupted, StatusSkipped:
			g.bad = true
		case StatusIncomplete:
			g.incomplete = true
		}
	}
	return g
}

// staleEvery is how often the scheduler tick looks for stale plans.
const staleEvery = 5 * time.Minute

// checkStale raises "stale" for every enabled plan whose newest good backup
// is older than the settings' stale_alert_hours (a plan that never had one
// counts from its creation), and clears it for the others. Runs from Tick,
// at most every staleEvery.
func (s *Service) checkStale(ctx context.Context) {
	now := s.now()
	s.mu.Lock()
	due := s.lastStale.IsZero() || now.Sub(s.lastStale) >= staleEvery
	if due {
		s.lastStale = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	plans, err := ListPlans(ctx, s.DB)
	if err != nil {
		return
	}
	set := s.settings(ctx)
	limit := time.Duration(set.StaleAlertHours) * time.Hour
	for _, p := range plans {
		if !p.Enabled {
			s.resolve(ctx, p.ID, IncidentStale)
			continue
		}
		last, who := s.stalestTarget(ctx, p)
		since := last
		if since == nil {
			if t, err := parseTS(p.CreatedAt); err == nil {
				since = &t
			}
		}
		if since == nil || now.Sub(*since) <= limit {
			s.resolve(ctx, p.ID, IncidentStale)
			continue
		}
		about := ""
		if who != "" {
			about = " (" + who + ")"
		}
		msg := fmt.Sprintf("%s: no backup for over %d hours%s. Last successful backup: %s.", p.Name, set.StaleAlertHours, about, Ago(last, now))
		s.raise(ctx, set, p.ID, IncidentStale, msg, "", "", false)
	}
}

// stalestTarget is the newest good run of the plan's least recently backed-up
// target, and that workspace's name ("" for an instance plan). A plan that runs
// once per workspace is as fresh as its stalest workspace: judging by the
// plan's newest run let one workspace's success hide another going without a
// backup. A target that never had a good run returns nil.
func (s *Service) stalestTarget(ctx context.Context, p *Plan) (*time.Time, string) {
	targets, err := s.Targets(ctx, p)
	if err != nil || len(targets) == 0 || (len(targets) == 1 && targets[0] == "") {
		return lastGoodRun(ctx, s.DB, p.ID), ""
	}
	var stalest *time.Time
	who, found := "", false
	for _, ws := range targets {
		var ended sql.NullString
		if err := s.DB.QueryRowContext(ctx, `SELECT MAX(ended_at) FROM backup_runs WHERE status IN ('done','incomplete') AND plan_id = ? AND workspace_id = ?`, p.ID, ws).Scan(&ended); err != nil {
			continue
		}
		t := optTime(ended)
		if !found || t == nil || (stalest != nil && t.Before(*stalest)) {
			stalest, who, found = t, ws, true
		}
		if t == nil {
			break
		}
	}
	if !found {
		return lastGoodRun(ctx, s.DB, p.ID), ""
	}
	var name string
	if s.DB.QueryRowContext(ctx, `SELECT name FROM workspaces WHERE id = ?`, who).Scan(&name) == nil && name != "" {
		who = name
	}
	return stalest, who
}

// DrillReminderPeriod is how old the newest test restore may get before
// the reminder opens: weekly 7 days, monthly 31 days; 0 for off.
func DrillReminderPeriod(reminder string) time.Duration {
	switch reminder {
	case DrillWeekly:
		return 7 * 24 * time.Hour
	case DrillMonthly:
		return 31 * 24 * time.Hour
	}
	return 0
}

// drillEvery is how often the scheduler tick looks at the drill reminder.
const drillEvery = 5 * time.Minute

// checkDrillReminder raises the instance-wide "drill" incident when the
// newest test restore (a catalog drill_at, or a restore_reports row of kind
// drill) is older than the drill_reminder period, and resolves it once a
// drill is recent enough or the reminder is off. With no drill ever, the
// age counts from the oldest backup; with no backup at all there is nothing
// to test and no reminder. Runs from Tick, at most every drillEvery.
func (s *Service) checkDrillReminder(ctx context.Context) {
	now := s.now()
	s.mu.Lock()
	due := s.lastDrill.IsZero() || now.Sub(s.lastDrill) >= drillEvery
	if due {
		s.lastDrill = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	set := s.settings(ctx)
	period := DrillReminderPeriod(set.DrillReminder)
	if period == 0 {
		s.resolve(ctx, DrillReminderPlanID, IncidentDrill)
		return
	}
	entries, err := backup.ListCatalog(ctx, s.DB, "")
	if err != nil {
		s.Logger.Warn("backup drill reminder: read catalog", "error", err)
		return
	}
	var newestDrill, oldest *time.Time
	var newest *backup.CatalogEntry
	for i := range entries {
		e := &entries[i]
		if e.DrillAt != nil && (newestDrill == nil || e.DrillAt.After(*newestDrill)) {
			t := *e.DrillAt
			newestDrill = &t
		}
		if oldest == nil || e.CreatedAt.Before(*oldest) {
			t := e.CreatedAt
			oldest = &t
		}
		if e.Kind != backup.KindCustom && (newest == nil || e.CreatedAt.After(newest.CreatedAt)) {
			newest = e
		}
	}
	if t := newestDrillReport(ctx, s.DB); t != nil && (newestDrill == nil || t.After(*newestDrill)) {
		newestDrill = t
	}
	since := newestDrill
	if since == nil {
		since = oldest
	}
	if since == nil || now.Sub(*since) <= period {
		s.resolve(ctx, DrillReminderPlanID, IncidentDrill)
		return
	}
	days := int(now.Sub(*since).Hours() / 24)
	bundle := "<bundle>"
	if newest != nil {
		bundle = newest.FilePath
	}
	cmd := fmt.Sprintf("crewship backup drill --bundle %s --identity <key file>", bundle)
	var msg string
	if newestDrill == nil {
		msg = fmt.Sprintf("No test restore yet, and the first backup is %s old — run `%s`.", plural(days, "day", "days"), cmd)
	} else {
		msg = fmt.Sprintf("No test restore in %s — run `%s`.", plural(days, "day", "days"), cmd)
	}
	s.raise(ctx, set, DrillReminderPlanID, IncidentDrill, msg, "", "", false)
}

// newestDrillReport is the newest restore_reports row of kind drill, or nil.
func newestDrillReport(ctx context.Context, db *sql.DB) *time.Time {
	rows, err := db.QueryContext(ctx, `SELECT created_at FROM restore_reports WHERE kind = ?`, backup.RestoreKindDrill)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out *time.Time
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		t, err := parseTS(raw)
		if err != nil {
			continue
		}
		if out == nil || t.After(*out) {
			out = &t
		}
	}
	return out
}

// RecordDrillOutcome raises the plan's "drill" incident for a failed or
// partial test restore and clears it for an ok one. planID "" is a bundle
// made without a plan. Called by the drills endpoint.
func (s *Service) RecordDrillOutcome(ctx context.Context, planID, result, detail string) {
	// Whatever its result, a drill was run: the reminder is answered.
	s.resolve(ctx, DrillReminderPlanID, IncidentDrill)
	if result == "ok" {
		s.resolve(ctx, planID, IncidentDrill)
		return
	}
	label := "Manual"
	if p := s.planOf(ctx, planID); p != nil {
		label = p.Name
	}
	msg := fmt.Sprintf("A test restore of a %s backup was %s.", label, result)
	s.raise(ctx, s.settings(ctx), planID, IncidentDrill, msg, "", detail, true)
}

// ─── Heartbeat ──────────────────────────────────────────────────────────────

// pingHeartbeat GETs the heartbeat URL in the background (healthchecks.io
// style) after a good run: public https only, 10 s per attempt, one retry.
// It never blocks the run; the outcome is recorded in backup_settings.
func (s *Service) pingHeartbeat(raw string) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := redactHeartbeatError(s.ping(ctx, raw), raw)
		status := "ok"
		if err != nil {
			status = err.Error()
			s.Logger.Warn("backup heartbeat ping failed", "error", err)
		}
		if rerr := recordHeartbeat(ctx, s.DB, s.now(), status); rerr != nil {
			s.Logger.Warn("backup heartbeat: record", "error", rerr)
		}
	}()
}

// redactHeartbeatError keeps the heartbeat URL out of an error that is
// logged and stored. A check URL such as https://hc-ping.com/<uuid> carries
// its secret in the path, and Go's *url.Error prints the whole URL ("Get
// \"https://…\": dial tcp: …"). The URL is replaced by scheme://host/…, and
// any remaining copy of the path or query is masked as well.
func redactHeartbeatError(err error, raw string) error {
	if err == nil {
		return nil
	}
	shown := "the heartbeat URL"
	var secrets []string
	if u, perr := url.Parse(raw); perr == nil && u.Host != "" {
		shown = u.Scheme + "://" + u.Host + "/…"
		if len(u.Path) > 1 {
			secrets = append(secrets, u.Path, u.EscapedPath())
		}
		if u.RawQuery != "" {
			secrets = append(secrets, u.RawQuery)
		}
	}
	msg := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) {
		inner := "request failed"
		if ue.Err != nil {
			inner = ue.Err.Error()
		}
		msg = fmt.Sprintf("%s %s: %s", ue.Op, shown, inner)
	}
	if raw != "" {
		msg = strings.ReplaceAll(msg, raw, shown)
	}
	for _, sec := range secrets {
		if sec != "" {
			msg = strings.ReplaceAll(msg, sec, "/…")
		}
	}
	return errors.New(msg)
}

func (s *Service) ping(ctx context.Context, raw string) error {
	if !s.allowPrivateHeartbeat {
		if _, err := httpsafe.ValidateURL(raw, "https"); err != nil {
			return fmt.Errorf("heartbeat URL refused: %w", err)
		}
	}
	client := s.HeartbeatClient
	if client == nil {
		client = httpsafe.SafeClient(10*time.Second, "https")
	}
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			last = err
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		last = fmt.Errorf("heartbeat answered %d", resp.StatusCode)
	}
	return last
}

// ─── Off-site ───────────────────────────────────────────────────────────────

// offsiteTargets is the plan's destinations other than this server.
func offsiteTargets(plan *Plan) []string {
	if plan == nil {
		return nil
	}
	var out []string
	for _, d := range plan.Destinations {
		if d != "" && d != DestinationLocal {
			out = append(out, d)
		}
	}
	return out
}

// copyOffsite is the off-site phase: upload the finished bundle to every
// destination of the plan, through the shared upload limiter, and record a
// copy only once offsite.Upload has verified it at the destination. Returns
// the phase status ("done" | "failed" | "skipped") and its detail.
//
// A bundle whose environment layers stay in the shared store (not inline)
// takes them along: offsite.UploadBundle writes the refs object, uploads
// every layer the destination lacks, then the bundle.
func (s *Service) copyOffsite(ctx context.Context, r *Run, plan *Plan, path string, m *backup.Manifest, upload *offsite.Limiter) (string, string) {
	targets := offsiteTargets(plan)
	if len(targets) == 0 {
		return "skipped", "not configured"
	}
	layers := StoreEnvironmentBlobs(m)
	store := backup.EnvironmentStoreFor(filepath.Dir(path))
	var layerNotes []string
	open := s.Destinations
	if open == nil {
		open = DBDestinations(s.DB)
	}
	var ok, failed []string
	for _, id := range targets {
		dst, d, err := open(ctx, id)
		name := id
		if d != nil {
			name = d.Name
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		key := ObjectKey(r.Scope, r.WorkspaceID, path)
		tr, err := offsite.UploadBundle(ctx, dst, store, path, key, layers, offsite.UploadOptions{Limiter: upload})
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		obj := tr.Bundle
		if len(layers) > 0 {
			layerNotes = append(layerNotes, fmt.Sprintf("%s: %d environment layer(s) uploaded, %d already there", name, tr.Environments.Transferred, tr.Environments.Present))
		}
		if err := RecordCopy(ctx, s.DB, Copy{BundlePath: path, DestinationID: id, Key: obj.Key, Size: obj.Size, SHA256: obj.SHA256, VerifiedAt: ts(s.now()), VerifiedBy: obj.VerifiedBy}); err != nil {
			failed = append(failed, fmt.Sprintf("%s: uploaded and verified, but the copy could not be recorded: %v", name, err))
			continue
		}
		ok = append(ok, fmt.Sprintf("%s (%s)", name, VerifiedByPhrase(obj.VerifiedBy)))
	}
	set := s.settings(ctx)
	if len(failed) > 0 {
		detail := strings.Join(failed, "; ")
		msg := fmt.Sprintf("%s backup has no off-site copy: the upload to %s failed.", incidentLabel(plan), strings.Join(failedNames(failed), ", "))
		s.raise(ctx, set, r.PlanID, IncidentOffsite, msg, r.ID, detail, true)
		if len(ok) > 0 {
			detail = "copied and verified to " + strings.Join(ok, ", ") + "; " + detail
		}
		return "failed", detail
	}
	s.resolve(ctx, r.PlanID, IncidentOffsite)
	detail := "copied and verified to " + strings.Join(ok, ", ")
	if len(layerNotes) > 0 {
		detail += " (" + strings.Join(layerNotes, "; ") + ")"
	}
	return "done", detail
}

// VerifiedByPhrase says in words what proved an off-site copy's stored
// bytes.
func VerifiedByPhrase(by string) string {
	switch by {
	case offsite.VerifiedByProviderChecksum:
		return "verified by the provider's checksum"
	case offsite.VerifiedByDownloadRehash:
		return "downloaded and re-hashed"
	}
	return "stored bytes not proven"
}

// StoreEnvironmentBlobs is the environment layers a bundle needs from the
// shared store: those of its environments that are not inline. A
// self-contained bundle needs none.
func StoreEnvironmentBlobs(m *backup.Manifest) []string {
	if m == nil {
		return nil
	}
	var shared backup.Manifest
	for _, e := range m.Contents.Environments {
		if !e.Inline {
			shared.Contents.Environments = append(shared.Contents.Environments, e)
		}
	}
	return backup.BundleEnvironmentBlobs(&shared)
}

// ErrFetchedBundleNotEncrypted is returned by FetchOffsiteCopy when the copy
// at the destination is not an age-v1 encrypted bundle. Nothing is published
// or cataloged.
var ErrFetchedBundleNotEncrypted = errors.New("off-site copy is not an encrypted Crewship bundle")

func describeEncryption(e backup.Encryption) string {
	switch {
	case !e.Enabled:
		return "disabled"
	case e.Algorithm == "":
		return "enabled without an algorithm"
	default:
		return fmt.Sprintf("algorithm %q", e.Algorithm)
	}
}

// FetchOffsiteCopy is a restore from off-site: it downloads the copy of a
// bundle at a destination into dir, with the environment layers the copy's
// refs object names into dir's environment store, and records those layers
// as the bundle's refs so retention keeps them. The bundle is then an
// ordinary local bundle for restore, drill or check. Returns its path.
func FetchOffsiteCopy(ctx context.Context, db *sql.DB, open DestinationOpener, destinationID, key, dir string) (string, offsite.BundleTransfer, error) {
	if open == nil {
		open = DBDestinations(db)
	}
	dst, _, err := open(ctx, destinationID)
	if err != nil {
		return "", offsite.BundleTransfer{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", offsite.BundleTransfer{}, err
	}
	path := filepath.Join(dir, filepath.Base(key))
	if _, err := os.Lstat(path); err == nil {
		return "", offsite.BundleTransfer{}, fmt.Errorf("%s already exists here; restore it from this server", filepath.Base(path))
	} else if !os.IsNotExist(err) {
		return "", offsite.BundleTransfer{}, err
	}
	store := backup.EnvironmentStoreFor(dir)
	stage, err := os.MkdirTemp(dir, ".offsite-fetch-")
	if err != nil {
		return "", offsite.BundleTransfer{}, err
	}
	defer os.RemoveAll(stage)
	stagedPath := filepath.Join(stage, filepath.Base(path))
	tr, err := offsite.DownloadBundle(ctx, dst, store, key, stagedPath, offsite.DownloadOptions{})
	if err != nil {
		return "", tr, err
	}
	manifest, err := backup.Inspect(ctx, stagedPath)
	if err != nil {
		return "", tr, fmt.Errorf("inspect fetched bundle: %w", err)
	}
	// The same rule as an uploaded bundle: no supported Crewship writes an
	// unencrypted bundle, so a copy whose manifest says it is plaintext (or
	// sealed with an unknown algorithm) was not written by this product.
	// Accepting it would let anyone who can write the destination swap in a
	// forged payload, because a passphrase-sealed payload is the only proof
	// that the key holder wrote it.
	if !manifest.Encryption.Enabled || manifest.Encryption.Algorithm != backup.EncryptionAlgorithm {
		return "", tr, fmt.Errorf("%w: %s says encryption %s; every Crewship bundle is sealed with %s, so this copy was changed or not written by Crewship. Restore from another copy", ErrFetchedBundleNotEncrypted, filepath.Base(key), describeEncryption(manifest.Encryption), backup.EncryptionAlgorithm)
	}
	info, err := os.Stat(stagedPath)
	if err != nil {
		return "", tr, err
	}
	// Publish without replacing another fetch or an existing local backup.
	// The staging directory is on the same filesystem as the destination.
	if err := os.Link(stagedPath, path); err != nil {
		return "", tr, fmt.Errorf("publish fetched bundle: %w", err)
	}
	// A failed registration must remain retryable. Only this call can own the
	// published file; shared environment blobs are never removed here.
	registered := false
	defer func() {
		if !registered {
			_ = os.Remove(path)
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = backup.ReleaseEnvironmentRefs(cleanup, db, path)
		}
	}()
	if len(tr.Blobs) > 0 {
		if err := backup.AddEnvironmentRefs(ctx, db, store, path, tr.Blobs); err != nil {
			return path, tr, err
		}
	}
	entry := backup.CatalogEntryFromResult(&backup.CreateResult{Path: path, Size: info.Size(), SHA256: manifest.Checksums.PayloadSHA256}, manifest)
	if err := backup.UpsertCatalogEntry(ctx, db, entry); err != nil {
		return path, tr, fmt.Errorf("catalog fetched bundle: %w", err)
	}
	registered = true
	return path, tr, nil
}

func failedNames(failed []string) []string {
	out := make([]string, 0, len(failed))
	for _, f := range failed {
		if i := strings.Index(f, ":"); i > 0 {
			out = append(out, f[:i])
		}
	}
	return out
}

// dropRemoteCopies deletes the off-site copies of bundles retention just
// removed, and their records. A destination that cannot be reached keeps its
// record, so the next rotation tries again.
func (s *Service) dropRemoteCopies(ctx context.Context, paths []string) {
	open := s.Destinations
	if open == nil {
		open = DBDestinations(s.DB)
	}
	for _, p := range paths {
		copies, err := CopiesOf(ctx, s.DB, p)
		if err != nil {
			continue
		}
		for _, c := range copies {
			dst, _, err := open(ctx, c.DestinationID)
			if err == nil {
				// The bundle, its refs object, and the layers no other
				// remote bundle still needs.
				_, err = offsite.DeleteBundle(ctx, dst, c.Key)
			}
			if err != nil && !errors.Is(err, ErrNotFound) {
				s.Logger.Warn("backup retention: remote copy not deleted", "bundle", p, "destination", c.DestinationID, "error", err)
				continue
			}
			if _, err := s.DB.ExecContext(ctx, `DELETE FROM backup_copies WHERE bundle_path = ? AND destination_id = ?`, p, c.DestinationID); err != nil {
				s.Logger.Warn("backup retention: copy record", "error", err)
			}
		}
	}
}
