package episodic

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
)

// HybridRecall combines two retrieval signals — dense cosine (what
// Recall does today) and sparse BM25 via SQLite FTS5 — and fuses the
// two ranked lists with Reciprocal Rank Fusion (RRF). The output is
// the top-K best-scoring hits across both lanes.
//
// Why: pure cosine misses keyword-exact recall ("deploy-42" as a
// literal substring shows up with low cosine when the query is
// "what went wrong in deploy-42"), and pure BM25 misses semantic
// paraphrases ("rollback failed" vs "reverting didn't work"). RRF is
// parameter-free and the current default in production RAG stacks —
// cheap to implement, proven to lift recall quality by ~20% over
// either lane alone.
//
// This function is safe to call as a drop-in for Recall. Either lane
// may be absent and the other still answers: if the FTS5 virtual table
// is missing (pre-migration-55 DB) the caller gets dense-only results,
// and if emb is nil (no embedder configured — the "sparse-only" mode
// /healthz reports) the caller gets BM25-only results. With neither,
// the result is empty, not an error.
func HybridRecall(ctx context.Context, db *sql.DB, emb Embedder, q Query) ([]Hit, error) {
	if q.WorkspaceID == "" {
		return nil, fmt.Errorf("episodic: HybridRecall requires workspace_id")
	}
	// Both lanes read the journal from db. No db is not an error — it is
	// a caller with no store wired (a test double, a degraded boot), and
	// an empty recall is the graceful answer. Without this the sparse
	// lane would nil-panic on QueryContext now that a nil embedder no
	// longer short-circuits the whole call.
	if db == nil {
		return nil, nil
	}
	if q.K <= 0 || q.K > 50 {
		q.K = 5
	}

	// Run both lanes. On dense-lane error we fail the whole call (the
	// cosine path is the baseline correctness); on sparse-lane error
	// we degrade to dense-only with a logged warning. This matches
	// the production reality: the embedder is always expected to work
	// (Ollama or fallback), but FTS5 may be unavailable on an older
	// DB that hasn't run migration 55 yet.
	denseK := q.K * 3 // over-fetch so RRF has room to re-rank
	if denseK < 20 {
		denseK = 20
	}
	// No embedder configured — the "sparse-only" mode /healthz and
	// `crewship doctor` already report — means the dense lane cannot
	// run at all. Skip it rather than calling Recall, which takes emb
	// straight into emb.Embed and would nil-panic. BM25 needs nothing
	// from the embedder, so recall stays useful on an install with no
	// Ollama instead of going silently empty (#1651).
	var denseHits []Hit
	if emb != nil {
		denseQ := q
		denseQ.K = denseK
		var err error
		denseHits, err = Recall(ctx, db, emb, denseQ)
		if err != nil {
			return nil, fmt.Errorf("episodic: dense lane: %w", err)
		}
	}

	sparseHits, sparseErr := bm25Lane(ctx, db, q, denseK)
	if sparseErr != nil {
		// Log but don't fail — caller still gets the dense results.
		slog.Default().Warn("episodic: BM25 lane failed, falling back to dense only",
			"err", sparseErr, "workspace_id", q.WorkspaceID)
		sparseHits = nil
	}

	fused := rrfFuse(denseHits, sparseHits, q.K)
	return fused, nil
}

// bm25Lane runs a BM25 query over journal_entries_fts and returns the
// top-K matches as Hit structs. The FTS5 bm25() function is built into
// SQLite 3.34+ (we require 3.37+ elsewhere for JSON1, so this is safe).
//
// The query is sanitised through escapeFTSQuery because FTS5 has its
// own mini-language (prefix, phrase, NEAR, etc.) and a raw user query
// with quotes or AND/OR keywords would either parse-error or return
// surprising results. We lowercase + strip special chars + re-quote
// each word with prefix matching to get a forgiving "contains any of
// these words" behaviour.
func bm25Lane(ctx context.Context, db *sql.DB, q Query, limit int) ([]Hit, error) {
	matchTerm := escapeFTSQuery(q.QueryText)
	if matchTerm == "" {
		return nil, nil
	}

	conds, args, err := applyScope(q, "e.", []string{"e.workspace_id = ?"}, []any{q.WorkspaceID})
	if err != nil {
		return nil, err
	}

	conds = append(conds, chataudience.ChatContentRecallSQL("e"))
	// How a crew was set up is not a memory. Entries of earlier versions quote the
	// command and its output, and a match alone would confirm a guess about them.
	conds = append(conds, `e.entry_type NOT IN ('provisioning.failed','provisioning.build_failed','provisioning.step')`, `NOT `+journal.SetupErrorSQL("e"))

	query := `SELECT e.id, e.entry_type, e.summary, e.agent_id, e.payload, e.ts,
	                 bm25(journal_entries_fts) AS score
	            FROM journal_entries_fts
	            JOIN journal_entries e ON e.rowid = journal_entries_fts.rowid
	           WHERE journal_entries_fts MATCH ?
	             AND ` + strings.Join(conds, " AND ") + `
	           ORDER BY score ASC
	           LIMIT ?`
	allArgs := append([]any{matchTerm}, args...)
	allArgs = append(allArgs, limit)
	rows, err := db.QueryContext(ctx, query, allArgs...)
	if err != nil {
		return nil, fmt.Errorf("bm25: query: %w", err)
	}
	defer rows.Close()

	var out []Hit
	for rows.Next() {
		var (
			h            Hit
			agentID      sql.NullString
			payloadStr   string
			tsStr        string
			bm25Score    float64
			entryTypeStr string
		)
		if err := rows.Scan(&h.EntryID, &entryTypeStr, &h.Summary, &agentID, &payloadStr, &tsStr, &bm25Score); err != nil {
			continue
		}
		h.AgentID = agentID.String
		h.EntryType = entryTypeStr
		h.Payload = decodeJSONMap(payloadStr)
		h.Summary, h.Payload = keeperFacts(h)
		if ts, ok := parseEpisodicTS(tsStr); ok {
			h.Age = time.Since(ts)
		}
		// bm25() returns negative scores (lower = better match). Normalise
		// to a [0,1] range so downstream logs can read the number without
		// surprise; RRF only needs the rank order so the absolute value
		// doesn't matter for fusion.
		h.Score = 1.0 / (1.0 + -bm25Score)
		out = append(out, h)
	}
	return out, rows.Err()
}

