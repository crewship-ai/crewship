package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// JournalHandler serves the Crew Journal read API: paginated list and
// a Server-Sent Events stream for live timeline updates. Write path is
// exclusively internal via journal.Writer — nothing here accepts POST;
// entries come from backend code emitting scoped events.
type JournalHandler struct {
	db      *sql.DB
	logger  *slog.Logger
	journal journal.Emitter
}

// NewJournalHandler wires a handler around the database. The emitter is
// only used by priority-change audit writes; reads hit the table
// directly. Passing nil is allowed (noop) so existing call sites don't
// break.
func NewJournalHandler(db *sql.DB, logger *slog.Logger, j journal.Emitter) *JournalHandler {
	if j == nil {
		j = noopEmitter{}
	}
	return &JournalHandler{db: db, logger: logger, journal: j}
}

// List serves GET /api/v1/journal. Filters come from query params:
//
//	crew_id, agent_id, mission_id — scope narrows
//	entry_type=a,b,c — CSV of EntryType values
//	severity=a,b — CSV of Severity values
//	since=<RFC3339>, until=<RFC3339>
//	cursor=<opaque> — from a prior page's Next
//	limit=<N> — 1..500, default 100
func (h *JournalHandler) List(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusUnauthorized, "workspace required")
		return
	}

	q, err := h.journalQuery(r, workspaceID)
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := h.readOnce(r, &q); err != nil {
		h.logger.Error("journal reader lookup failed", "err", err)
		replyError(w, http.StatusInternalServerError, "journal list failed")
		return
	}
	entries, next, err := journal.List(r.Context(), h.db, q)
	if err != nil {
		if errors.Is(err, journal.ErrInvalidCursor) {
			replyError(w, http.StatusBadRequest, "bad cursor")
			return
		}
		h.logger.Error("journal list failed", "err", err)
		replyError(w, http.StatusInternalServerError, "journal list failed")
		return
	}

	surface := chataudience.SurfaceJournalList
	if q.FTSQuery != "" {
		surface = chataudience.SurfaceJournalSearch
	}
	if entries, err = h.releaseOnce(r, workspaceID, surface, entries); err != nil {
		h.logger.Error("journal list: release", "err", err)
		replyError(w, http.StatusInternalServerError, "journal list failed")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"entries":     costAwareEntries(r.Context(), entries),
		"next_cursor": next,
		"count":       len(entries),
	})
}

// releaseJournal keeps the entries the person may read now, without the text
// that is not theirs, and records the ones only their role opens; without that
// record nothing leaves. It is the last step before entries are used in an
// answer.
func releaseJournal(r *http.Request, release *chataudience.JournalRelease, workspaceID string, surface chataudience.Surface, entries []journal.Entry) ([]journal.Entry, error) {
	viewerID := ""
	if user := UserFromContext(r.Context()); user != nil {
		viewerID = user.ID
	}
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	readable, err := release.Read(r.Context(), workspaceID, viewerID, surface, ids)
	if err != nil {
		return nil, err
	}
	out := make([]journal.Entry, 0, len(entries))
	for _, e := range entries {
		withText, ok := readable[e.ID]
		if !ok {
			continue
		}
		if !withText {
			e = journal.WithholdText(e)
		}
		out = append(out, e)
	}
	return out, nil
}

func (h *JournalHandler) releaseOnce(r *http.Request, workspaceID string, surface chataudience.Surface, entries []journal.Entry) ([]journal.Entry, error) {
	release := chataudience.NewJournalRelease(h.db)
	defer release.Close()
	return releaseJournal(r, release, workspaceID, surface, entries)
}

