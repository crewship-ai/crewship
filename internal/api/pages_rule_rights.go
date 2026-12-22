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
	// TargetCrewID is the crew Target means now, "" for a refresh or when there is
	// none. A slug can be renamed and given to another crew.
	TargetCrewID string
	// PanelOwner is the panel's `crew/<slug>`; Effect says in plain English what
	// the rule does.
	PanelOwner, Effect string
}

// pageRuleKey is the identity of a rule: same key, same rule, unchanged.
type pageRuleKey struct{ PanelID, Kind, Fingerprint string }

// pageRuleSlot is one kind of rule on one panel: where a rule on hold is edited.
type pageRuleSlot struct{ PanelID, Kind string }

func (k pageRuleKey) slot() pageRuleSlot { return pageRuleSlot{k.PanelID, k.Kind} }

// heldPageRules are the rules on hold a save starts from.
type heldPageRules struct {
	slots map[pageRuleSlot]bool
	// contents has each rule without its panel, so a copy on another panel is known.
	contents map[pageRuleKey]bool
	// gone has the kinds of rule on hold whose panel the save drops or renames.
	gone map[string]bool
}

// heldPageRulesOf reads the rules on hold against the panels the save keeps.
func heldPageRulesOf(held []pageRuleKey, panels map[string]bool) heldPageRules {
	out := heldPageRules{slots: map[pageRuleSlot]bool{}, contents: map[pageRuleKey]bool{}, gone: map[string]bool{}}
	for _, k := range held {
		out.slots[k.slot()] = true
		out.contents[pageRuleKey{Kind: k.Kind, Fingerprint: k.Fingerprint}] = true
		if !panels[k.PanelID] {
			out.gone[k.Kind] = true
		}
	}
	return out
}

// covers: a rule the save adds is one of the rules on hold, edited or moved.
func (h heldPageRules) covers(k pageRuleKey) bool {
	return h.slots[k.slot()] || h.gone[k.Kind] || h.contents[pageRuleKey{Kind: k.Kind, Fingerprint: k.Fingerprint}]
}

func pagePanelIDs(doc *pages.Document) map[string]bool {
	out := map[string]bool{}
	if doc != nil {
		for _, p := range doc.Spec.Panels {
			out[p.ID] = true
		}
	}
	return out
}

func (r pageRule) key() pageRuleKey { return pageRuleKey{r.PanelID, r.Kind, r.Fingerprint} }

