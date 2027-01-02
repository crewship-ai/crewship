package episodic

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/jitter"
	"github.com/crewship-ai/crewship/internal/journal"
)

// Indexer watches the journal for high-value entries and writes their
// embeddings into journal_embeddings. It is deliberately selective; see
// types.shouldEmbed. Run as a background goroutine per workspace or
// globally — Start returns a cancel func, no external scheduler needed.
type Indexer struct {
	db       *sql.DB
	embedder Embedder
	logger   *slog.Logger
	poll     time.Duration
}

// NewIndexer constructs an indexer. poll is the sleep between sweeps
// looking for new embeddable entries; 30s is a reasonable default — too
// short hammers Ollama, too long leaves a recall blind window during
// active missions.
func NewIndexer(db *sql.DB, embedder Embedder, logger *slog.Logger, poll time.Duration) *Indexer {
	if poll <= 0 {
		poll = 30 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Indexer{db: db, embedder: embedder, logger: logger, poll: poll}
}

// Start runs the sweeper loop until ctx is cancelled. Each tick processes
// up to 64 unindexed embeddable entries and sleeps. The sweep is keyset-
// paginated via indexed_at exists check so the query stays efficient
// regardless of journal_entries size.
func (x *Indexer) Start(ctx context.Context) {
	// Kick off once immediately so tests and short-lived processes don't
	// have to wait a full interval. Only the ticker's phase is spread from the
	// other sweepers started at boot (#1891).
	x.sweepOnce(ctx, 64)
	if !jitter.Startup(ctx, x.poll) {
		return
	}
	ticker := time.NewTicker(x.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			x.sweepOnce(ctx, 64)
		}
	}
}

// IndexOne embeds a single journal entry right now. Used by hot path
// callers that want the embedding ready before the next recall —
// typically right after writing a summary.generated entry. Swallows
// shouldEmbed-false silently so callers can call it unconditionally.
func (x *Indexer) IndexOne(ctx context.Context, entry journal.Entry) error {
	if !x.qualifies(entry) {
		return nil
	}
	return x.index(ctx, entry)
}

// qualifies decides whether a specific Entry (not just a type) passes
// the selective-embedding filter. Types get a blanket yes/no from
// shouldEmbed; the conversation type is special-cased because only the
// ones that escalated should be indexed.
//
// refs["episodic"]=true is a bounded override: it can upgrade an entry
// whose type is in EmbeddableEntryTypes (e.g., a peer.conversation that
// didn't escalate) but it CANNOT force-index forbidden types
// (exec.output_chunk, container.metrics, network.*, file.*). This is
// the coding-guideline boundary — callers must not be able to persist
// embeddings for the high-volume low-signal corpus.
func (x *Indexer) qualifies(e journal.Entry) bool {
	if shouldEmbed(string(e.Type), string(e.Severity)) {
		return true
	}
	// Type must be on the allowlist for any override path to apply.
	typeAllowed := false
	for _, t := range EmbeddableEntryTypes {
		if string(e.Type) == t {
			typeAllowed = true
			break
		}
	}
	if !typeAllowed {
		return false
	}
	if e.Type == journal.EntryPeerConversation {
		// Hand-tagged by the refs flag, or the state ended in escalation.
		if v, ok := e.Refs["episodic"].(bool); ok && v {
			return true
		}
		if state, ok := e.Payload["state"].(string); ok && state == "escalated" {
			return true
		}
	}
	// refs.episodic=true as upgrade for allowlisted-but-severity-gated
	// types (e.g., an info-level keeper.decision an operator explicitly
	// wants remembered).
	if v, ok := e.Refs["episodic"].(bool); ok && v {
		return true
	}
	return false
}