// Stream serves GET /api/v1/journal/stream. Implements Server-Sent Events:
// the client subscribes once and receives new journal entries as they are
// written. Under the hood this wakes on the journal Writer's flush notify
// (see flushNotifier) and re-reads entries newer than the last-sent ID, with
// a 20s fallback tick as a safety net (#1411 — was an unconditional 1s poll
// per client). Using the journal table as the source rather than tapping the
// Writer directly keeps the stream recoverable across server restarts — if
// the connection drops, reconnecting with Last-Event-ID replays the missed
// window.
func (h *JournalHandler) Stream(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusUnauthorized, "workspace required")
		return
	}
	if !h.streamAuthorityCurrent(r, workspaceID) {
		replyError(w, http.StatusForbidden, "Journal stream unavailable with your access")
		return
	}
	q, err := h.journalQuery(r, workspaceID)
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}
	// `q.Limit` is left at the default; the seed loop and poll loop
	// each pick their own batch size below (seedPageSize for the
	// resume gap walk, 100 for live polls).

	flusher, ok := w.(http.Flusher)
	if !ok {
		replyError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // nginx: don't buffer

	// Last-Event-ID resume: SSE clients (browsers and our CLI) send the
	// last successfully-seen entry id back when they reconnect after a
	// drop. Honour it by looking the entry up so we know its ts, then
	// seed every row strictly newer than that watermark — paging if a
	// long disconnect produced more than one batch's worth of gap. If
	// lookup fails (id from another tenant, expired row, malformed)
	// fall through to the regular full seed so the stream still
	// produces useful output rather than silently truncating.
	resumeID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	// Watermark uses time.Time + id pair throughout. A prior version
	// kept the timestamp as an RFC3339Nano string and compared
	// lexically; that breaks when one side strips trailing-zero
	// fractional seconds (`Z` instead of `.000Z`) because the formats
	// then sort against each other inconsistently. time.Before/After
	// compares on the underlying instant regardless of how it was
	// originally serialised.
	var (
		lastSeenTime time.Time
		lastSeenID   string
		hasWatermark bool
	)
	if resumeID != "" {
		viewerID := ""
		if user := UserFromContext(r.Context()); user != nil {
			viewerID = user.ID
		}
		allowed, accessErr := chataudience.CanReadDecisionJournal(r.Context(), h.db, workspaceID, resumeID, viewerID)
		if accessErr == nil && allowed {
			if resumed, lookupErr := journal.Get(r.Context(), h.db, workspaceID, resumeID); lookupErr == nil && resumed != nil {
				lastSeenTime = resumed.TS.UTC()
				lastSeenID = resumed.ID
				hasWatermark = true
			} else if lookupErr != nil {
				h.logger.Warn("journal stream resume lookup failed", "err", lookupErr)
			}
		}
	}

	// Seed with a replay of the most recent N events so a fresh client
	// paints the full current view before switching to live updates.
	// On a Last-Event-ID resume the client already has the older
	// history, so the seed is the gap between resumeID and now —
	// paged so a disconnect that missed >seedPageSize entries doesn't
	// drop the older end of the gap on the floor.
	//
	// Paging walks newest-first via the keyset Cursor (advancing the
	// watermark via Since would land us back on the newest page every
	// iteration because List is ordered DESC). Pages are collected
	// then emitted in chronological order so the client timeline
	// appends in the right direction across page boundaries.
	// Every entry is decided again right before it is written, because a right
	// can be lost while a batch is on its way.
	release := chataudience.NewJournalRelease(h.db)
	defer release.Close()

	const seedPageSize = 50
	const maxSeedPages = 10 // 500-entry replay ceiling per resume
	seedQuery := q
	if hasWatermark {
		seedQuery.Since = lastSeenTime
	}
	seedQuery.Limit = seedPageSize
	seedQuery.Cursor = ""
	// Fresh clients (no Last-Event-ID) get a single seedPageSize
	// batch — same as the pre-paging contract, so a brand-new tab
	// doesn't flood with up-to-500 historical rows. Resume clients
	// page through the gap up to maxSeedPages.
	pageBudget := 1
	if hasWatermark {
		pageBudget = maxSeedPages
	}
	collected := make([]journal.Entry, 0, seedPageSize)
	hitCeiling := false
	for page := 0; page < pageBudget; page++ {
		entries, nextCursor, err := journal.List(r.Context(), h.db, seedQuery)
		if err != nil {
			// Don't abort the stream on a transient seed failure —
			// the poll loop below can still carry live traffic once
			// the DB recovers.
			h.logger.Warn("journal stream seed failed", "err", err, "page", page)
			break
		}
		collected = append(collected, entries...)
		// nextCursor is empty when journal.List returned fewer than
		// the limit (last page). No more pages to walk.
		if nextCursor == "" {
			break
		}
		seedQuery.Cursor = nextCursor
		// Last iteration that didn't break early — there are still
		// older entries beyond the cap. Only treated as a ceiling
		// hit when the caller asked for the full resume budget;
		// fresh clients deliberately stop after one page.
		if hasWatermark && page == pageBudget-1 {
			hitCeiling = true
		}
	}
	if hitCeiling {
		// 500 rows is a deliberate ceiling on resume replay so a
		// week-long disconnect doesn't synchronously stream a million
		// rows on reconnect. Log at warn so operators can spot
		// chronic over-the-cap clients (likely indicates a stuck poll
		// loop or a UI bug holding a stale Last-Event-ID).
		h.logger.Warn("journal stream seed hit replay ceiling — older gap entries truncated",
			"workspace_id", workspaceID,
			"resume_id", resumeID,
			"max_rows", seedPageSize*maxSeedPages)
	}
	// `collected` is newest-first across all pages. Emit reversed so
	// the client sees them in chronological order. Filter out the
	// resume id itself plus anything strictly older — the >= bound in
	// `Since` is inclusive of the watermark instant, so the resume
	// row would otherwise echo back to the client.
	for i := len(collected) - 1; i >= 0; i-- {
		e := collected[i]
		ts := e.TS.UTC()
		if hasWatermark {
			if ts.Before(lastSeenTime) {
				continue
			}
			if ts.Equal(lastSeenTime) && e.ID <= lastSeenID {
				continue
			}
		}
		if !h.streamAuthorityCurrent(r, workspaceID) {
			return
		}
		if !auth.StreamCredentialCurrent(r.Context()) {
			return
		}
		current, err := releaseJournal(r, release, workspaceID, chataudience.SurfaceJournalStream, []journal.Entry{e})
		if err != nil {
			h.logger.Error("journal stream: release", "err", err)
			return
		}
		if len(current) == 0 {
			continue
		}
		writeSSEEvent(r.Context(), w, "entry", current[0])
		lastSeenTime = ts
		lastSeenID = e.ID
		hasWatermark = true
	}
	flusher.Flush()

	// Watermark is the compound (ts, id) of the last emitted entry so a
	// burst of entries sharing a millisecond timestamp isn't partially
	// skipped on the next poll — a timestamp-only watermark would drop
	// every entry with the same ts as the last one we saw. The DB
	// ORDER BY (ts DESC, id DESC) in journal.List guarantees the tie-
	// breaker is deterministic.
	if !hasWatermark {
		// Brand-new client (no Last-Event-ID) and the seed slice was
		// empty — start the live tail from "now" so the next poll
		// produces fresh entries rather than re-emitting history.
		lastSeenTime = time.Now().UTC()
	}

	// Event-driven polling (#1411): if the wired emitter exposes Notify (the
	// production journal.Writer does), wake immediately after a batch
	// commits instead of waiting up to a full tick. notifyCh is nil when the
	// emitter doesn't support it (e.g. noopEmitter in tests) — a nil channel
	// blocks forever in select, so the stream just falls back to the slow
	// tick below, same as before this change.
	var notifyCh <-chan struct{}
	if n, ok := h.journal.(flushNotifier); ok {
		notifyCh = n.Notify()
	}
	// Slow fallback tick: a safety net in case a Notify wake is ever missed
	// (e.g. the emitter swapped mid-stream) or unsupported. 1s→20s since
	// Notify now carries the common case — was every connected client
	// polling every second regardless of activity (#1411 audit).
	fallback := time.NewTicker(20 * time.Second)
	defer fallback.Stop()
	// Heartbeat every 15s to keep proxies from closing the connection
	// as idle. SSE comments (": heartbeat\n\n") don't surface to the
	// client handler but keep the TCP connection warm.
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	poll := func() bool {
		if !h.streamAuthorityCurrent(r, workspaceID) {
			return false
		}
		pq := q
		pq.Since = lastSeenTime
		pq.Cursor = ""
		pq.Limit = 100
		rows, _, err := journal.List(r.Context(), h.db, pq)
		if err != nil {
			h.logger.Warn("journal stream poll failed", "err", err)
			return true
		}
		// Emit oldest first so the client timeline appends in order.
		for i := len(rows) - 1; i >= 0; i-- {
			e := rows[i]
			ts := e.TS.UTC()
			// Skip entries the client has already seen, tied by
			// id when ts matches so burst-within-ms doesn't drop
			// rows. id comparison is stable because the journal
			// IDs are time-ordered hex tokens. Comparing on
			// time.Time directly avoids the variable-width
			// RFC3339Nano string sort (no fractional vs. .000
			// quirks).
			if ts.Before(lastSeenTime) || (ts.Equal(lastSeenTime) && e.ID <= lastSeenID) {
				continue
			}
			if !h.streamAuthorityCurrent(r, workspaceID) {
				return false
			}
			if !auth.StreamCredentialCurrent(r.Context()) {
				return false
			}
			current, err := releaseJournal(r, release, workspaceID, chataudience.SurfaceJournalStream, []journal.Entry{e})
			if err != nil {
				h.logger.Error("journal stream: release", "err", err)
				return false
			}
			if len(current) == 0 {
				continue
			}
			writeSSEEvent(r.Context(), w, "entry", current[0])
			lastSeenTime = ts
			lastSeenID = e.ID
		}
		flusher.Flush()
		return true
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if !h.streamAuthorityCurrent(r, workspaceID) {
				return
			}
			if !auth.StreamCredentialCurrent(r.Context()) {
				return
			}
			_, _ = fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		case <-notifyCh:
			if !poll() {
				return
			}
			if n, ok := h.journal.(flushNotifier); ok {
				notifyCh = n.Notify() // single-use channel — re-subscribe
			}
		case <-fallback.C:
			if !poll() {
				return
			}
		}
	}
}

