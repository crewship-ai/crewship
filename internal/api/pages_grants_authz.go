package api

// Pages — grant RESOLUTION (docs/specs/pages.md §7.1 rules 3–5, §7.1b).
//
// pages_authz.go answers "what may this caller see"; this file answers the
// prior question — "which grant rows are still worth anything" — and it is
// the only place in the package that reads page_grants for an authorization
// decision. Everything that consults a grant (mayEditSpec, mayProduce, the
// agent surface, and the grants listing itself) comes through
// loadPageGrantRecords, so there is exactly one implementation of the rule
// below and no second one to drift.
//
// THE RULE, and why it is a query rather than a sweep:
//
//	"The invariant that makes this safe: an agent's authority is a subset of
//	 the authorising human's, never a superset. A grant to an agent is
//	 evaluated against the granting human's own rights AT USE TIME, not at
//	 grant time — if that human loses access to a crew, every agent grant they
//	 issued narrows with them." (§7.1b)
//
// A grant row that outlives its issuer's access is a privilege-escalation
// primitive: revoke the human and their delegated authority keeps working,
// forever, under a name nobody can reach. Two designs were available.
//
//   - A periodic sweep that deletes grants whose issuer lost access. Rejected.
//     It is correct only between runs of a job that can fail, be paused, or be
//     configured out — and the window it leaves open is precisely the window an
//     attacker wants: the minutes after an account is demoted.
//   - Re-deriving the issuer's authority on every read, in the same statement
//     that loads the grant. Chosen. There is no window, because there is no
//     interval; the authority of a grant is not stored anywhere, so it cannot
//     be stale. The cost is one LEFT JOIN and one correlated EXISTS on a table
//     read once per page request.
//
// The SQL below is therefore the rule itself, not an optimisation of it. A
// grant is LIVE only while the human who issued it could issue it again right
// now:
//
//	the issuer has an active trusted account,        AND
//	  is not restricted in any workspace,              AND
//	  is still a member of this workspace,             AND
//	  they are still a workspace ADMIN/OWNER,          OR
//	  they are still the page's user owner,            OR
//	  they are still a member of the page's owner crew.
//
// That last arm is §7.1b's sentence in code. A crew-owned page administered by
// a crew member, who is then removed from the crew, loses every grant that
// member issued — at the next read, not at the next sweep.
//
// The issuer's OWN grants are deliberately not consulted when deriving their
// authority: only intrinsic standing (workspace role, page ownership, crew
// membership) counts. That keeps the recursion out of the resolver, and it
// closes delegation chains — a grantee cannot mint a second grant that
// outlives the first, because a grantee cannot mint a grant at all
// (pages_grants.go gates issuing on ownership, never on a grant).
//
// A hard-deleted issuer needs no arm here at all: page_grants.granted_by_user_id
// is NOT NULL and cascades on user delete (the migration), so their rows are
// gone before this query runs. NOT NULL is §7.1b rule 1 in the schema — only a
// human issues a grant — and the cascade is the same rule's second half.
//
// A grant expires when its issuer loses the authority to grant it (#5069).
// Restoring the role requires a new grant. A grant is live while its issuer
// has had standing without a break since it was issued, which a read alone
// cannot tell: demote then promote with no read between leaves nothing to see.
// The standing rule therefore lives in the view page_grant_verdicts, and the
// triggers of migration page_grant_retirement ask it in the transaction of every
// change to one of its inputs and set page_grants.retired_at. That is the rule at
// the top of this file with the same absence of a window: no job, no read, and no
// code path has to remember it. retired_at is cleared only by issuing the grant
// again. Folder ACLs are outside this rule: their set_by_user_id is audit, not
// authority.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Grant vocabulary. These strings are the database's CHECK constraints
// (page_grants.level, page_grants.subject_type) and the wire's enum in one
// place, so a level the handler accepts can never be a level the schema
// refuses.
const (
	pageGrantRead    = "read"
	pageGrantComment = "comment"
	// pageGrantPropose names an agent only (R71 §0.14/7): it reaches the page
	// and may propose changes a person accepts or rejects. It never edits and
	// never stands in for comment; write keeps admitting proposals.
	pageGrantPropose = "propose"
	pageGrantProduce = "produce"
	pageGrantWrite   = "write"

	pageSubjectUser  = "user"
	pageSubjectCrew  = "crew"
	pageSubjectAgent = "agent"
	// pageSubjectWorkspace is "everyone in this workspace" — every current
	// human member, never an agent (#2533 §3/1, §3/14). Its subject_id is
	// always "". On a page grant it may carry read or write, never produce:
	// produce names a producer, and "everyone" is not one.
	pageSubjectWorkspace = "workspace"
)