// sweepOnce selects up to batch entries that (a) pass the type filter
// and (b) don't yet have an embeddings row, embeds them, and writes the
// vectors. Ollama failures are logged and the entry is skipped — we'll
// retry on the next sweep.
func (x *Indexer) sweepOnce(ctx context.Context, batch int) {
	// Build the IN (...) clause from EmbeddableEntryTypes so the coarse
	// SQL filter tracks shouldEmbed() as it evolves. Hard-coding the
	// list in two places would let the DB query and the Go refinement
	// drift, causing entries to be either silently skipped or re-
	// scanned every sweep forever.
	placeholders := strings.Repeat("?,", len(EmbeddableEntryTypes))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(EmbeddableEntryTypes)+1)
	for _, t := range EmbeddableEntryTypes {
		args = append(args, t)
	}
	args = append(args, batch)
	rows, err := x.db.QueryContext(ctx, `
		SELECT e.id, e.workspace_id, e.crew_id, e.agent_id, e.entry_type, e.severity, e.priority,
		       e.summary, e.payload, e.refs, e.ts, `+chataudience.ChatContentRecallSQL("e")+`
		  FROM journal_entries e
		  LEFT JOIN journal_embeddings em ON em.entry_id = e.id
		 WHERE em.entry_id IS NULL
		   AND e.entry_type IN (`+placeholders+`)
		 ORDER BY e.ts ASC, e.id ASC
		 LIMIT ?`, args...)
	if err != nil {
		x.logger.Warn("episodic: sweep query failed", "err", err)
		return
	}
	defer rows.Close()

	var pending []journal.Entry
	personal := map[string]bool{}
	for rows.Next() {
		var e journal.Entry
		var payloadStr, refsStr, tsStr, kind, sev, prio string
		var crewID, agentID sql.NullString
		var recallable bool
		if err := rows.Scan(&e.ID, &e.WorkspaceID, &crewID, &agentID, &kind, &sev, &prio,
			&e.Summary, &payloadStr, &refsStr, &tsStr, &recallable); err != nil {
			x.logger.Warn("episodic: scan row failed", "err", err)
			continue
		}
		e.CrewID = crewID.String
		e.AgentID = agentID.String
		e.Type = journal.EntryType(kind)
		e.Severity = journal.Severity(sev)
		e.Priority = journal.Priority(prio)
		// Parse payload + refs lazily — only the conversation path uses them.
		e.Payload = decodeJSONMap(payloadStr)
		e.Refs = decodeJSONMap(refsStr)
		personal[e.ID] = !recallable
		pending = append(pending, e)
	}
	if err := rows.Err(); err != nil {
		x.logger.Warn("episodic: sweep iteration failed", "err", err)
	}

	for _, e := range pending {
		// Text from a person's chat never becomes a vector: recall would not
		// return it anyway.
		if personal[e.ID] || !x.qualifies(e) {
			// Insert a tombstone embedding row so we don't reconsider this
			// entry on every sweep — but only if the type is in the coarse
			// filter. An empty vector with dim=0 serves as the marker.
			if _, err := x.db.ExecContext(ctx, `INSERT OR IGNORE INTO journal_embeddings
				(entry_id, workspace_id, crew_id, agent_id, model, dim, vector, indexed_at)
				VALUES (?, ?, ?, ?, '', 0, X'', datetime('now'))`,
				e.ID, e.WorkspaceID, nullable(e.CrewID), nullable(e.AgentID)); err != nil {
				x.logger.Warn("episodic: tombstone insert failed", "err", err, "entry", e.ID)
			}
			continue
		}
		if err := x.index(ctx, e); err != nil {
			x.logger.Warn("episodic: index failed", "err", err, "entry", e.ID)
		}
	}
}

// index runs the embedder and writes the row. Caller must have already
// confirmed qualifies(e) is true.
func (x *Indexer) index(ctx context.Context, e journal.Entry) error {
	text := e.Summary
	// Enrich with payload.question or payload.reason so the embedding
	// actually represents what the event was about, not just the
	// auto-generated summary line.
	if q, ok := e.Payload["question"].(string); ok && q != "" {
		text = text + " :: " + q
	}
	if r, ok := e.Payload["reason"].(string); ok && r != "" {
		text = text + " :: " + r
	}
	vec, err := x.embedder.Embed(ctx, text)
	if err != nil {
		return fmt.Errorf("embed: %w", err)
	}
	// Compute the baseline importance at embed time. It feeds into recall
	// as a cosine multiplier (see rankHits) and is later decayed + boosted
	// by the nightly DecayAndReinforce job. Using BaseImportance keeps the
	// calculation in one place so ops can reason about why a given hit
	// ranks where it does.
	importance := BaseImportance(e.Type, e.Severity, e.Priority)
	// UPSERT preserves both reinforcement signal AND the adjusted importance
	// on reindex. DecayAndReinforce writes back importance_score =
	// BASE × RecencyFactor × (1 + ReferenceBoost/8); if reindex overwrote
	// that with raw BaseImportance, a model roll or manual reindex would
	// silently undo every decay + reinforcement pass until the next
	// nightly job. Preserve the existing score — reindex doesn't change
	// what the entry is about, only which embedder produced the vector.
	_, err = x.db.ExecContext(ctx, `INSERT INTO journal_embeddings
		(entry_id, workspace_id, crew_id, agent_id, model, dim, vector, indexed_at,
		 importance_score, reference_count, last_referenced_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, datetime('now'), ?, 0, NULL)
		ON CONFLICT(entry_id) DO UPDATE SET
			workspace_id = excluded.workspace_id,
			crew_id = excluded.crew_id,
			agent_id = excluded.agent_id,
			model = excluded.model,
			dim = excluded.dim,
			vector = excluded.vector,
			indexed_at = excluded.indexed_at`,
		e.ID, e.WorkspaceID, nullable(e.CrewID), nullable(e.AgentID),
		x.embedder.Model(), x.embedder.Dim(), EncodeVector(vec), importance)
	if err != nil {
		return err
	}
	// Link similar entries so the Reachability metric has a graph to
	// walk and reflection prompts can surface neighbours. Best-effort
	// — a link failure doesn't invalidate the embed itself.
	if linkErr := LinkSimilarOnIndex(ctx, x.db, e.ID, e.WorkspaceID, e.CrewID, vec, 0.8); linkErr != nil {
		x.logger.Warn("episodic: link similar failed", "err", linkErr, "entry", e.ID)
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