// flushNotifier is an optional capability journal.Emitter implementations
// may satisfy (the production journal.Writer does) to let the SSE stream
// wake on new data instead of only polling on a fixed tick. Deliberately not
// part of the journal.Emitter interface itself — that would force every
// Emitter (including test doubles) to implement it.
type flushNotifier interface {
	Notify() <-chan struct{}
}

// parseJournalQuery turns URL query params into a journal.Query.
// Returns an error describing the first bad input so the handler can
// respond 400 with a useful message.
//
// Supported params (all optional, all CSV where multi-valued):
//
//	crew_id           single crew filter
//	agent_id          single agent filter
//	crew_ids          multi-value crew filter — CSV, takes precedence over crew_id
//	agent_ids         multi-value agent filter — CSV, takes precedence over agent_id
//	mission_id        narrow to a single mission
//	trace_id          narrow to a single run (trace_id == run_id)
//	entry_type        CSV of EntryType values to include
//	exclude_entry_type CSV of EntryType values to exclude (NOT IN)
//	severity          CSV of Severity values
//	actor_type        CSV of ActorType values (agent|user|system|keeper|sidecar|orchestrator)
//	priority          CSV of Priority values (normal|high|pin|permanent)
//	since, until      RFC3339 bounds
//	cursor, limit     pagination
//	q                 free-text search (FTS5)
//
// crew_id / agent_id (and their CSV counterparts) are taken verbatim
// here; names and slugs are turned into ids afterwards by
// resolveJournalRefs, which needs a database. Read handlers should go
// through (*JournalHandler).journalQuery rather than calling this
// directly so they never skip that step.
func parseJournalQuery(r *http.Request, workspaceID string) (journal.Query, error) {
	qs := r.URL.Query()
	q := journal.Query{
		WorkspaceID: workspaceID,
		CrewID:      qs.Get("crew_id"),
		AgentID:     qs.Get("agent_id"),
		MissionID:   qs.Get("mission_id"),
		TraceID:     qs.Get("trace_id"),
		// run_id answers "everything that happened during this run",
		// whichever engine ran it — see journal.Query.RunID. trace_id
		// alone reaches ad-hoc agent runs only; routine runs correlate
		// via actor_id and payload.run_id instead.
		RunID:  qs.Get("run_id"),
		Cursor: qs.Get("cursor"),
	}
	if v := qs.Get("crew_ids"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				q.CrewIDs = append(q.CrewIDs, s)
			}
		}
	}
	if v := qs.Get("agent_ids"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				q.AgentIDs = append(q.AgentIDs, s)
			}
		}
	}
	if v := qs.Get("entry_type"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				q.Types = append(q.Types, journal.EntryType(s))
			}
		}
	}
	if v := qs.Get("exclude_entry_type"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				q.ExcludeTypes = append(q.ExcludeTypes, journal.EntryType(s))
			}
		}
	}
	if v := qs.Get("severity"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				q.Severities = append(q.Severities, journal.Severity(s))
			}
		}
	}
	if v := qs.Get("actor_type"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				q.ActorTypes = append(q.ActorTypes, journal.ActorType(s))
			}
		}
	}
	if v := qs.Get("priority"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				p := journal.Priority(s)
				if !journal.ValidPriority(p) {
					return q, fmt.Errorf("priority must be one of normal|high|pin|permanent (got %q)", s)
				}
				q.Priorities = append(q.Priorities, p)
			}
		}
	}
	if v := qs.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return q, fmt.Errorf("bad since: %w", err)
		}
		q.Since = t
	}
	if v := qs.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return q, fmt.Errorf("bad until: %w", err)
		}
		q.Until = t
	}
	if v := qs.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			return q, fmt.Errorf("limit must be 1..500")
		}
		q.Limit = n
	}
	// Free-text search via FTS5 (?q=…). Trimmed and rejected with 400
	// when over 200 chars rather than silently truncated — silent
	// truncation can drop the meaningful tail of the query and surprise
	// the caller with seemingly unrelated matches. journal.fts5Query
	// then tokenises it: terms AND together in any order, the last one
	// prefix-matches, and per-term quoting keeps FTS5 operators inside
	// the input literal.
	if v := qs.Get("q"); v != "" {
		v = strings.TrimSpace(v)
		const maxFTSQuery = 200
		if len(v) > maxFTSQuery {
			return q, fmt.Errorf("q parameter exceeds %d characters", maxFTSQuery)
		}
		q.FTSQuery = v
	}
	return q, nil
}