func validPageGrantLevel(level string) bool {
	switch level {
	case pageGrantRead, pageGrantComment, pageGrantPropose, pageGrantProduce, pageGrantWrite:
		return true
	}
	return false
}

func validPageSubjectType(kind string) bool {
	switch kind {
	case pageSubjectUser, pageSubjectCrew, pageSubjectAgent, pageSubjectWorkspace:
		return true
	}
	return false
}

// workspaceSubjectLevelAllowed is the schema's CHECK on the workspace subject
// in Go, so the handler answers 400 in a sentence rather than a constraint
// violation: read or write, never produce.
func workspaceSubjectLevelAllowed(level string) bool {
	return level == pageGrantRead || level == pageGrantComment || level == pageGrantWrite
}

// pageGrantRecord is one page_grants row PLUS the use-time verdict on its
// issuer. The verdict travels with the row rather than being recomputed by
// each consumer: an authorization path filters on Live, and the audit listing
// shows the inert rows with the reason, from the same load.
type pageGrantRecord struct {
	SubjectType string
	SubjectID   string
	Level       string
	PanelIDs    []string // nil = every panel; only meaningful for produce
	GrantedBy   string
	GrantedAt   string

	// IssuerRole is the issuer's CURRENT workspace role, "" when they are no
	// longer a member. Live is the whole rule above, decided in SQL.
	IssuerRole               string
	IssuerAccountUnavailable bool
	// IssuerStanding is the view's verdict today. Retired means the issuer lost
	// standing since this grant was issued; only issuing it again clears that.
	IssuerStanding bool
	Retired        bool
	Live           bool
	// WorkbookInert marks a write grant on a workbook Page that the current
	// owner did not issue to a user: it names no editor and reaches nothing.
	WorkbookInert bool
	// AgentEditIssuerNotOwner marks an agent write or produce grant whose
	// issuer is not the page's owner today (R71 §0.14/1): only the owner
	// delegates Edit, of the spec or of the data, to an agent, so such a row
	// reaches nothing whatever the issuer's role.
	AgentEditIssuerNotOwner bool
	// RetiredNotOwner: the row was retired because it was, or became,
	// non-owner-issued (migration 20261109132621). It stays retired if its
	// issuer owns the page later; only a new grant by the owner revives it.
	RetiredNotOwner bool
}

// agentEditIssuerNotOwnerSQL is the use-time half of R71 §0.14/1, evaluated
// against the alias v of page_grant_verdicts: true for an agent write or
// produce grant, or a crew produce grant (its agents and routines push with
// it, #5260; pageGrantDelegatesToAgents), whose issuer is not the page's owner now — the owning user, or a
// member of the owning crew while that crew is live and in the page's
// workspace (pageOwnerForDelegation, not isPageOwner). A workspace ADMIN or
// OWNER role does not count. It sits in the single grant reader so every
// consumer of agent grants (spec edit, proposals, collaboration, chat
// document access, the Access view) inherits it without a second spelling.
//
// It does not look at private_audience: a private page is refused by every
// agent consumer on its own, and issuing on one is refused (409) before this.
// The triggers of migration 20261109132621 also retire such a row for good the
// moment it is judged non-owner-issued, so its issuer owning the page later
// does not revive it; this check covers the instant before. Crew ownership is
// read as pageOwnerForDelegation reads it: a deleted crew owns nothing.
const agentEditIssuerNotOwnerSQL = `(((v.subject_type = 'agent' AND v.level IN ('write', 'produce')) OR (v.subject_type = 'crew' AND v.level = 'produce')) AND NOT EXISTS (
		SELECT 1 FROM pages op
		WHERE op.id = v.page_id AND (
		      (COALESCE(op.owner_user_id, '') <> '' AND op.owner_user_id = v.granted_by_user_id)
		   OR (COALESCE(op.owner_user_id, '') = '' AND COALESCE(op.owner_crew_id, '') <> ''
		       AND EXISTS (SELECT 1 FROM crew_members ocm JOIN crews oc ON oc.id = ocm.crew_id AND oc.deleted_at IS NULL AND oc.workspace_id = op.workspace_id
		            WHERE ocm.crew_id = op.owner_crew_id AND ocm.user_id = v.granted_by_user_id)))))`

