package api

// Pages — who may set a panel rule that acts outside the page, and for whom it
// keeps acting (docs/specs/pages.md §7.1d).
//
// `refresh:` runs a routine; `wake:` and `on_failure:` create an issue in a
// crew; `public: true` shows the panel on public links. Setting one needs the
// right its author would need to do the same thing directly, and the rule acts
// only while that person still holds it. Every path that saves a page calls
// authorizePageRules before its transaction and recordPageRules inside it.
//
// Only a person approves a rule. A page saved by an agent or a routine keeps its
// rules on hold, with no author, whoever started the run.
//
// "Who set it" belongs to the rule, not to the page: it is whoever saved the
// rule's current content. An edit that leaves the rule as it was keeps its
// author, so it neither approves nor withdraws anything. A rule on hold is turned
// on only by a person who names it (pages_rule_approval.go).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/automation"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/policy"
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
	// Target is the routine a refresh runs, the crew an issue goes to, or the
	// crew whose panel is public.
	Target string
	// Gate is a wake gate's position. It is how a fired rule is found again,
	// not part of its identity: reordering gates changes no rule.
	Gate int
	// PanelOwner is the panel's `crew/<slug>`; Effect says in plain English what
	// the rule does.
	PanelOwner, Effect string
}

// pageRuleKey is the identity of a rule: same key, same rule, unchanged.
type pageRuleKey struct{ PanelID, Kind, Fingerprint string }

// pageRuleSlot is one kind of rule on one panel: where a rule on hold is edited.
type pageRuleSlot struct{ PanelID, Kind string }

func (k pageRuleKey) slot() pageRuleSlot { return pageRuleSlot{k.PanelID, k.Kind} }

func (r pageRule) key() pageRuleKey { return pageRuleKey{r.PanelID, r.Kind, r.Fingerprint} }