// journalQuery parses the request's filters and then resolves any
// human-typed crew/agent references into ids. Every read handler uses
// it, so the three surfaces (list, stream, count) can never disagree
// about what `agent_id=morgan` means.
func (h *JournalHandler) journalQuery(r *http.Request, workspaceID string) (journal.Query, error) {
	q, err := parseJournalQuery(r, workspaceID)
	if err != nil {
		return q, err
	}
	q.SourceAudienceSQL = chataudience.DecisionJournalReadSQL
	viewerID := ""
	if user := UserFromContext(r.Context()); user != nil {
		viewerID = user.ID
	}
	q.SourceAudienceArgs = chataudience.DecisionJournalReadArgs(viewerID)
	q.WithheldTextSQL, q.WithheldTextArgs = chataudience.JournalTextWithheldSQL, chataudience.JournalTextWithheldArgs(viewerID)
	h.resolveJournalRefs(r.Context(), &q)
	return q, nil
}

// readOnce settles before a single read whether its reader reads everything. The
// statement that decides it per entry is long, and SQLite needs more time to
// prepare it than to answer. A stream lives longer than a role may, so it keeps
// asking.
func (h *JournalHandler) readOnce(r *http.Request, q *journal.Query) error {
	viewerID := ""
	if user := UserFromContext(r.Context()); user != nil {
		viewerID = user.ID
	}
	all, err := chataudience.ReadsJournal(r.Context(), h.db, q.WorkspaceID, viewerID)
	if err != nil || !all {
		return err
	}
	q.SourceAudienceSQL, q.SourceAudienceArgs = chataudience.DecisionJournalEntrySQL, chataudience.DecisionJournalEntryArgs(viewerID)
	q.WithheldTextSQL, q.WithheldTextArgs = "", nil
	return nil
}