// inertReason says, in a sentence a person can act on, why a stored grant is
// currently worth nothing. An ACL row that silently does nothing is worse than
// no row: somebody believes access was granted.
//
// Liveness is now the ONLY thing that can make a row inert. It used to have a
// second arm — an unconditional one for `read`, because the verb decided
// nothing anywhere in the package — and that arm is gone at the same commit
// the behaviour changed (see pageReachRule below). A grant is either live and
// deciding something, or inert with the reason its issuer's standing gives.
func (g pageGrantRecord) inertReason() string {
	if g.Live {
		return ""
	}
	if (g.Retired && g.RetiredNotOwner) || (g.AgentEditIssuerNotOwner && g.IssuerStanding) {
		return pageAgentEditInertReason
	}
	if g.Retired && g.IssuerStanding {
		return "the human who issued it lost standing after issuing it, which ended this grant; it must be issued again"
	}
	if g.WorkbookInert {
		return "on a workbook page only a user write grant issued by the current owner (workbook share) names an editor"
	}
	if g.IssuerRole == "" {
		return "the human who issued it is no longer a member of this workspace"
	}
	if g.IssuerAccountUnavailable {
		return "the account that issued this grant is suspended or has Guest restrictions"
	}
	return "the human who issued it no longer owns or administers this page"
}

// reachesPage reports whether holding this level is enough to OPEN the page.
//
// All three verbs qualify, which is the answer to the question the file used to
// leave open — "is `read` implied by `produce` and `write`". It is, and the
// alternative is indefensible in both directions:
//
//   - A `write` grantee may add, remove and re-arrange panels (mayEditSpec) and
//     is served the authored half of the document by Get. A principal who may
//     rewrite a page but gets 404 when opening it is not a permission model,
//     it is two paths disagreeing — the same disagreement canSeePanel's ADMIN
//     carve-out exists to avoid.
//   - A `produce` grantee pushes payloads into panels BY NAME. The names come
//     from the page. Refusing them the page while accepting their pushes would
//     mean the only way to learn the address is to be told it out of band.
//
// Making it one predicate rather than an implication table is deliberate: a
// table has to be kept in agreement with itself, and the thing being decided
// here — "does any live grant name you" — has no ordering in it.
func reachesPage(level string) bool {
	switch level {
	case pageGrantRead, pageGrantComment, pageGrantPropose, pageGrantProduce, pageGrantWrite:
		return true
	}
	return false
}