// minPrefixRunes is the shortest token that may be emitted as a PREFIX
// term. Anything shorter is searched exactly (#1678 §7.4).
//
// A prefix is a request for every term in the index that starts with it,
// and short prefixes are not search terms — they are requests for a
// double-digit percentage of the corpus, OR-ed in beside the words that
// actually carried the question. Measured on this repository's docs/ tree
// (11 177 distinct index terms): `se*` expanded to 160 terms and matched
// 48.5% of all chunks, `po*` 17.9%, `dr*` 7.6%. Three characters is where
// that curve flattens in the measurement (`depl*` 2.7%, `keep*` 7.6% —
// still wide, but selective enough to rank).
const minPrefixRunes = 3

// ftsQuotedTerm wraps one token as an FTS5 string, optionally as a prefix.
//
// The doubling is FTS5's own escape for a literal double quote inside a
// quoted string, and it is what makes this function safe on its own terms
// rather than safe because of what its only caller happens to pass. Today
// escapeFTSQuery builds tokens from `unicode.IsLetter || unicode.IsDigit`,
// so a `"` cannot reach here at all — but that character class is exactly
// what a future change widens (the tokenizer work in
// docs/prd/memory-retrieval-layer.md §7.7 touches this area), and an
// unescaped quote would close the string and hand the rest of the token to
// the FTS5 parser as syntax.
func ftsQuotedTerm(tok string, prefix bool) string {
	q := `"` + strings.ReplaceAll(tok, `"`, `""`) + `"`
	if prefix {
		return q + "*"
	}
	return q
}

// escapeFTSQuery turns a free-form query into an FTS5-safe MATCH
// expression. Each word becomes a quoted term joined with OR (FTS5's
// default is implicit AND, which is too strict for human queries); words of
// at least minPrefixRunes runes additionally get a `*` so inflected forms
// still match. Empty / pathological input returns the empty string so the
// caller can skip the query entirely.
//
// The scan is Unicode-aware. It used to accept only `a-z0-9`, which made
// every Czech diacritic a token SEPARATOR: `drží` became `dr`, `žurnálu`
// became `urn` + `lu`, and each fragment was then emitted as a prefix. So a
// Czech question did not merely rank badly — it was decomposed into the
// widest possible matchers and OR-ed together. `jak dlouho se drží žurnál`
// built `jak* OR dlouho* OR se* OR dr* OR urn*`.
//
// Every term is quoted. Unquoted, a two-character token that happens to
// spell `or` or a four-character one that spells `near` is parsed as an
// FTS5 operator and the whole MATCH fails — which the old builder only
// avoided by appending `*` to everything.
func escapeFTSQuery(s string) string {
	if s == "" {
		return ""
	}
	var out []string
	var cur []rune
	flush := func() {
		defer func() { cur = cur[:0] }()
		switch {
		case len(cur) < 2:
			// A single character is noise in every corpus we index.
			return
		case len(cur) < minPrefixRunes:
			out = append(out, ftsQuotedTerm(string(cur), false))
		default:
			out = append(out, ftsQuotedTerm(string(cur), true))
		}
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur = append(cur, r)
			continue
		}
		flush()
	}
	flush()
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, " OR ")
}

// rrfFuse combines two ranked lists using Reciprocal Rank Fusion. The
// RRF score of an item is sum(1 / (k + rank)) across every ranking
// it appears in, where k is a smoothing constant (60 is the standard
// choice from the original Cormack 2009 paper and every subsequent
// implementation).
//
// The implementation is straightforward: build a map from EntryID to
// accumulated RRF score, then sort by descending score. Hits missing
// from one lane only get the other lane's rank, which is the correct
// RRF behaviour (missing from a lane = max possible rank = smallest
// contribution).
func rrfFuse(dense, sparse []Hit, topK int) []Hit {
	const k = 60.0
	scores := map[string]float64{}
	byID := map[string]Hit{}
	for rank, h := range dense {
		scores[h.EntryID] += 1.0 / (k + float64(rank+1))
		if _, ok := byID[h.EntryID]; !ok {
			byID[h.EntryID] = h
		}
	}
	for rank, h := range sparse {
		scores[h.EntryID] += 1.0 / (k + float64(rank+1))
		if _, ok := byID[h.EntryID]; !ok {
			byID[h.EntryID] = h
		}
	}
	type scored struct {
		h Hit
		s float64
	}
	fused := make([]scored, 0, len(scores))
	for id, s := range scores {
		fused = append(fused, scored{h: byID[id], s: s})
	}
	sort.Slice(fused, func(i, j int) bool { return fused[i].s > fused[j].s })
	if len(fused) > topK {
		fused = fused[:topK]
	}
	out := make([]Hit, 0, len(fused))
	for _, f := range fused {
		out = append(out, f.h)
	}
	return out
}