// resolveJournalRefs rewrites the crew/agent filters so they accept what
// a human actually types. `agent_id` and `crew_id` were bound straight
// into a SQL equality on the id column, which made the journal search
// box's own placeholder example (`agent:viktor`) and
// `crewship journal --agent morgan` return zero rows — a name is not an
// id (#2206). Each reference is now matched against id, slug and
// (case-insensitively) display name within the caller's workspace.
//
// Three deliberate choices:
//
//   - A reference that resolves to nothing is left exactly as typed, so
//     it still filters on the id column. That keeps ids whose entity row
//     is gone — hard-deleted, or soft-deleted long after the entries
//     were written — pointing at their history, and keeps a typo
//     unmatchable instead of silently widening to the whole workspace.
//   - Display names are not unique (only slug is, per workspace), so an
//     ambiguous name resolves to *every* match via the IN-clause form
//     rather than an arbitrary single row.
//   - Resolution is workspace-scoped, so one tenant's agent name can
//     never resolve to another tenant's id.
//
// Failures are swallowed: a lookup that errors leaves the query filtering
// on the raw reference, which is the pre-#2206 behaviour. A journal read
// is not worth 500-ing over a name that could not be looked up.
func (h *JournalHandler) resolveJournalRefs(ctx context.Context, q *journal.Query) {
	if h.db == nil {
		return
	}
	if ids := h.resolveEntityRefs(ctx, "agents", q.WorkspaceID, journalRefs(q.AgentID, q.AgentIDs)); ids != nil {
		q.AgentID, q.AgentIDs = "", ids
	}
	if ids := h.resolveEntityRefs(ctx, "crews", q.WorkspaceID, journalRefs(q.CrewID, q.CrewIDs)); ids != nil {
		q.CrewID, q.CrewIDs = "", ids
	}
	// `mission_id` takes the issue identifier (ENG-4) as well as the id —
	// the issue page and `crewship journal --mission` both have the
	// identifier on hand. Same rule as agents and crews: unresolved stays
	// as typed and matches nothing.
	q.MissionID = resolveMissionRef(ctx, h.db, q.WorkspaceID, q.MissionID)
}

// journalRefs flattens the single- and multi-valued forms of a filter
// into one slice, mirroring journal.Query's own precedence (the plural
// field wins when set).
func journalRefs(single string, multi []string) []string {
	if len(multi) > 0 {
		return multi
	}
	if single != "" {
		return []string{single}
	}
	return nil
}

