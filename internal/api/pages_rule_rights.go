package api

// Pages — who may set a panel rule that acts outside the page, and for whom it
// keeps acting (docs/specs/pages.md §7.1d).
//
// `refresh:` runs a routine; `wake:` and `on_failure:` create an issue in a
// crew; `public: true` shows the panel on public links. Setting one needs the right its author would need to do the same thing
// directly, and the rule acts only while that person still holds it. Every path
// that saves a page calls authorizePageRules before its transaction and
// recordPageRules inside it.
//
// "Who set it" belongs to the rule, not to the page: it is whoever saved the
// rule's current content. An edit that leaves the rule as it was keeps its
// author, so renaming a page neither approves nor withdraws anything. The one
// exception is a save of the panel list that changes nothing at all: from a
// person who holds the right it approves a rule whose author no longer does.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/automation"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

const (
	pageRuleRefresh   = "refresh"
	pageRuleWake      = "wake"
	pageRuleOnFailure = "on_failure"
	// pageRulePublic is `public: true`: the panel's payload leaves the
	// workspace on every public link of the page (§7.3.2). It never fires; who
	// approved it is asked when a link is opened (publicPanelIDs).
	pageRulePublic = "public"
)

// journalPageRuleHeld records a rule that matched and did not act.
const journalPageRuleHeld = journal.EntryType("page.rule_held")

// pageRule is one declaration of a spec that acts outside its page.
type pageRule struct {
	PanelID     string
	Kind        string
	Fingerprint string
	// Target is the routine a refresh runs, or the crew an issue goes to.
	Target string
	// Gate is a wake gate's position. It is how a fired rule is found again,
	// not part of its identity: reordering gates changes no rule.
	Gate int
}

// pageRuleKey is the identity of a rule: same key, same rule, unchanged.
type pageRuleKey struct{ PanelID, Kind, Fingerprint string }

func (r pageRule) key() pageRuleKey { return pageRuleKey{r.PanelID, r.Kind, r.Fingerprint} }

// pageRuleAuthor is who a rule acts for: a person, or the crew whose agent
// saved it with no person behind the run. The zero value is nobody.
type pageRuleAuthor struct {
	UserID, CrewID string
	// ByAgent marks a save made by an agent, whoever it acts for. It is never
	// stored: an agent may mark a panel public but not approve it.
	ByAgent bool
}

func pageRuleFingerprint(parts ...string) string {
	raw, _ := json.Marshal(parts) // strings always marshal
	return shortHash(string(raw), 32)
}

// pageRulesOf lists the rules of a validated document.
func pageRulesOf(doc *pages.Document) []pageRule {
	if doc == nil {
		return nil
	}
	var out []pageRule
	for _, p := range doc.Spec.Panels {
		if p.Public {
			out = append(out, pageRule{PanelID: p.ID, Kind: pageRulePublic,
				Fingerprint: pageRuleFingerprint(p.Owner, p.Producer, string(p.Schema))})
		}
		if gates, err := pages.CompileWakeGates(p); err == nil {
			for _, g := range gates {
				out = append(out, pageRule{PanelID: p.ID, Kind: pageRuleWake, Target: g.CrewSlug, Gate: g.Index,
					Fingerprint: pageRuleFingerprint(p.Producer, g.When.String(), g.For.String(), g.CrewSlug, g.Writes)})
			}
		}
		if crew, err := pages.OnFailureCrewSlug(p.OnFailure); err == nil && crew != "" {
			// The SLA is when this rule triggers; 5m and 300s are the same one.
			sla, _ := p.SLADuration()
			out = append(out, pageRule{PanelID: p.ID, Kind: pageRuleOnFailure, Target: crew,
				Fingerprint: pageRuleFingerprint(p.Producer, sla.String(), crew)})
		}
	}
	for _, t := range pages.RefreshTriggers(doc) {
		out = append(out, pageRule{PanelID: t.PanelID, Kind: pageRuleRefresh, Target: t.RoutineSlug,
			Fingerprint: pageRuleFingerprint(string(t.On), t.RoutineSlug)})
	}
	return out
}