// pageRuleAuthor is the person a rule acts for. The zero value is nobody: the
// rule is on hold. AgentID is only for a rule an agent saved before authors were
// recorded (pageRuleHistory); no save gives a new rule to an agent.
type pageRuleAuthor struct{ UserID, AgentID string }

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
				effect := fmt.Sprintf("Creates an issue for crew/%s when this is true: %s.", g.CrewSlug, when)
				if g.Writes != "" {
					effect += fmt.Sprintf(" The issue asks the agent to write its answer to panel %q.", g.Writes)
				}
				out = append(out, pageRule{PanelID: p.ID, Kind: pageRuleWake, Target: g.CrewSlug, Gate: g.Index, PanelOwner: p.Owner,
					Effect:      effect,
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

// crewIDsBySlug is the workspace's crew directory.
func (h *PageHandler) crewIDsBySlug(ctx context.Context, wsID string) (map[string]string, error) {
	rows, err := h.db.QueryContext(ctx, `SELECT slug, id FROM crews WHERE workspace_id = ? AND deleted_at IS NULL`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var slug, id string
		if err := rows.Scan(&slug, &id); err != nil {
			return nil, err
		}
		out[slug] = id
	}
	return out, rows.Err()
}

// withTargetCrews fills in the crew each rule names, as a save would resolve it.
func withTargetCrews(rules []pageRule, crews map[string]string) []pageRule {
	for i := range rules {
		if rules[i].Kind != pageRuleRefresh {
			rules[i].TargetCrewID = crews[rules[i].Target]
		}
	}
	return rules
}

// storedPageRules lists the rules of a page's stored spec. A public panel's crew
// is the one its row names: that crew decides who sees the panel.
func (h *PageHandler) storedPageRules(ctx context.Context, wsID, pageID, specJSON string) ([]pageRule, error) {
	rules, err := pageRulesOfSpec(specJSON)
	if err != nil || len(rules) == 0 {
		return nil, err
	}
	crews, err := h.crewIDsBySlug(ctx, wsID)
	if err != nil {
		return nil, err
	}
	withTargetCrews(rules, crews)
	for i := range rules {
		if rules[i].Kind != pageRulePublic {
			continue
		}
		if rules[i].TargetCrewID, err = h.panelOwnerCrew(ctx, pageID, rules[i].PanelID); err != nil {
			return nil, err
		}
	}
	return rules, nil
}

// pageRuleScope is the scope a CLI token needs for what the rule does: the one
// of the route that does it directly.
func pageRuleScope(r pageRule) string {
	switch r.Kind {
	case pageRulePublic:
		return scopeForRoute("/api/v1/pages/{slug}/public")
	case pageRuleRefresh:
		return scopeForRoute("/api/v1/workspaces/{workspaceId}/pipelines/{slug}/run")
	}
	return scopeForRoute("/api/v1/crews/{crewId}/issues")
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
	// journal is where the approvals are chained, announce what to call once the
	// save is committed.
	journal  journal.Emitter
	announce []func()
}

type plannedPageRule struct {
	pageRule
	pageRuleRecord
	// set: this save decides the author. Otherwise the stored row stands, or the
	// record read from history fills a missing one.
	set bool
	// onHold: this save added the rule with nobody to act for; its people are told.
	onHold bool
}

// pageRuleRecord is who set a rule and when.
type pageRuleRecord struct {
	author pageRuleAuthor
	setAt  string
	// targetCrewID is the crew the rule named when it was set.
	targetCrewID string
}

// authorizePageRules decides, before the transaction opens, whether doc may be
// saved over the stored spec base ("" for a new page), and for whom each of its
// rules acts afterwards.
//
//   - A rule that was there keeps its author.
//   - A rule a person adds or changes needs their right, and their token's scope
//     for the same action, and is theirs.
//   - Unless it is a rule on hold, edited or moved to another panel
//     (heldPageRules): then it stays on hold.
//   - Any other new rule is on hold.
//   - A rule on hold that the person approves by name becomes theirs, and needs
//     the same right as writing it.
//
// The answers are in plan.conflict and plan.refusal, so a caller with a more
// important reason to refuse can give that one first.
func (h *PageHandler) authorizePageRules(ctx context.Context, wsID string, rec *pageRecord, base string,
	doc *pages.Document, save pageRuleSave) (*pageRulePlan, error) {
	plan := &pageRulePlan{journal: h.journal, wsID: wsID, slug: rec.Slug, userID: save.UserID, base: base}
	if len(save.Approve) > 0 && save.UserID == "" {
		plan.refusal = pageRuleApprovalForPeople
		return plan, nil
	}
	crews, err := h.crewIDsBySlug(ctx, wsID)
	if err != nil {
		return nil, err
	}
	rules := withTargetCrews(pageRulesOf(doc), crews)
	approved, conflict, err := h.checkPageRuleApprovals(ctx, wsID, rules, save.Approve)
	if err != nil {
		return nil, err
	}
	plan.conflict = conflict
	if len(rules) == 0 || conflict != "" {
		return plan, nil
	}
	before, err := h.storedPageRules(ctx, wsID, rec.ID, base)
	if err != nil {
		return nil, err
	}
	records, err := h.pageRuleRecords(ctx, wsID, rec, before)
	if err != nil {
		return nil, err
	}
	// acting has every rule of the stored spec: whether it acts now.
	acting := map[pageRuleKey]bool{}
	var onHold []pageRuleKey
	for _, r := range before {
		acts, err := h.pageRuleActs(ctx, wsID, rec, records[r.key()], r)
		if err != nil {
			return nil, err
		}
		acting[r.key()] = acts
		if !acts {
			onHold = append(onHold, r.key())
		}
	}
	held := heldPageRulesOf(onHold, pagePanelIDs(doc))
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
		planned := plannedPageRule{pageRule: r, pageRuleRecord: pageRuleRecord{targetCrewID: r.TargetCrewID}, set: true}
		written, inScope := false, canScope(ctx, pageRuleScope(r))
		_, kept := acting[r.key()]
		switch {
		case kept:
			planned.pageRuleRecord, planned.set = records[r.key()], false
		case save.UserID != "" && !save.Existing:
			if held.covers(r.key()) {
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
			} else if !inScope {
				refuse(pageRuleScopeRefusal(r))
			}
		default:
			// draftRuleAuthors names only people who may set the rule now.
			planned.author = drafted[r.key()]
			if held.covers(r.key()) || !inScope {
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
			} else if !inScope {
				refuse(pageRuleScopeRefusal(r))
			}
			acts := acting[r.key()]
			if !kept {
				if acts, err = h.pageRuleActs(ctx, wsID, rec, planned.pageRuleRecord, r); err != nil {
					return nil, err
				}
			}
			if mine && inScope && !acts {
				planned.author, planned.targetCrewID, planned.set, planned.onHold = me, r.TargetCrewID, true, false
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

func pageRuleScopeRefusal(r pageRule) string {
	return fmt.Sprintf("This access token cannot set the %s rule on panel %q: it needs the scope %s. "+
		"Use a token that has it, or sign in to Crewship.", r.Kind, r.PanelID, pageRuleScope(r))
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
		// A kept rule leaves its row alone; one with no row gets the record read
		// from history.
		conflict, setAt := `DO NOTHING`, r.setAt
		if r.set {
			conflict, setAt = `DO UPDATE SET set_by_user_id = excluded.set_by_user_id, set_by_agent_id = excluded.set_by_agent_id,
			            target_crew_id = excluded.target_crew_id, set_at = excluded.set_at`, now
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO page_rule_authors (page_id, panel_id, kind, fingerprint, set_by_user_id, set_by_agent_id, target_crew_id, set_at)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?)
			ON CONFLICT (page_id, panel_id, kind, fingerprint) `+conflict,
			pageID, r.PanelID, r.Kind, r.Fingerprint, r.author.UserID, r.author.AgentID, r.targetCrewID, setAt); err != nil {
			return err
		}
	}
	return auditPageRuleApprovals(ctx, tx, pageID, plan, now)
}

// ── Who set it ─────────────────────────────────────────────────────────────

func storedPageRuleRecords(ctx context.Context, q sqlQuerier, pageID string) (map[pageRuleKey]pageRuleRecord, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT panel_id, kind, fingerprint, COALESCE(set_by_user_id, ''), COALESCE(set_by_agent_id, ''), COALESCE(target_crew_id, ''), set_at
		  FROM page_rule_authors WHERE page_id = ?`, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[pageRuleKey]pageRuleRecord{}
	for rows.Next() {
		var k pageRuleKey
		var rec pageRuleRecord
		if err := rows.Scan(&k.PanelID, &k.Kind, &k.Fingerprint, &rec.author.UserID, &rec.author.AgentID, &rec.targetCrewID, &rec.setAt); err != nil {
			return nil, err
		}
		out[k] = rec
	}
	return out, rows.Err()
}

// pageRuleRecords answers who set each of the page's current rules: the stored
// row, or for a rule with no row, the page's version history. Every save writes
// the rows with the version, so only a page not saved since the upgrade has none.
func (h *PageHandler) pageRuleRecords(ctx context.Context, wsID string, rec *pageRecord, rules []pageRule) (map[pageRuleKey]pageRuleRecord, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	out, err := storedPageRuleRecords(ctx, h.db, rec.ID)
	if err != nil {
		return nil, err
	}
	var versions []pageRuleVersion
	for _, r := range rules {
		if _, ok := out[r.key()]; ok {
			continue
		}
		if versions == nil {
			if versions, err = h.pageRuleHistory(ctx, rec.ID); err != nil {
				return nil, err
			}
		}
		record, err := h.pageRuleRecordFromHistory(ctx, wsID, rec, versions, r)
		if err != nil {
			return nil, err
		}
		record.targetCrewID = r.TargetCrewID // the history has only the slug
		out[r.key()] = record
	}
	return out, nil
}

// pageRuleVersion is one retained version, reduced to what it says about rules.
type pageRuleVersion struct {
	seq    int64
	author pageRuleAuthor
	at     string
	rules  map[pageRuleKey]bool
}

// counts: a public mark is a person's to make, so a version an agent saved says
// nothing about it, and one whose author was erased cannot approve it.
func (v pageRuleVersion) counts(key pageRuleKey) bool {
	if key.Kind != pageRulePublic || v.author.UserID != "" {
		return true
	}
	return v.author.AgentID == "" && !v.rules[key]
}

// pageRuleHistory reads the page's retained versions, newest first.
func (h *PageHandler) pageRuleHistory(ctx context.Context, pageID string) ([]pageRuleVersion, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT seq, COALESCE(author_user_id, ''), COALESCE(author_agent_id, ''), created_at, spec_json
		  FROM page_versions WHERE page_id = ? ORDER BY seq DESC`, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pageRuleVersion
	for rows.Next() {
		v := pageRuleVersion{rules: map[pageRuleKey]bool{}}
		var specJSON string
		if err := rows.Scan(&v.seq, &v.author.UserID, &v.author.AgentID, &v.at, &specJSON); err != nil {
			return nil, err
		}
		if v.author.UserID != "" {
			v.author.AgentID = ""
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
		return pageRuleRecord{}, nil
	}
	oldest := run[len(run)-1]
	out := pageRuleRecord{author: oldest.author, setAt: oldest.at}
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

// pageRuleActs asks whether a rule set as record says may act now: it still names
// the crew it was set for, and its author still holds the right.
func (h *PageHandler) pageRuleActs(ctx context.Context, wsID string, rec *pageRecord, record pageRuleRecord, r pageRule) (bool, error) {
	if record.targetCrewID != r.TargetCrewID {
		return false, nil
	}
	return h.pageRuleAuthorHolds(ctx, wsID, rec, record.author, r)
}

// pageRuleAuthorHolds asks whether author could, right now, do what the rule
// does.
//
// A person: an active member (liveContentHumanRole) who may run routines,
// create issues, or publish the page and see the panel — the same gates those
// actions have. An agent, for a rule it saved before authors were recorded: it
// must still be in the crew that owns the page, and may run a workspace routine or
// create an issue in that crew, no more.
func (h *PageHandler) pageRuleAuthorHolds(ctx context.Context, wsID string, rec *pageRecord, author pageRuleAuthor, r pageRule) (bool, error) {
	if author.AgentID != "" {
		if r.Kind == pageRulePublic || rec.OwnerCrewID == "" {
			return false, nil // only a person publishes
		}
		var crewID string
		err := h.db.QueryRowContext(ctx, `
			SELECT c.id FROM agents a JOIN crews c ON c.id = a.crew_id AND c.deleted_at IS NULL
			 WHERE a.id = ? AND a.workspace_id = ? AND a.deleted_at IS NULL`, author.AgentID, wsID).Scan(&crewID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil || crewID != rec.OwnerCrewID {
			return false, err
		}
		// The policy that lets the crew's agents save a page on their own. Read
		// fresh: a resolver kept here would not hear that the level changed.
		d, err := decideInternalAction(ctx, policy.NewResolver(h.db), h.logger, crewID, policy.ActionPageCreate)
		if err != nil || d.held() {
			return false, err
		}
		return r.Kind == pageRuleRefresh || r.TargetCrewID == crewID, nil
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
		return h.memberSeesPanelOf(ctx, wsID, author.UserID, r.TargetCrewID)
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
	rules, err := h.storedPageRules(ctx, wsID, pageID, specJSON)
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
		holds, err := h.pageRuleActs(ctx, wsID, rec, record, rule)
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