// resolveEntityRefs maps each reference to the ids it names in `table`
// (which must be "agents" or "crews" — never user input). Returns nil
// when there is nothing to resolve or the lookup fails, meaning "leave
// the query alone".
func (h *JournalHandler) resolveEntityRefs(ctx context.Context, table, workspaceID string, refs []string) []string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]string, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		matches, err := h.lookupEntityRef(ctx, table, workspaceID, ref)
		if err != nil {
			h.logger.Warn("journal: resolving filter reference failed",
				"table", table, "err", err)
			return nil
		}
		if len(matches) == 0 {
			// Unresolvable: keep it as typed so a bare id (or a typo)
			// behaves exactly as it did before.
			matches = []string{ref}
		}
		for _, id := range matches {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

// lookupEntityRef returns the ids in workspaceID whose id, slug or name
// matches ref. An exact id match short-circuits everything else so a
// real id is never widened by an unrelated row that happens to be named
// like it.
func (h *JournalHandler) lookupEntityRef(ctx context.Context, table, workspaceID, ref string) ([]string, error) {
	// The table name is interpolated, so it is checked against a literal
	// allowlist here rather than trusted from the call site.
	switch table {
	case "agents", "crews":
	default:
		return nil, fmt.Errorf("journal: unsupported lookup table %q", table)
	}
	// LIMIT bounds the widening: a name shared by more entities than this
	// is not a filter anyone meant to express.
	// #nosec G202 -- table comes from the allowlist above, never user input.
	query := `SELECT id, id = ? AS exact FROM ` + table + `
		WHERE workspace_id = ? AND deleted_at IS NULL
		  AND (id = ? OR lower(slug) = lower(?) OR lower(name) = lower(?))
		ORDER BY exact DESC
		LIMIT 100`
	rows, err := h.db.QueryContext(ctx, query, ref, workspaceID, ref, ref, ref)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		var exact bool
		if err := rows.Scan(&id, &exact); err != nil {
			return nil, err
		}
		if exact {
			return []string{id}, nil
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Get serves GET /api/v1/journal/{id}. Returns a single entry,
// scoped to the caller's workspace. Cross-tenant IDs return 404 with
// the same shape as "not found" so existence is not leaked across
// workspace boundaries — same contract every other read handler in
// this package follows.
func (h *JournalHandler) Get(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusUnauthorized, "workspace required")
		return
	}
	entryID := r.PathValue("id")
	if entryID == "" {
		replyError(w, http.StatusBadRequest, "entry id required")
		return
	}

	viewerID := ""
	if user := UserFromContext(r.Context()); user != nil {
		viewerID = user.ID
	}
	entry, err := journal.Read(r.Context(), h.db, journal.Query{WorkspaceID: workspaceID,
		SourceAudienceSQL: chataudience.DecisionJournalReadSQL, SourceAudienceArgs: chataudience.DecisionJournalReadArgs(viewerID),
		WithheldTextSQL: chataudience.JournalTextWithheldSQL, WithheldTextArgs: chataudience.JournalTextWithheldArgs(viewerID),
	}, entryID)
	if err != nil {
		h.logger.Error("journal get failed", "err", err, "entry_id", entryID)
		replyError(w, http.StatusInternalServerError, "journal get failed")
		return
	}
	if entry == nil {
		replyError(w, http.StatusNotFound, "entry not found")
		return
	}
	released, err := h.releaseOnce(r, workspaceID, chataudience.SurfaceJournalEntry, []journal.Entry{*entry})
	if err != nil {
		h.logger.Error("journal get: release", "err", err, "entry_id", entryID)
		replyError(w, http.StatusInternalServerError, "journal get failed")
		return
	}
	if len(released) == 0 {
		replyError(w, http.StatusNotFound, "entry not found")
		return
	}
	// Reuse the list serializer so single-entry shape stays identical to
	// the array form a client just paged through. The slice form is the
	// only one that survived as the canonical serialiser.
	writeJSON(w, http.StatusOK, costAwareEntries(r.Context(), released)[0])
}

// Count serves GET /api/v1/journal/count. Returns the number of
// entries matching the same query parameters as List, ignoring cursor
// and limit. It stops at journal.CountLimit and then says capped. The
// UI uses this to render result-set badges that stay
// honest under filter changes — without it the only way to know the
// total was to page through every entry.
func (h *JournalHandler) Count(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusUnauthorized, "workspace required")
		return
	}
	// Strip pagination params from the request URL before parsing so a
	// stray `?limit=999` or malformed `?cursor=…` doesn't 400 a count
	// request that has no use for either. parseJournalQuery validates
	// `limit` against 1..500 and decodes `cursor` strictly — neither
	// bound is meaningful when the answer is a single integer over the
	// full result set.
	stripped := r.Clone(r.Context())
	if rawQ := stripped.URL.Query(); rawQ.Has("limit") || rawQ.Has("cursor") {
		rawQ.Del("limit")
		rawQ.Del("cursor")
		// URL.Query() returns a copy; re-encode onto a clone of the URL
		// so the rest of the handler stack still sees the unmodified
		// request if anything were to read it later.
		newURL := *stripped.URL
		newURL.RawQuery = rawQ.Encode()
		stripped.URL = &newURL
	}

	q, err := h.journalQuery(stripped, workspaceID)
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := h.readOnce(r, &q); err != nil {
		h.logger.Error("journal reader lookup failed", "err", err)
		replyError(w, http.StatusInternalServerError, "journal count failed")
		return
	}
	n, err := journal.Count(r.Context(), h.db, q)
	if err != nil {
		h.logger.Error("journal count failed", "err", err)
		replyError(w, http.StatusInternalServerError, "journal count failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": min(n, journal.CountLimit), "capped": n > journal.CountLimit})
}