func pageRulesOfSpec(specJSON string) ([]pageRule, error) {
	if specJSON == "" {
		return nil, nil
	}
	var doc pages.Document
	if err := json.Unmarshal([]byte(specJSON), &doc); err != nil {
		return nil, fmt.Errorf("decode page spec: %w", err)
	}
	return pageRulesOf(&doc), nil
}

// ── Saving ─────────────────────────────────────────────────────────────────

// pageRulePlan is what one save does to the page's rule authors.
type pageRulePlan struct {
	// base is the stored spec the decision was made against; the save must
	// still be replacing exactly that one.
	base string
	// refusal is the message for a save that may not go through, or "".
	refusal string
	rules   []plannedPageRule
}

type plannedPageRule struct {
	pageRule
	author pageRuleAuthor
	// set: this save decides the author. Otherwise the stored row stands.
	set bool
}

// authorizePageRules decides, before the transaction opens, whether author may
// save doc over the stored spec base ("" for a new page). panelsSaved says the
// caller submitted the panel list rather than only the page's metadata.
//
// The answer is in plan.refusal, so a caller with a more important reason to
// refuse can give that one first.
func (h *PageHandler) authorizePageRules(ctx context.Context, wsID string, rec *pageRecord, base string,
	doc *pages.Document, author pageRuleAuthor, panelsSaved bool) (*pageRulePlan, error) {
	plan := &pageRulePlan{base: base}
	rules := pageRulesOf(doc)
	if len(rules) == 0 {
		return plan, nil
	}
	var stored pages.Document
	if base != "" {
		if err := json.Unmarshal([]byte(base), &stored); err != nil {
			return nil, fmt.Errorf("decode page spec: %w", err)
		}
	}
	before := pageRulesOf(&stored)
	kept := map[pageRuleKey]bool{}
	for _, r := range before {
		kept[r.key()] = true
	}
	authors, err := h.pageRuleAuthors(ctx, rec.ID, before)
	if err != nil {
		return nil, err
	}
	confirms := panelsSaved && reflect.DeepEqual(stored.Metadata, doc.Metadata) &&
		pageArrangementFingerprint(&stored) == pageArrangementFingerprint(doc)

	for _, r := range rules {
		planned := plannedPageRule{pageRule: r, author: author, set: true}
		if kept[r.key()] {
			planned.author, planned.set = authors[r.key()], false
			if confirms {
				current, err := h.pageRuleAuthorHolds(ctx, wsID, rec, planned.author, r)
				if err != nil {
					return nil, err
				}
				if !current {
					mine, err := h.pageRuleAuthorHolds(ctx, wsID, rec, author, r)
					if err != nil {
						return nil, err
					}
					if mine {
						planned.author, planned.set = author, true
					}
				}
			}
		} else if r.Kind == pageRulePublic && author.ByAgent {
			planned.author = pageRuleAuthor{}
		} else {
			allowed, err := h.pageRuleAuthorHolds(ctx, wsID, rec, author, r)
			if err != nil {
				return nil, err
			}
			if !allowed && plan.refusal == "" {
				plan.refusal = pageRuleRefusal(r)
			}
		}
		plan.rules = append(plan.rules, planned)
	}
	return plan, nil
}

// admitPageRules is authorizePageRules for a handler that answers a refusal
// straight away.
func (h *PageHandler) admitPageRules(w http.ResponseWriter, r *http.Request, wsID string, rec *pageRecord, base string,
	doc *pages.Document, author pageRuleAuthor, panelsSaved bool) (*pageRulePlan, bool) {
	plan, err := h.authorizePageRules(r.Context(), wsID, rec, base, doc, author, panelsSaved)
	if err != nil {
		replyInternalError(w, h.logger, "authorize page rules", err)
		return nil, false
	}
	if plan.refusal != "" {
		replyError(w, http.StatusForbidden, plan.refusal)
		return nil, false
	}
	return plan, true
}