// pageReachRule is not a function that runs; it is the RESOLUTION of the open
// question C5 raised, kept under one findable name so the reasoning is not
// scattered across commit messages. Nothing below this comment executes.
//
// THE GAP, as it stood: §7.1b's verb table states plainly that `read` "may see
// the page and its panels". validPageGrantLevel accepts it, pages_grants.go
// stores it, journals it and lists it back — every surface an administrator
// looks at said the grant succeeded. But grantsFor was consulted by exactly two
// callers, mayEditSpec's `write` check and mayProduce's `produce` check, and
// page reachability was decided entirely by workspace membership. Under that
// reading a `read` grant had nothing left to widen: everyone in the workspace
// could already reach every page. The grant was accepted into a schema with no
// use for it — worse than rejecting it, because a human who issued one believed
// they had changed something.
//
// THE DECISION (2026-08-13): §7.1b is titled "three verbs, not one" and §7's
// own requirement sentence is "the owner can grant read and write to OTHERS".
// Neither is satisfiable while every colleague already reaches every page, so
// the implicit rule "membership of the workspace reaches the page" is the thing
// that had to give. It is now:
//
//	A page is reachable by its OWNER, by a workspace ADMIN/OWNER, by a member
//	of any crew that owns one of its panels, and by a caller a LIVE grant
//	names. Nobody else — and "nobody else" looks exactly like a page that does
//	not exist.
//
// The three properties that decision is constrained by, each of which was a way
// to get it wrong:
//
//  1. REACH IS TO THE PAGE, NEVER TO A CREW'S DATA (§7.1 rule 3). canSeePanel
//     is untouched and no grant appears in it. A `read` grantee on a page whose
//     panels all belong to crews they are not in reaches the page and is served
//     a grid of sealed placeholders — that is the correct outcome, not a
//     degraded one, and TestPageGrants_ReadGrantReachesThePageAndNotTheData
//     pins it.
//
//  2. ONE READER DECIDES LIVENESS. Reachability asks livePageGrants, the same
//     function mayEditSpec and mayProduce ask, so a grant issued by a human who
//     has since lost standing stops opening the page at the same instant it
//     stops authorising a push. No second query, in Go or in SQL, knows what
//     "live" means — the rule at the top of this file had two implementations
//     for a few hours once, with two definitions and two sets of passing tests,
//     and that is the mistake this constraint exists to prevent.
//
//  3. THE VERBS NEST. reachesPage (above) accepts all three levels: `read` is
//     implied by `produce` and by `write`, because a principal who may rewrite
//     a page and cannot open it is two paths disagreeing rather than a
//     narrower permission.
//
// WHERE THE GATE IS, and why it is not everywhere. Only two endpoints serve a
// page to a viewer whose reach was previously assumed: PageHandler.List and
// PageHandler.Get. Every other read of a page was already gated at least as
// tightly and needs no change — pages_versions.go's history and
// pages_transfer.go's export require mayEditSpec (owner, admin or `write`),
// pages_actions.go resolves through canSeePanel, pages_grants.go through
// mayAdministerGrants, and the public-token surface (pages_public.go) resolves
// its own subject and never builds a pageViewer. That was verified endpoint by
// endpoint rather than assumed; a new viewer-scoped page read is the one thing
// that must remember to call canSeePage.

// grant narrows the record to what the permission checks read.
func (g pageGrantRecord) grant() pageGrant {
	return pageGrant{Level: g.Level, PanelIDs: g.PanelIDs}
}