// Spend serves GET /api/v1/journal/spend — the #1404 cost rollup.
// OWNER/ADMIN only (#3590).
// Query params:
//
//	window=24h|7d|30d — default 24h
//	top=<N> — bounds top_routines/top_runs, default 5, clamped to 1..50
func (h *JournalHandler) Spend(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusUnauthorized, "workspace required")
		return
	}
	if !requireSpendReader(w, r) {
		return
	}

	// Same explicit-reject convention as RunHandler.Insights: an unknown
	// window value is a caller typo, not something to silently default.
	windowRaw := r.URL.Query().Get("window")
	if windowRaw == "" {
		windowRaw = "24h"
	}
	window := journal.RunInsightsWindow(windowRaw)
	switch window {
	case journal.RunWindow24h, journal.RunWindow7d, journal.RunWindow30d:
	default:
		replyError(w, http.StatusBadRequest, "window must be one of: 24h, 7d, 30d")
		return
	}

	topN := 5
	if raw := r.URL.Query().Get("top"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 50 {
			replyError(w, http.StatusBadRequest, "top must be an integer between 1 and 50")
			return
		}
		topN = n
	}

	res, err := journal.Spend(r.Context(), h.db, workspaceID, window, topN)
	if err != nil {
		h.logger.Error("journal spend failed", "err", err)
		replyError(w, http.StatusInternalServerError, "journal spend failed")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// SetPriority serves POST /api/v1/journal/{id}/priority. Body:
//
//	{"priority": "permanent|high|pin|normal", "reason": "..."}
//
// Requires OWNER or ADMIN role. The priority marker feeds the
// consolidator (permanent → immediate rule extraction, pin → snapshot
// to pins.md) and the compactor (permanent → never deleted). Agents
// themselves cannot call this endpoint — it's strictly operator
// curation, so the role gate is load-bearing, not cosmetic.
func (h *JournalHandler) SetPriority(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusUnauthorized, "workspace required")
		return
	}
	role := RoleFromContext(r.Context())
	if role != "OWNER" && role != "ADMIN" {
		replyError(w, http.StatusForbidden, "priority edit requires OWNER or ADMIN")
		return
	}
	entryID := r.PathValue("id")
	if entryID == "" {
		replyError(w, http.StatusBadRequest, "entry id required")
		return
	}

	var body struct {
		Priority string `json:"priority"`
		Reason   string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	prio := journal.Priority(body.Priority)
	if !journal.ValidPriority(prio) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "priority must be one of: normal, high, pin, permanent",
		})
		return
	}

	// Entry must exist in the caller's workspace. Using journal.Get
	// here matches how every other read handler does the cross-tenant
	// check — same 404 shape as "no such entry".
	existing, err := journal.Get(r.Context(), h.db, workspaceID, entryID)
	if err != nil {
		h.logger.Error("journal priority: get", "err", err, "entry_id", entryID)
		replyError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	actorID := ""
	if u := UserFromContext(r.Context()); u != nil {
		actorID = u.ID
	}
	// An entry the caller may not read does not exist for them.
	readable, err := chataudience.CanReadDecisionJournal(r.Context(), h.db, workspaceID, entryID, actorID)
	if err != nil {
		h.logger.Error("journal priority: reader", "err", err, "entry_id", entryID)
		replyError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if existing == nil || !readable {
		replyError(w, http.StatusNotFound, "entry not found")
		return
	}

	// #1369: `priority` is deliberately OUTSIDE the journal hash-chain (the chain
	// commits to the immutable priority_at_emit) precisely so this authorised edit
	// cannot break verification. That freedom is paid for here: every edit MUST
	// append to journal_entry_priorities in the SAME transaction as the UPDATE,
	// because verification reconciles the live value against priority_at_emit plus
	// that ledger. An update with no ledger row is indistinguishable from a raw
	// DB-level flip — which is exactly what VerifyChain now reports as tampering.
	//
	// Hence: FATAL, not best-effort. Committing the column change without its
	// ledger row would make an operator's own legitimate action show up as
	// tampering on the next `crewship journal verify`.
	//
	// The scoped UPDATE keeps workspace_id in the WHERE clause — the tenant
	// isolation boundary for writes. Dropping it would let a caller flip a foreign
	// workspace's priority via a stolen ID.
	affected, err := h.recordPriorityChange(r.Context(), workspaceID, entryID,
		string(prio), body.Reason, actorID)
	if err != nil {
		h.logger.Error("journal priority: update", "err", err, "entry_id", entryID)
		replyError(w, http.StatusInternalServerError, "update failed")
		return
	}
	if affected == 0 {
		replyError(w, http.StatusNotFound, "entry not found")
		return
	}

	// Durable audit trail. Priority is a load-bearing marker (permanent
	// entries are never compacted; pins land in curated pins.md) so a
	// silent UPDATE would hide who upgraded or downgraded what, and why.
	// The reason body field is captured here — otherwise it was purely
	// echoed back in the response and evaporated.
	// This chained entry is also the cross-check on the ledger above: a fabricated
	// journal_entry_priorities row with no matching memory.priority_changed entry
	// in the keyed chain is detectable by comparing the two.
	if _, emitErr := h.journal.Emit(r.Context(), journal.Entry{
		WorkspaceID: workspaceID,
		CrewID:      existing.CrewID,
		AgentID:     existing.AgentID,
		MissionID:   existing.MissionID,
		Type:        journal.EntryMemoryPriorityChanged,
		ActorType:   journal.ActorUser,
		ActorID:     actorID,
		Severity:    journal.SeverityNotice,
		Summary: fmt.Sprintf("priority: %s → %s on %s",
			existing.Priority, prio, entryID),
		Payload: map[string]any{
			"target_entry_id":   entryID,
			"target_entry_type": string(existing.Type),
			"previous_priority": string(existing.Priority),
			"new_priority":      string(prio),
			"reason":            body.Reason,
		},
		Refs: map[string]any{
			"parent_entry_id": entryID,
		},
	}); emitErr != nil {
		// The UPDATE already happened; audit-emit failure is best-effort.
		h.logger.Warn("journal priority: audit emit failed", "err", emitErr, "entry_id", entryID)
	}

	out := map[string]any{
		"id":       entryID,
		"priority": string(prio),
		"reason":   body.Reason,
		"previous": string(existing.Priority),
	}
	if prio == journal.PriorityPin || prio == journal.PriorityPermanent {
		shared, err := chataudience.JournalText{WorkspaceID: workspaceID, EntryType: string(existing.Type),
			TraceID: existing.TraceID, MissionID: existing.MissionID, Refs: existing.Refs, Payload: existing.Payload, Summary: existing.Summary}.IsWorkspaceWide(r.Context(), h.db)
		if err != nil {
			h.logger.Warn("journal priority: read chat audience", "err", err, "entry_id", entryID)
		}
		if err != nil || !shared {
			out["notice"] = "The marker is saved, but this text comes from a person's chat, so it is not copied to the crew's memory. The whole crew reads that."
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// recordPriorityChange flips journal_entries.priority and appends the change to
// the append-only journal_entry_priorities ledger, atomically (#1369).
//
// Returns the number of journal_entries rows affected, so the caller can keep its
// 404-on-zero behaviour. The ledger row is only written when the UPDATE matched,
// so a 404 leaves no phantom history.
//
// The ledger seq comes from a subquery in the INSERT rather than a read-then-write,
// so concurrent edits cannot collide on it.
//
// previous_priority is read INSIDE this transaction, immediately before the
// UPDATE — it is deliberately NOT taken from the caller. The handler's
// `journal.Get` happened before this transaction opened, so two concurrent
// SetPriority calls on the same entry would both see the same stale value; each
// would then commit a ledger row claiming to start from it, and the second row
// would not chain from the first row's result. VerifyChain's reconciliation walks
// exactly that chain, so it would report tampering on two legitimate, sequential,
// authorised edits — precisely the false positive this whole feature exists to
// remove. UNIQUE(entry_id, seq) does not help: the seq subquery runs inside the
// transaction and hands the second writer a valid seq 2; only the
// previous_priority would be wrong.
func (h *JournalHandler) recordPriorityChange(
	ctx context.Context,
	workspaceID, entryID, next, reason, actorID string,
) (int64, error) {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("journal priority: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful Commit

	// The authoritative pre-edit value, serialized with the UPDATE below.
	var previous string
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(priority, 'normal') FROM journal_entries WHERE id = ? AND workspace_id = ?`,
		entryID, workspaceID).Scan(&previous); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Wrong workspace, or the entry is gone. Commit nothing; the caller
			// turns 0 into a 404.
			return 0, nil
		}
		return 0, fmt.Errorf("journal priority: read current: %w", err)
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE journal_entries SET priority = ? WHERE id = ? AND workspace_id = ?`,
		next, entryID, workspaceID)
	if err != nil {
		return 0, fmt.Errorf("journal priority: update: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("journal priority: rows affected: %w", err)
	}
	if affected == 0 {
		// Nothing matched (wrong workspace, or the entry is gone). Commit nothing.
		return 0, nil
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO journal_entry_priorities
			(id, entry_id, workspace_id, seq, previous_priority, priority, reason, set_by, set_at)
		VALUES (?, ?, ?,
			(SELECT COALESCE(MAX(seq), 0) + 1 FROM journal_entry_priorities WHERE entry_id = ?),
			?, ?, NULLIF(?,''), NULLIF(?,''), ?)`,
		generateCUID(), entryID, workspaceID, entryID,
		previous, next, reason, actorID,
		// set_at records the ordering of successive operator edits, so it goes
		// through tsformat: a truncated fractional second is not fixed-width and
		// can sort two edits inside the same second the wrong way round.
		tsformat.Format(time.Now())); err != nil {
		return 0, fmt.Errorf("journal priority: append change ledger: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("journal priority: commit: %w", err)
	}
	return affected, nil
}

// serializeEntries turns the journal.Entry slice into a JSON-friendly
// shape. The TS field becomes an RFC3339Nano string so the UI can
// parse with the built-in Date constructor.
func serializeEntries(entries []journal.Entry) []map[string]any {
	// Single source of truth: journal.SerializeEntries produces the exact
	// wire shape the WS journal bridge also emits, so an SSE `entry` frame
	// and a WS `journal.entry` frame are identical (both parse against the
	// one frontend journalEntrySchema). See internal/journal/serialize.go.
	return journal.SerializeEntries(entries)
}

// writeSSEEvent frames one journal entry as an SSE message. Uses the
// entry's ID as the SSE event ID so the client's automatic Last-Event-ID
// handling lets reconnects skip already-seen rows.
func writeSSEEvent(ctx context.Context, w http.ResponseWriter, eventType string, e journal.Entry) {
	payload := costAwareEntries(ctx, []journal.Entry{e})[0]
	data, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", e.ID, eventType, data)
}

// The opening middleware authenticates the credential; every emitted batch and
// entry still needs current account, workspace and account-wide Guest authority.
func (h *JournalHandler) streamAuthorityCurrent(r *http.Request, workspace string) bool {
	if !auth.StreamCredentialCurrent(r.Context()) {
		return false
	}
	user := UserFromContext(r.Context())
	if user == nil {
		return false
	}
	var allowed bool
	err := h.db.QueryRowContext(r.Context(), `SELECT EXISTS(
 SELECT 1 FROM workspace_members m
 JOIN users u ON u.id=m.user_id AND u.suspended_at IS NULL
 JOIN workspaces w ON w.id=m.workspace_id AND w.deleted_at IS NULL
 WHERE m.workspace_id=? AND m.user_id=? AND m.access_mode='trusted'
 AND NOT EXISTS(SELECT 1 FROM workspace_members other WHERE other.user_id=m.user_id AND other.access_mode='restricted'))`, workspace, user.ID).Scan(&allowed)
	return err == nil && allowed
}