// internalSaveRuleAuthor is who the rules of an agent-saved page act for: the
// person the run answers to, or without one the crew that owns the page, whose
// autonomy level admitted the save. internalSaveRun has already validated the
// token. A person whose run record has gone stale (demoted or suspended since)
// is still the one asked about, so the save does not fall back to the crew.
func (h *PageHandler) internalSaveRuleAuthor(r *http.Request, wsID, actorCrewID, ownerCrewID string) (pageRuleAuthor, error) {
	crew := pageRuleAuthor{CrewID: ownerCrewID, ByAgent: true}
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) != 2 || h.artifactMasterToken == "" || !h.artifactRunModesOn(r.Context(), wsID) {
		return crew, nil
	}
	_, _, runID, ok := internaltoken.ValidateAgentRunToken(internaltoken.DeriveAgentRunKey(h.artifactMasterToken, wsID, actorCrewID), fields[1])
	if !ok {
		return crew, nil
	}
	var human string
	err := h.db.QueryRowContext(r.Context(),
		`SELECT human_user_id FROM artifact_run_principals WHERE run_id = ? AND workspace_id = ? AND crew_id = ?`,
		runID, wsID, actorCrewID).Scan(&human)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && human == "") {
		return crew, nil
	}
	return pageRuleAuthor{UserID: human, ByAgent: true}, err
}

func pageRuleRefusal(r pageRule) string {
	if r.Kind == pageRulePublic {
		return fmt.Sprintf("You cannot make panel %q public, or change the source of a public panel. "+
			"Ask the page's owner, a manager of the crew that owns it, or a workspace admin, or save the panel without `public`.", r.PanelID)
	}
	if r.Kind == pageRuleRefresh {
		return fmt.Sprintf("You cannot run routine %q, so you cannot add or change the refresh rule on panel %q. "+
			"Ask a workspace manager or admin to do it.", r.Target, r.PanelID)
	}
	return fmt.Sprintf("You cannot create issues in crew/%s, so you cannot add or change the %s rule on panel %q. "+
		"Ask a workspace manager or admin to do it.", r.Target, r.Kind, r.PanelID)
}

// recordPageRules writes the plan in the page's own transaction. Rules the spec
// no longer declares lose their row.
func recordPageRules(ctx context.Context, tx *sql.Tx, pageID string, plan *pageRulePlan, now string) error {
	wanted := map[pageRuleKey]bool{}
	for _, r := range plan.rules {
		wanted[r.key()] = true
	}
	stored, err := storedPageRuleAuthors(ctx, tx, pageID)
	if err != nil {
		return err
	}
	for key := range stored {
		if wanted[key] {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM page_rule_authors WHERE page_id = ? AND panel_id = ? AND kind = ? AND fingerprint = ?`,
			pageID, key.PanelID, key.Kind, key.Fingerprint); err != nil {
			return err
		}
	}
	for _, r := range plan.rules {
		// A kept rule writes only the author read from its history, and only
		// when it has no row yet.
		conflict := `DO NOTHING`
		if r.set {
			conflict = `DO UPDATE SET set_by_user_id = excluded.set_by_user_id,
			            set_by_crew_id = excluded.set_by_crew_id, set_at = excluded.set_at`
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO page_rule_authors (page_id, panel_id, kind, fingerprint, set_by_user_id, set_by_crew_id, set_at)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?)
			ON CONFLICT (page_id, panel_id, kind, fingerprint) `+conflict,
			pageID, r.PanelID, r.Kind, r.Fingerprint, r.author.UserID, r.author.CrewID, now); err != nil {
			return err
		}
	}
	return nil
}

// ── Who set it ─────────────────────────────────────────────────────────────