// loadPageGrantRecordsIn returns EVERY grant on the named page — or, when
// pageID is empty, on every page in the workspace — with its use-time verdict
// attached, keyed by page id. It is the single reader of page_grants.
//
// The rule documented at the top of this file is the CASE in the view
// page_grant_verdicts. It is expressed in SQL rather than in Go so that no
// caller can load grants without also loading the verdict — a Go-side helper is
// one `if` away from being forgotten, and the forgotten `if` is the escalation —
// and so that the retirement triggers ask the same definition.
//
// WHY THE WHOLE-WORKSPACE FORM EXISTS. PageHandler.List has to decide
// reachability for every page it returns (see pageReachRule). Asking this
// function once per row would be a grants query per page, and a listing whose
// cost is linear in rows is how a permission check gets removed later for being
// slow. The page's OWNER columns come from the join rather than from a
// pageRecord parameter precisely so the batch form can exist at all — one
// statement, one CASE, one definition of live, two entry points.
func (h *PageHandler) loadPageGrantRecordsIn(ctx context.Context, wsID, pageID string) (map[string][]pageGrantRecord, error) {
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `
		SELECT v.page_id, v.subject_type, v.subject_id, v.level, COALESCE(v.panel_ids, ''),
		       v.granted_by_user_id, v.granted_at, v.issuer_role, v.issuer_unavailable,
		       v.workbook_inert, v.issuer_standing, v.retired_at IS NOT NULL,
		       `+agentEditIssuerNotOwnerSQL+`,
		       EXISTS (SELECT 1 FROM page_grant_retired_issuances t
		               WHERE t.page_id = v.page_id AND t.subject_type = v.subject_type AND t.subject_id = v.subject_id
		                 AND t.level = v.level AND t.granted_by_user_id = v.granted_by_user_id AND t.granted_at = v.granted_at
		                 AND t.reason = 'agent_delegation_not_owner')
		FROM page_grant_verdicts v
		WHERE v.workspace_id = ? AND (? = '' OR v.page_id = ?)
		ORDER BY v.subject_type, v.subject_id, v.level`,
		wsID, pageID, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string][]pageGrantRecord{}
	for rows.Next() {
		var g pageGrantRecord
		var onPage, panelIDs string
		if err := rows.Scan(&onPage, &g.SubjectType, &g.SubjectID, &g.Level, &panelIDs,
			&g.GrantedBy, &g.GrantedAt, &g.IssuerRole, &g.IssuerAccountUnavailable, &g.WorkbookInert,
			&g.IssuerStanding, &g.Retired, &g.AgentEditIssuerNotOwner, &g.RetiredNotOwner); err != nil {
			return nil, err
		}
		g.Live = g.IssuerStanding && !g.Retired && !g.AgentEditIssuerNotOwner
		if strings.TrimSpace(panelIDs) != "" {
			var ids []string
			if err := json.Unmarshal([]byte(panelIDs), &ids); err != nil {
				// A grant whose panel scope cannot be read is DROPPED, not
				// widened. nil PanelIDs means "every panel" (pages_authz.go
				// covers), so silently keeping the row on a decode failure
				// turned a produce grant on three named panels into one on the
				// whole page — an ACL that opens when its own storage becomes
				// unreadable.
				//
				// Dropping is the closed end of that: the subject loses a
				// permission they should have, which shows up as a 403 somebody
				// reports, rather than gaining one nobody sees.
				h.logger.Error("pages: grant dropped, panel scope unreadable",
					"page", onPage, "subject_type", g.SubjectType, "subject", g.SubjectID,
					"error", err)
				continue
			}
			g.PanelIDs = ids
		}
		out[onPage] = append(out[onPage], g)
	}
	return out, rows.Err()
}

// loadPageGrantRecords is the one-page form of the reader above.
func (h *PageHandler) loadPageGrantRecords(ctx context.Context, wsID string, rec *pageRecord) ([]pageGrantRecord, error) {
	byPage, err := h.loadPageGrantRecordsIn(ctx, wsID, rec.ID)
	if err != nil {
		return nil, err
	}
	return byPage[rec.ID], nil
}

// liveGrantsIn filters already-loaded records down to the ones that are live
// AND match the caller. It takes records rather than a page so that a caller
// which loaded the whole workspace's grants in one query still narrows them
// through this function and not through a hand-rolled loop with its own idea of
// what live means.
func liveGrantsIn(records []pageGrantRecord, match func(pageGrantRecord) bool) []pageGrant {
	var out []pageGrant
	for _, g := range records {
		if !g.Live || !match(g) {
			continue
		}
		out = append(out, g.grant())
	}
	return out
}

// livePageGrants loads the grants that are live AND match the caller. The
// match function names the subject; the liveness is not the caller's business
// and is not optional.
func (h *PageHandler) livePageGrants(ctx context.Context, wsID string, rec *pageRecord,
	match func(pageGrantRecord) bool) ([]pageGrant, error) {
	records, err := h.loadPageGrantRecords(ctx, wsID, rec)
	if err != nil {
		return nil, err
	}
	return liveGrantsIn(records, match), nil
}