// pageRuleAuthor is the person a rule acts for. The zero value is nobody: the
// rule is on hold. CrewID is read for rules an agent saved before authors were
// recorded (pageRuleHistory); no save gives a new rule to a crew.
type pageRuleAuthor struct{ UserID, CrewID string }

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
	owners := map[string]string{}
	for _, p := range doc.Spec.Panels {
		owners[p.ID] = p.Owner
		if p.Public {
			out = append(out, pageRule{PanelID: p.ID, Kind: pageRulePublic, PanelOwner: p.Owner,
				Target:      strings.TrimPrefix(p.Owner, "crew/"),
				Effect:      "Shows this panel's data to anyone who has a public link to the page.",
				Fingerprint: pageRuleFingerprint(p.Owner, p.Producer, string(p.Schema))})
		}
		if gates, err := pages.CompileWakeGates(p); err == nil {
			for _, g := range gates {
				when := g.When.String()
				if g.For > 0 {
					when += " for " + g.For.String()
				}
				out = append(out, pageRule{PanelID: p.ID, Kind: pageRuleWake, Target: g.CrewSlug, Gate: g.Index, PanelOwner: p.Owner,
					Effect:      fmt.Sprintf("Creates an issue for crew/%s when this is true: %s.", g.CrewSlug, when),
					Fingerprint: pageRuleFingerprint(p.Producer, g.When.String(), g.For.String(), g.CrewSlug, g.Writes)})
			}
		}
		if crew, err := pages.OnFailureCrewSlug(p.OnFailure); err == nil && crew != "" {
			// The SLA is when this rule triggers; 5m and 300s are the same one.
			sla, _ := p.SLADuration()
			out = append(out, pageRule{PanelID: p.ID, Kind: pageRuleOnFailure, Target: crew, PanelOwner: p.Owner,
				Effect:      fmt.Sprintf("Creates an issue for crew/%s when the panel fails or gets no new data for %s.", crew, sla),
				Fingerprint: pageRuleFingerprint(p.Producer, sla.String(), crew)})
		}
	}
	for _, t := range pages.RefreshTriggers(doc) {
		when := "the page's panels change"
		if t.On == pages.RefreshOnWake {
			when = "a wake rule on this page fires"
		}
		out = append(out, pageRule{PanelID: t.PanelID, Kind: pageRuleRefresh, Target: t.RoutineSlug, PanelOwner: owners[t.PanelID],
			Effect:      fmt.Sprintf("Runs routine %q each time %s.", t.RoutineSlug, when),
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

// pageRuleSave says who saves a page and what they decided about its rules.
type pageRuleSave struct {
	// UserID is the signed-in person, "" for an agent or a routine.
	UserID string
	// Existing: the caller did not write this definition but puts one that exists
	// in place (a publication, a rollback), so its new rules are not theirs.
	Existing bool
	// DraftRevision is the project draft such a definition comes from, whose
	// revisions say who wrote its rules; 0 when it is not a draft.
	DraftRevision int64
	// Approve names the rules on hold the person allows.
	Approve []pageRuleApproval
}

// pageRulePlan is what one save does to the page's rule authors.
type pageRulePlan struct {
	wsID, slug, userID string
	// base is the stored spec the decision was made against; the save must
	// still be replacing exactly that one.
	base string
	// conflict and refusal are the messages for a save that may not go through:
	// an approval of a rule that is not there, and a right that is missing.
	conflict, refusal string
	rules             []plannedPageRule
	approved          []pageRule
}

type plannedPageRule struct {
	pageRule
	pageRuleRecord
	// set: this save decides the author. Otherwise the stored row stands,
	// unless the record was read from history because no row covers the rule.
	set bool
	// onHold: this save added the rule with nobody to act for; its people are told.
	onHold bool
}

// pageRuleRecord is who set a rule and when.
type pageRuleRecord struct {
	author pageRuleAuthor
	setAt  string
	// fromHistory: read from page_versions, not from a row.
	fromHistory bool
}

// authorizePageRules decides, before the transaction opens, whether doc may be
// saved over the stored spec base ("" for a new page), and for whom each of its
// rules acts afterwards.
//
//   - A rule that was there keeps its author.
//   - A rule a person adds or changes needs their right, and is theirs.
//   - Unless the panel had a rule of that kind on hold: then it is an edit of
//     that rule and stays on hold.
//   - Any other new rule is on hold.
//   - A rule on hold that the person approves by name becomes theirs, and needs
//     the same right as writing it.
//
// The answers are in plan.conflict and plan.refusal, so a caller with a more
// important reason to refuse can give that one first.
func (h *PageHandler) authorizePageRules(ctx context.Context, wsID string, rec *pageRecord, base string,
	doc *pages.Document, save pageRuleSave) (*pageRulePlan, error) {
	plan := &pageRulePlan{wsID: wsID, slug: rec.Slug, userID: save.UserID, base: base}
	if len(save.Approve) > 0 && save.UserID == "" {
		plan.refusal = pageRuleApprovalForPeople
		return plan, nil
	}
	rules := pageRulesOf(doc)
	approved, conflict, err := h.checkPageRuleApprovals(ctx, wsID, rules, save.Approve)
	if err != nil {
		return nil, err
	}
	plan.conflict = conflict
	if len(rules) == 0 || conflict != "" {
		return plan, nil
	}
	before, err := pageRulesOfSpec(base)
	if err != nil {
		return nil, err
	}
	records, err := h.pageRuleRecords(ctx, wsID, rec, before)
	if err != nil {
		return nil, err
	}
	// acting has every rule of the stored spec: whether it acts now.
	acting, held := map[pageRuleKey]bool{}, map[pageRuleSlot]bool{}
	for _, r := range before {
		acts, err := h.pageRuleAuthorHolds(ctx, wsID, rec, records[r.key()].author, r)
		if err != nil {
			return nil, err
		}
		acting[r.key()] = acts
		if !acts {
			held[r.key().slot()] = true
		}
	}
	var drafted map[pageRuleKey]pageRuleAuthor
	if save.DraftRevision > 0 {
		if drafted, err = h.draftRuleAuthors(ctx, wsID, rec, save.DraftRevision, acting); err != nil {
			return nil, err
		}
	}
	me := pageRuleAuthor{UserID: save.UserID}
	refuse := func(message string) {
		if plan.refusal == "" {
			plan.refusal = message
		}
	}

	for _, r := range rules {
		planned, written := plannedPageRule{pageRule: r, set: true}, false
		_, kept := acting[r.key()]
		switch {
		case kept:
			planned.pageRuleRecord, planned.set = records[r.key()], false
		case save.UserID != "" && !save.Existing:
			if held[r.key().slot()] {
				planned.onHold = true
			} else {
				planned.author, written = me, true
			}
			allowed, err := h.pageRuleAuthorHolds(ctx, wsID, rec, me, r)
			if err != nil {
				return nil, err
			}
			if !allowed {
				refuse(pageRuleRefusal(r))
			}
		default:
			// draftRuleAuthors names only people who may set the rule now.
			planned.author = drafted[r.key()]
			if held[r.key().slot()] {
				planned.author = pageRuleAuthor{}
			}
			planned.onHold = planned.author == pageRuleAuthor{}
		}
		if approved[r.key()] && !written {
			mine, err := h.pageRuleAuthorHolds(ctx, wsID, rec, me, r)
			if err != nil {
				return nil, err
			}
			if !mine {
				refuse(pageRuleApprovalRefusal(r))
			}
			acts, err := h.pageRuleAuthorHolds(ctx, wsID, rec, planned.author, r)
			if err != nil {
				return nil, err
			}
			if mine && !acts {
				planned.author, planned.set, planned.onHold = me, true, false
				plan.approved = append(plan.approved, r)
			}
		}
		plan.rules = append(plan.rules, planned)
	}
	return plan, nil
}

// admitPageRules is authorizePageRules for a handler that answers a refusal
// straight away.
func (h *PageHandler) admitPageRules(w http.ResponseWriter, r *http.Request, wsID string, rec *pageRecord, base string,
	doc *pages.Document, save pageRuleSave) (*pageRulePlan, bool) {
	plan, err := h.authorizePageRules(r.Context(), wsID, rec, base, doc, save)
	if err != nil {
		replyInternalError(w, h.logger, "authorize page rules", err)
		return nil, false
	}
	if plan.conflict != "" {
		replyError(w, http.StatusConflict, plan.conflict)
		return nil, false
	}
	if plan.refusal != "" {
		replyError(w, http.StatusForbidden, plan.refusal)
		return nil, false
	}
	return plan, true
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
	stored, err := storedPageRuleRecords(ctx, tx, pageID)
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
		// A kept rule leaves its row alone. An author read from history fills
		// a missing row, or replaces one older than the rule.
		const replace = `DO UPDATE SET set_by_user_id = excluded.set_by_user_id,
			            set_by_crew_id = excluded.set_by_crew_id, set_at = excluded.set_at`
		conflict, setAt := `DO NOTHING`, r.setAt
		switch {
		case r.set:
			conflict, setAt = replace, now
		case r.fromHistory:
			conflict = replace + ` WHERE excluded.set_at > page_rule_authors.set_at`
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO page_rule_authors (page_id, panel_id, kind, fingerprint, set_by_user_id, set_by_crew_id, set_at)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?)
			ON CONFLICT (page_id, panel_id, kind, fingerprint) `+conflict,
			pageID, r.PanelID, r.Kind, r.Fingerprint, r.author.UserID, r.author.CrewID, setAt); err != nil {
			return err
		}
	}
	return auditPageRuleApprovals(ctx, tx, pageID, plan, now)
}

// ── Who set it ─────────────────────────────────────────────────────────────

func storedPageRuleRecords(ctx context.Context, q sqlQuerier, pageID string) (map[pageRuleKey]pageRuleRecord, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT panel_id, kind, fingerprint, COALESCE(set_by_user_id, ''), COALESCE(set_by_crew_id, ''), set_at
		  FROM page_rule_authors WHERE page_id = ?`, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[pageRuleKey]pageRuleRecord{}
	for rows.Next() {
		var k pageRuleKey
		var rec pageRuleRecord
		if err := rows.Scan(&k.PanelID, &k.Kind, &k.Fingerprint, &rec.author.UserID, &rec.author.CrewID, &rec.setAt); err != nil {
			return nil, err
		}
		out[k] = rec
	}
	return out, rows.Err()
}

// pageRuleRecords answers who set each of the page's current rules: the stored
// row, or for a rule no row covers, the page's version history.
//
// A row covers its rule while every version saved after it still declares the
// rule. A server from before the table saves versions without touching rows, so
// after a downgrade a row can outlive its rule and meet it again, set by
// somebody else.
func (h *PageHandler) pageRuleRecords(ctx context.Context, wsID string, rec *pageRecord, rules []pageRule) (map[pageRuleKey]pageRuleRecord, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	out, err := storedPageRuleRecords(ctx, h.db, rec.ID)
	if err != nil {
		return nil, err
	}
	versions, err := h.pageRuleHistory(ctx, rec.ID)
	if err != nil {
		return nil, err
	}
	for _, r := range rules {
		if stored, ok := out[r.key()]; ok && !pageRuleInterrupted(versions, r.key(), stored.setAt) {
			continue
		}
		if out[r.key()], err = h.pageRuleRecordFromHistory(ctx, wsID, rec, versions, r); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// pageRuleVersion is one retained version, reduced to what it says about rules.
type pageRuleVersion struct {
	seq    int64
	author pageRuleAuthor
	// byAgent: an agent saved it, whether or not its crew can be named.
	byAgent bool
	at      string
	rules   map[pageRuleKey]bool
}

// counts: a public mark is a person's to make, so a version an agent saved says
// nothing about it, and one whose author was erased cannot approve it.
func (v pageRuleVersion) counts(key pageRuleKey) bool {
	if key.Kind != pageRulePublic || v.author.UserID != "" {
		return true
	}
	return !v.byAgent && !v.rules[key]
}

func pageRuleInterrupted(versions []pageRuleVersion, key pageRuleKey, setAt string) bool {
	since := parsePageTime(setAt)
	for _, v := range versions {
		if v.counts(key) && !v.rules[key] && parsePageTime(v.at).After(since) {
			return true
		}
	}
	return false
}

// pageRuleHistory reads the page's retained versions, newest first.
//
// An agent's version stands for its crew only while the agent is still in the
// crew that owns the page, the crew it saved the page for. Once the agent has
// moved or the page has changed hands, no crew can be named.
func (h *PageHandler) pageRuleHistory(ctx context.Context, pageID string) ([]pageRuleVersion, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT v.seq, COALESCE(v.author_user_id, ''), COALESCE(a.crew_id, ''), v.author_agent_id IS NOT NULL, v.created_at, v.spec_json
		  FROM page_versions v
		  JOIN pages p ON p.id = v.page_id
		  LEFT JOIN agents a ON a.id = v.author_agent_id AND a.crew_id = p.owner_crew_id
		 WHERE v.page_id = ? ORDER BY v.seq DESC`, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pageRuleVersion
	for rows.Next() {
		v := pageRuleVersion{rules: map[pageRuleKey]bool{}}
		var specJSON string
		if err := rows.Scan(&v.seq, &v.author.UserID, &v.author.CrewID, &v.byAgent, &v.at, &specJSON); err != nil {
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

// pageRuleRecordFromHistory credits the version that introduced the rule: the
// oldest of the unbroken run of versions, ending at the newest, that declare it.
//
// When that run reaches the end of a trimmed history the introduction itself is
// gone. A rule that acts then has no author. A public mark is credited to the
// earliest person in the run who may publish the panel now, so a link given to
// somebody outside does not lose it to the trimming.
func (h *PageHandler) pageRuleRecordFromHistory(ctx context.Context, wsID string, rec *pageRecord,
	versions []pageRuleVersion, r pageRule) (pageRuleRecord, error) {
	var run []pageRuleVersion
	complete := false
	for _, v := range versions {
		if !v.counts(r.key()) {
			continue
		}
		if !v.rules[r.key()] {
			complete = true
			break
		}
		run = append(run, v)
	}
	if len(run) == 0 {
		return pageRuleRecord{fromHistory: true}, nil
	}
	oldest := run[len(run)-1]
	out := pageRuleRecord{author: oldest.author, setAt: oldest.at, fromHistory: true}
	if complete || versions[len(versions)-1].seq <= 1 {
		return out, nil
	}
	if r.Kind != pageRulePublic {
		out.author = pageRuleAuthor{}
		return out, nil
	}
	for i := len(run) - 1; i >= 0; i-- {
		holds, err := h.pageRuleAuthorHolds(ctx, wsID, rec, run[i].author, r)
		if err != nil {
			return pageRuleRecord{}, err
		}
		if holds {
			out.author = run[i].author
			break
		}
	}
	return out, nil
}

// ── Does the author still hold the right ───────────────────────────────────

// pageRuleAuthorHolds asks whether author could, right now, do what the rule
// does.
//
// A person: an active member (liveContentHumanRole) who may run routines,
// create issues, or publish the page and see the panel — the same gates those
// actions have. A crew, for a rule an agent saved before authors were recorded:
// agents run workspace routines and create issues in their own crew only, so the
// rule may do that and no more.
func (h *PageHandler) pageRuleAuthorHolds(ctx context.Context, wsID string, rec *pageRecord, author pageRuleAuthor, r pageRule) (bool, error) {
	if author.CrewID != "" {
		// Only a person publishes, and a crew's rule is for its own page.
		if r.Kind == pageRulePublic || author.CrewID != rec.OwnerCrewID {
			return false, nil
		}
		// The policy that lets the crew's agents save a page on their own. Read
		// fresh: a resolver kept here would not hear that the level changed.
		d, err := decideInternalAction(ctx, policy.NewResolver(h.db), h.logger, author.CrewID, policy.ActionPageCreate)
		if err != nil || d.held() {
			return false, err
		}
		var slug string
		err = h.db.QueryRowContext(ctx,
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
		if may, err := h.mayPublishPage(ctx, wsID, author.UserID, role, rec); err != nil || !may {
			return false, err
		}
		var crewID string
		err := h.db.QueryRowContext(ctx,
			`SELECT id FROM crews WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL`, wsID, r.Target).Scan(&crewID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		return h.memberSeesPanelOf(ctx, wsID, author.UserID, crewID)
	}
	capability := CapabilityIssueCreate
	if r.Kind == pageRuleRefresh {
		capability = CapabilityRoutineRun
	}
	return roleOrCapability(ctx, h.db, wsID, author.UserID, role, capability, "create")
}

// memberSeesPanelOf asks whether an active member may read a panel owned by crewID.
func (h *PageHandler) memberSeesPanelOf(ctx context.Context, wsID, userID, crewID string) (bool, error) {
	viewer, err := h.publishingViewer(ctx, wsID, userID)
	if err != nil || viewer == nil {
		return false, err
	}
	return h.canSeePanel(viewer, &panelRecord{OwnerCrewID: crewID}), nil
}

// ── Firing ─────────────────────────────────────────────────────────────────

// errPageRuleHeld is a rule that matched and must not act. Its text is the
// reason shown to the page's owner.
type errPageRuleHeld struct{ reason string }

func (e *errPageRuleHeld) Error() string { return e.reason }

// checkPageRuleFiring decides whether a rule that just matched may act. found
// is false when the page no longer declares it. A refusal is reported
// (pages_rule_notice.go) and returned as *errPageRuleHeld.
func (h *PageHandler) checkPageRuleFiring(ctx context.Context, wsID, pageID string, match func(pageRule) bool) (found bool, err error) {
	rec := &pageRecord{ID: pageID}
	var specJSON string
	err = h.db.QueryRowContext(ctx, `
		SELECT slug, COALESCE(owner_user_id, ''), COALESCE(owner_crew_id, ''), private_audience, spec_json
		  FROM pages WHERE id = ? AND workspace_id = ?`, pageID, wsID).
		Scan(&rec.Slug, &rec.OwnerUserID, &rec.OwnerCrewID, &rec.PrivateAudience, &specJSON)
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
		records, err := h.pageRuleRecords(ctx, wsID, rec, []pageRule{rule})
		if err != nil {
			return true, err
		}
		record := records[rule.key()]
		holds, err := h.pageRuleAuthorHolds(ctx, wsID, rec, record.author, rule)
		if err != nil || holds {
			return true, err
		}
		return true, &errPageRuleHeld{reason: h.reportPageRuleHeld(ctx, wsID, rec, rule, record)}
	}
	return false, nil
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

// Enqueue declines a refresh whose author may no longer run its routine. That is
// not a failure of the automation: checkPageRuleFiring has told the page's owner,
// so nothing is returned for the registry to report to everybody else.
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
	var held *errPageRuleHeld
	if errors.As(err, &held) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !declared {
		return "", false, errors.New("the page no longer declares this refresh rule")
	}
	return e.next.Enqueue(ctx, pr)
}