func storedPageRuleAuthors(ctx context.Context, q sqlQuerier, pageID string) (map[pageRuleKey]pageRuleAuthor, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT panel_id, kind, fingerprint, COALESCE(set_by_user_id, ''), COALESCE(set_by_crew_id, '')
		  FROM page_rule_authors WHERE page_id = ?`, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[pageRuleKey]pageRuleAuthor{}
	for rows.Next() {
		var k pageRuleKey
		var a pageRuleAuthor
		if err := rows.Scan(&k.PanelID, &k.Kind, &k.Fingerprint, &a.UserID, &a.CrewID); err != nil {
			return nil, err
		}
		out[k] = a
	}
	return out, rows.Err()
}

// pageRuleAuthors answers who set each of the page's current rules: the stored
// row, or for a rule saved before rows existed, the page's version history.
func (h *PageHandler) pageRuleAuthors(ctx context.Context, pageID string, rules []pageRule) (map[pageRuleKey]pageRuleAuthor, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	out, err := storedPageRuleAuthors(ctx, h.db, pageID)
	if err != nil {
		return nil, err
	}
	var older []pageRule
	for _, r := range rules {
		if _, ok := out[r.key()]; !ok {
			older = append(older, r)
		}
	}
	if len(older) == 0 {
		return out, nil
	}
	versions, err := h.pageRuleHistory(ctx, pageID)
	if err != nil {
		return nil, err
	}
	for _, r := range older {
		out[r.key()] = pageRuleAuthorFromHistory(versions, r.key())
	}
	return out, nil
}

// pageRuleVersion is one retained version, reduced to what it says about rules.
type pageRuleVersion struct {
	seq    int64
	author pageRuleAuthor
	rules  map[pageRuleKey]bool
}

// pageRuleHistory reads the page's retained versions, newest first.
func (h *PageHandler) pageRuleHistory(ctx context.Context, pageID string) ([]pageRuleVersion, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT v.seq, COALESCE(v.author_user_id, ''), COALESCE(a.crew_id, ''), v.spec_json
		  FROM page_versions v LEFT JOIN agents a ON a.id = v.author_agent_id
		 WHERE v.page_id = ? ORDER BY v.seq DESC`, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pageRuleVersion
	for rows.Next() {
		v := pageRuleVersion{rules: map[pageRuleKey]bool{}}
		var specJSON string
		if err := rows.Scan(&v.seq, &v.author.UserID, &v.author.CrewID, &specJSON); err != nil {
			return nil, err
		}
		if v.author.UserID != "" {
			v.author.CrewID = ""
		}
		// A version that no longer decodes declares no rule anyone can vouch
		// for, which ends the run of versions that did.
		rules, _ := pageRulesOfSpec(specJSON)
		for _, r := range rules {
			v.rules[r.key()] = true
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// pageRuleAuthorFromHistory is the author of the version that introduced the
// rule: the oldest of the unbroken run of versions, ending at the newest, that
// declare it. When that run reaches the end of a trimmed history the
// introduction itself is gone, and nobody can be named.
//
// A public mark reads the versions people saved, since an agent cannot approve
// one, and keeps the oldest person still on record: a link given to somebody
// outside keeps showing its panel, as long as that person may publish it.
func pageRuleAuthorFromHistory(versions []pageRuleVersion, key pageRuleKey) pageRuleAuthor {
	var author pageRuleAuthor
	public := key.Kind == pageRulePublic
	for _, v := range versions {
		if public && v.author.UserID == "" {
			continue
		}
		if !v.rules[key] {
			return author
		}
		author = v.author
	}
	if !public && len(versions) > 0 && versions[len(versions)-1].seq > 1 {
		return pageRuleAuthor{}
	}
	return author
}

// ── Does the author still hold the right ───────────────────────────────────

// pageRuleAuthorHolds asks whether author could, right now, do what the rule
// does.
//
// A person: an active member (liveContentHumanRole) who may run routines,
// create issues or publish the page — the same gates those actions have. A crew, for a page an
// agent saved: agents run workspace routines and create issues in their own
// crew only, so the rule may do that and no more.
func (h *PageHandler) pageRuleAuthorHolds(ctx context.Context, wsID string, rec *pageRecord, author pageRuleAuthor, r pageRule) (bool, error) {
	if author.CrewID != "" {
		if r.Kind == pageRulePublic {
			return false, nil // only a person publishes
		}
		var slug string
		err := h.db.QueryRowContext(ctx,
			`SELECT slug FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`, author.CrewID, wsID).Scan(&slug)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil && (r.Kind == pageRuleRefresh || slug == r.Target), err
	}
	if author.UserID == "" {
		return false, nil
	}
	role, err := h.liveContentHumanRole(ctx, wsID, author.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if r.Kind == pageRulePublic {
		return h.mayPublishPage(ctx, wsID, author.UserID, role, rec)
	}
	capability := CapabilityIssueCreate
	if r.Kind == pageRuleRefresh {
		capability = CapabilityRoutineRun
	}
	return roleOrCapability(ctx, h.db, wsID, author.UserID, role, capability, "create")
}

// ── Firing ─────────────────────────────────────────────────────────────────

// errPageRuleHeld is a rule that matched and must not act. Its text is the
// reason shown to the page's owner.
type errPageRuleHeld struct{ reason string }

func (e *errPageRuleHeld) Error() string { return e.reason }

// checkPageRuleFiring decides whether a rule that just matched may act. found
// is false when the page no longer declares it. A refusal is journalled, put in
// the page owner's inbox once, and returned as *errPageRuleHeld.
func (h *PageHandler) checkPageRuleFiring(ctx context.Context, wsID, pageID string, match func(pageRule) bool) (found bool, err error) {
	rec := &pageRecord{ID: pageID}
	var specJSON string
	err = h.db.QueryRowContext(ctx, `
		SELECT slug, COALESCE(owner_user_id, ''), COALESCE(owner_crew_id, ''), spec_json
		  FROM pages WHERE id = ? AND workspace_id = ?`, pageID, wsID).
		Scan(&rec.Slug, &rec.OwnerUserID, &rec.OwnerCrewID, &specJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rules, err := pageRulesOfSpec(specJSON)
	if err != nil {
		return false, err
	}
	for _, rule := range rules {
		if !match(rule) {
			continue
		}
		authors, err := h.pageRuleAuthors(ctx, pageID, []pageRule{rule})
		if err != nil {
			return true, err
		}
		author := authors[rule.key()]
		holds, err := h.pageRuleAuthorHolds(ctx, wsID, rec, author, rule)
		if err != nil || holds {
			return true, err
		}
		held := &errPageRuleHeld{reason: pageRuleHeldReason(rule, author)}
		h.reportPageRuleHeld(ctx, wsID, rec, rule, held.reason)
		return true, held
	}
	return false, nil
}

func pageRuleHeldReason(r pageRule, author pageRuleAuthor) string {
	action := "create issues in crew/" + r.Target
	if r.Kind == pageRuleRefresh {
		action = fmt.Sprintf("run routine %q", r.Target)
	}
	who := "the person who set it is not an active member who may " + action
	switch {
	case author.CrewID != "":
		who = "the crew whose agent set it may not " + action
	case author.UserID == "":
		who = "there is no record of who set it"
	}
	return fmt.Sprintf("the %s rule on panel %q did not act: %s", r.Kind, r.PanelID, who)
}

// reportPageRuleHeld tells the page's owner, the same way a refused panel push
// does: a journal entry every time, one inbox item per rule.
func (h *PageHandler) reportPageRuleHeld(ctx context.Context, wsID string, rec *pageRecord, r pageRule, reason string) {
	payload := map[string]any{
		"page": rec.Slug, "page_id": rec.ID, "panel": r.PanelID,
		"rule": r.Kind, "target": r.Target, "reason": reason,
	}
	if h.journal != nil {
		if _, err := h.journal.Emit(ctx, journal.Entry{
			WorkspaceID: wsID,
			CrewID:      rec.OwnerCrewID,
			Type:        journalPageRuleHeld,
			Severity:    journal.SeverityWarn,
			ActorType:   journal.ActorSystem,
			ActorID:     "pages",
			Summary:     fmt.Sprintf("page %s: %s", rec.Slug, reason),
			Payload:     payload,
		}); err != nil && h.logger != nil {
			h.logger.Warn("pages: journal entry for a held rule was not written", "page", rec.Slug, "panel", r.PanelID, "error", err)
		}
	}
	who := "create issues"
	if r.Kind == pageRuleRefresh {
		who = "run routines"
	}
	if err := inbox.Insert(ctx, h.db, h.logger, inbox.Item{
		WorkspaceID:  wsID,
		Kind:         inbox.KindMessage,
		SourceID:     strings.Join([]string{"page-rule-held", rec.ID, r.PanelID, r.Kind, r.Fingerprint}, ":"),
		TargetUserID: pageOwnerUserID(rec),
		Title:        fmt.Sprintf("A rule on %s/%s did not act", rec.Slug, r.PanelID),
		BodyMD: fmt.Sprintf("On page **%s**, %s.\n\nTo turn it on again, someone who may %s can save the page's panels "+
			"once more without changing them (`crewship page update %s --file page.yaml`), or remove the rule and add it back.",
			rec.Slug, reason, who, rec.Slug),
		SenderType: "system",
		SenderName: "Pages",
		Priority:   "high",
		Payload:    payload,
	}); err != nil && h.logger != nil {
		h.logger.Warn("pages: owner notification for a held rule was not written", "page", rec.Slug, "panel", r.PanelID, "error", err)
	}
}

// pagesRefreshEnqueuer is the automation registry's sink with the firing check
// for `refresh:` rules in front of it. Every other automation passes through.
type pagesRefreshEnqueuer struct {
	next  automation.Enqueuer
	pages *PageHandler
}

// NewPagesRefreshEnqueuer wraps the sink the automation registry parks runs in.
func NewPagesRefreshEnqueuer(db *sql.DB, next automation.Enqueuer, j journal.Emitter, logger *slog.Logger) automation.Enqueuer {
	return &pagesRefreshEnqueuer{next: next, pages: NewPageHandler(db, nil, logger).SetJournal(j)}
}

// Enqueue refuses a refresh whose author may no longer run its routine. The
// registry journals the returned reason like any other run it could not park.
func (e *pagesRefreshEnqueuer) Enqueue(ctx context.Context, pr pipeline.PendingRun) (string, bool, error) {
	if pr.TriggeredVia != pipeline.TriggeredViaAutomation || !strings.HasPrefix(pr.TriggeredByID, wakeAutomationIDPrefix) {
		return e.next.Enqueue(ctx, pr)
	}
	// The rule row names its page; its id is derived from the page and panel.
	var pageID string
	err := e.pages.db.QueryRowContext(ctx, `
		SELECT COALESCE(json_extract(matcher_json, '$.payload_equals.page_id'), '')
		  FROM automations WHERE id = ? AND workspace_id = ?`, pr.TriggeredByID, pr.WorkspaceID).Scan(&pageID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	declared, err := e.pages.checkPageRuleFiring(ctx, pr.WorkspaceID, pageID, func(rule pageRule) bool {
		return rule.Kind == pageRuleRefresh && rule.Target == pr.PipelineSlug &&
			refreshAutomationID(pageID, rule.PanelID) == pr.TriggeredByID
	})
	if err != nil {
		return "", false, err
	}
	if !declared {
		return "", false, errors.New("the page no longer declares this refresh rule")
	}
	return e.next.Enqueue(ctx, pr)
}