// pageViewerGrantMatch names the subjects a HUMAN caller answers to: their own
// user grants plus any grant to a crew they belong to.
//
// Agent grants are deliberately not matched here, and that is not tidiness. A
// grant to an agent is authority delegated to a token in a container; a human
// who happens to sit in the same crew borrowing it would be exactly the
// escalation §7.1b closes. The agent surface reads its own grants through
// agentGrants, from an identity the token proves.
//
// It is a predicate rather than a body inside grantsFor because PageHandler.List
// applies the same match to records it loaded in bulk. Two spellings of "is
// this grant mine" is the drift this file exists to prevent.
func pageViewerGrantMatch(viewer *pageViewer) func(pageGrantRecord) bool {
	return func(g pageGrantRecord) bool {
		if viewer == nil {
			return false
		}
		switch g.SubjectType {
		case pageSubjectUser:
			return g.SubjectID == viewer.UserID
		case pageSubjectCrew:
			return viewer.Crews[g.SubjectID]
		case pageSubjectWorkspace:
			// Every human member of the workspace. An agent's viewer
			// (agentViewer) has no user and no role, so it never matches —
			// a container in the crew is not "everyone here".
			return viewer.isWorkspaceMember()
		default:
			return false
		}
	}
}

// grantsFor loads the live grants that apply to a HUMAN caller.
func (h *PageHandler) grantsFor(ctx context.Context, wsID string, rec *pageRecord, viewer *pageViewer) ([]pageGrant, error) {
	return h.livePageGrants(ctx, wsID, rec, pageViewerGrantMatch(viewer))
}

// ── The agent side of §7.1b ────────────────────────────────────────────────
//
// An agent is a grant SUBJECT, never a grant issuer (§7.1b rule 1), and its
// authority is whatever a live grant names — narrowed, at every read, by the
// standing of the human who issued it.
//
// A crew grant does NOT reach the agents of that crew. `crew` in §7.1b's
// subject vocabulary sits next to `agent` as a separate kind, and the rule
// that an agent's blast radius is exactly what a human wrote down is only true
// if reaching an agent requires naming it. Widening a crew's grant onto its
// agents would hand every container in the crew whatever the crew's people
// hold, which is the opposite of the intent.

// agentGrants returns the live grants held by one agent on one page.
func (h *PageHandler) agentGrants(ctx context.Context, wsID string, rec *pageRecord, agentID string) ([]pageGrant, error) {
	// A private document's agent works with it only in its owner's own private
	// chat, which asks ownerChatAgentGrants. Every other caller gets nothing.
	if strings.TrimSpace(agentID) == "" || rec.PrivateAudience {
		return nil, nil
	}
	return h.livePageGrants(ctx, wsID, rec, func(g pageGrantRecord) bool {
		return g.SubjectType == pageSubjectAgent && g.SubjectID == agentID
	})
}

// agentViewer is an agent's standing for the panel-visibility check, and it is
// §7.1b rule 2 in one struct: "layout and data are separate authorities".
//
// The agent's crews — in practice the one crew it belongs to — are what reach
// a panel's data, exactly as a human's crews are (§7.1 rule 2). Role is left
// EMPTY on purpose: canRole("") is false, so an agent never takes the
// ADMIN carve-out in canSeePanel. An agent cannot hold a workspace role, and
// synthesising one for it would hand a container the one shortcut past every
// per-crew check in the file.
//
// No grant appears here either (§7.1 rule 3). An agent holding `write` may
// arrange a panel owned by a crew it cannot see, and receives the sealed
// placeholder for it like any other viewer — `write` is authority over
// arrangement, never over content.
func (h *PageHandler) agentViewer(ctx context.Context, wsID, agentID string) (*pageViewer, error) {
	v := &pageViewer{UserID: "", Role: "", Crews: map[string]bool{}}
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `
		SELECT a.crew_id
		FROM agents a
		JOIN crews c ON c.id = a.crew_id
		WHERE a.id = ? AND a.workspace_id = ? AND a.deleted_at IS NULL
		  AND c.workspace_id = ? AND c.deleted_at IS NULL
		  AND a.crew_id IS NOT NULL`, agentID, wsID, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var crewID string
		if err := rows.Scan(&crewID); err != nil {
			return nil, err
		}
		v.Crews[crewID] = true
	}
	return v, rows.Err()
}

// agentMayEditSpec answers the `write` verb for an agent: add, remove and
// re-arrange panels. An agent has no ownership and no workspace role, so a
// live `write` grant is the only thing that can say yes.
func (h *PageHandler) agentMayEditSpec(ctx context.Context, wsID string, rec *pageRecord, agentID string) bool {
	grants, err := h.agentGrants(ctx, wsID, rec, agentID)
	if err != nil {
		return false
	}
	for _, g := range grants {
		if g.Level == pageGrantWrite {
			return true
		}
	}
	return false
}

// agentMayProduce answers §7.1b's produce scope for an agent: "an agent granted
// produce on one panel cannot overwrite another agent's panel on the same
// page". The panel list is the scope and the scope is checked per push.
func (h *PageHandler) agentMayProduce(ctx context.Context, wsID string, rec *pageRecord, agentID, panelID string) (bool, error) {
	grants, err := h.agentGrants(ctx, wsID, rec, agentID)
	if err != nil {
		return false, fmt.Errorf("read the agent's page grants: %w", err)
	}
	for _, g := range grants {
		if g.Level == pageGrantProduce && g.covers(panelID) {
			return true, nil
		}
	}
	return false, nil
}

// crewMayProduce is agentMayProduce's sibling for the other unattended
// subject. A routine runs as a crew even when no agent is acting, so the
// internal push path asks about both and neither may reach past the panel
// scope §7.1b pins.
//
// It exists so that path has no reason to read page_grants itself. That is not
// tidiness: the rule had two implementations for a few hours, with two
// different definitions of when a grant is live, and each side had its own
// passing tests. One reader is the property; these helpers are how call sites
// get it without a closure each.
func (h *PageHandler) crewMayProduce(ctx context.Context, wsID string, rec *pageRecord, crewID, panelID string) (bool, error) {
	crewID = strings.TrimSpace(crewID)
	if crewID == "" {
		return false, nil
	}
	grants, err := h.livePageGrants(ctx, wsID, rec, func(g pageGrantRecord) bool {
		return g.Level == pageGrantProduce && g.SubjectType == "crew" && g.SubjectID == crewID
	})
	if err != nil {
		return false, fmt.Errorf("read the crew's page grants: %w", err)
	}
	for _, g := range grants {
		if g.covers(panelID) {
			return true, nil
		}
	}
	return false, nil
}

// ── §7.1b rule 1: only a human issues a grant ──────────────────────────────

// pageGrantCallerIsAgent reports whether this request was made by, or on
// behalf of, an agent rather than by a human — and returns the sentence the
// 403 will carry.
//
// §7.1b rule 1: "An agent with `write` may rebuild the page freely but can
// never widen who reaches it — not even to an agent in its own crew. This
// closes the escalation path where an injected agent grows its own blast
// radius one grant at a time."
//
// The check is a positive test for humanity, not a negative test for a list of
// known agent markers, because the list of markers is the thing that goes out
// of date:
//
//   - RequireAuth is the ONE place that records which credential authenticated
//     a request (middleware.go, ctxAuthKind), and it records it for both kinds
//     a human presents: an interactive session and a CLI token. An EMPTY auth
//     kind means the request never went through RequireAuth — an internal /
//     sidecar route, or a hand-built context — and per that file's own
//     contract, absence must deny.
//   - On top of that, the three markers an agent-originated request carries are
//     refused explicitly, so a future adapter that mounts this handler behind
//     the internal wrapper (as internal_routines.go does for pipelines) is
//     refused loudly rather than silently accepted: the workspace/crew binding
//     the internal token proves, the raw internal-token header, and the acting
//     agent slug the sidecar forwards.
//
// An agent that needs another agent's help asks a human, and that request is a
// normal inbox item.
func pageGrantCallerIsAgent(r *http.Request) (bool, string) {
	const refusal = "only a human may issue or revoke a page grant (§7.1b rule 1); " +
		"an agent with `write` may rebuild the page but can never widen who reaches it — " +
		"ask a human to run `crewship page grant`"

	ctx := r.Context()
	if InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return true, refusal
	}
	if strings.TrimSpace(r.Header.Get("X-Internal-Token")) != "" {
		return true, refusal
	}
	if strings.TrimSpace(r.Header.Get(actingAgentSlugHeader)) != "" {
		return true, refusal
	}
	switch AuthKindFromContext(ctx) {
	case AuthKindSession, AuthKindCLIToken:
		return false, ""
	default:
		return true, refusal
	}
}
