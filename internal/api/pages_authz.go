package api

// Pages — permissions (docs/specs/pages.md §7).
//
// Everything here is decided server-side. The client receives the CONTENT of
// only the panels it may see — the rest arrive as sealed placeholders (§11b
// decision 14) carrying nothing but their slot — because a hidden-but-delivered
// panel is a data leak (§7.1 rule 5), and the decision runs before
// serialisation rather than in the renderer.
//
// Three authorities, deliberately separate (§7.1b):
//
//	read     — may see the page and its panels. A panel's visibility IS its
//	           owning crew's visibility (§7.1 rule 2); a grant widens access to
//	           the PAGE and never to a crew's data (§7.1 rule 3), so a grantee
//	           still sees only what their own membership already permits.
//	produce  — may push payloads into named panels. Separate from viewer
//	           authority: a crew member who can SEE a panel cannot WRITE it
//	           (§7.1 rule 4).
//	write    — may edit the page spec. Authority over arrangement, never over
//	           content (§7.1b rule 2).
//
// §7 states the panel rule precisely and leaves the PAGE rule implicit, so the
// page rule is written down here, in one function (canSeePage) rather than in
// each endpoint's head:
//
//	a page is reached by its owner, by a workspace ADMIN/OWNER, by a member of
//	any crew that owns one of its panels, and by whoever a live grant names.
//
// An earlier build let membership of the workspace reach every page, which made
// `read` grants decide nothing — the contradiction pageReachRule
// (pages_grants_authz.go) records in full, along with why the PRD's own
// sentences ("three verbs, not one"; "the owner can grant read and write to
// others") cannot be satisfied under that reading. Reaching the page is still
// the easy half and reading a panel still the guarded one: a caller who reaches
// a page they hold no crew membership on is served §11b decision 14's sealed
// placeholders, which is exactly the shape §7.1b rule 2 describes.

import (
	"context"
	"fmt"
	"github.com/crewship-ai/crewship/internal/pages"
)

// pageViewer is one caller's standing in the workspace, loaded once per
// request: their workspace role and the crews they belong to.
type pageViewer struct {
	UserID string
	Role   string
	Crews  map[string]bool
}

// isWorkspaceMember answers the `workspace` subject (#2533 §3/1): a HUMAN
// with a membership in this workspace. Role is what RequireWorkspace resolved
// from workspace_members for this request, so a non-member never gets here
// with one; an agent's viewer (agentViewer) carries neither a user nor a
// role, and that is what keeps "everyone in the workspace" from meaning "every
// container in it".
func (v *pageViewer) isWorkspaceMember() bool {
	return v != nil && v.UserID != "" && v.Role != ""
}

func (h *PageHandler) loadViewer(ctx context.Context, wsID, userID string) (*pageViewer, error) {
	v := &pageViewer{UserID: userID, Role: RoleFromContext(ctx), Crews: map[string]bool{}}
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `
		SELECT cm.crew_id
		FROM crew_members cm
		JOIN crews c ON c.id = cm.crew_id
		WHERE cm.user_id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL`, userID, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		v.Crews[id] = true
	}
	return v, rows.Err()
}

// canSeePanel answers §7.1 rule 2: "A panel's visibility is its owning crew's
// visibility. panel.owner_crew_id is not decoration; it is the ACL."
//
// A `false` here does not delete the panel from the response — §11b decision
// 14 replaces it with the sealed placeholder, so the page has the same shape
// for everyone (§2.3) — but it does delete everything ABOUT it: no schema, no
// payload, no producer, no SLA, no state. The decision is made here, once,
// server-side, and never in the renderer, because a hidden-but-delivered panel
// is a data leak (§7.1 rule 5).
//
// The ADMIN carve-out is not a favour: effectiveRole already takes the max of
// workspace and crew role (helpers.go), so an ADMIN sees the crew's panels
// through the ordinary path anyway. Denying it here would only make the two
// paths disagree.
//
// A grant does NOT appear in this check, and that is §7.1 rule 3 in code: "A
// grant widens access to the page, never to a crew's data. A grantee still
// sees only the panels their own crew membership and workspace role already
// permit" — otherwise a page owner could use a grant to leak their crew's
// panel to somebody outside it.
func (h *PageHandler) canSeePanel(viewer *pageViewer, p *panelRecord) bool {
	if viewer == nil {
		return true
	}
	return pages.CanSeePanel(viewer.Role, viewer.Crews[p.OwnerCrewID])
}

// The paths by which a caller reaches a page, as the index spells them
// (pageListWire.Reach). The vocabulary is fixed and closed: a client keys on
// these strings, and the crew-bearing ones carry the crew's slug after the
// colon.
const (
	pageReachOwner      = "owner"       // owner_user_id is the caller
	pageReachRole       = "role"        // the caller's workspace role carries manage
	pageReachCrew       = "crew:"       // + slug: the caller belongs to the owning crew
	pageReachCrewShared = "crew_shared" // a document shared with a crew the caller is in: content only
	pageReachPanelCrew  = "panel_crew:" // + slug: the caller belongs to a crew owning a panel
	pageReachFolder     = "folder:"     // + slug: the folder the page is in names the caller in its ACL (#2533)
	pageReachGrant      = "grant"       // a live grant names the caller or one of their crews
)

// pageReach lists the paths by which THIS viewer reaches the page, in a fixed
// order — owner, role, the owning crew, one entry per distinct crew of theirs
// that owns a panel (in the page's panel order), the folder, grant — and
// returns nothing when they reach it by none. folderSlug is the slug of the
// page's folder when that folder's ACL names the viewer (folderACLReach,
// pages_folder_acl.go) and "" otherwise; like `granted`, it is a verdict over
// records loaded in bulk, never a lookup made here. It is the caller's own standing rendered back to
// them and nothing else: no other subject, no grant row, no issuer appears in
// it, which is what lets the index send it on every row it already shows.
//
// It costs no statement. ownerCrewSlug comes from whatever read rendered the
// page's owner, and granted is the grant reader's verdict over records loaded
// in bulk (liveGrantsIn, pages_grants_authz.go) — this function must never go
// and fetch either, because a per-page lookup here would make the permission
// check the slow part of the listing.
//
// The panel arm is canSeePanel's membership half; its role half is the `role`
// arm above it. Reachability therefore still agrees with panel visibility —
// a viewer served a panel through a path that refused them the page would be
// a bug in whichever of the two was written second — and
// pageReachedWithoutGrant is defined as "this list is non-empty" so the two
// cannot be edited apart.
func (h *PageHandler) pageReach(rec *pageRecord, ownerCrewSlug string, panels []*panelRecord, viewer *pageViewer, folderSlug string, granted bool) []string {
	var out []string
	if rec.PrivateAudience {
		if privatePageViewer(rec, viewer) {
			if rec.OwnerUserID == viewer.UserID {
				return []string{pageReachOwner}
			}
			return []string{pageReachRole}
		}
		return nil
	}
	if rec.OwnerUserID != "" && rec.OwnerUserID == viewer.UserID {
		out = append(out, pageReachOwner)
	}
	if canRole(viewer.Role, "manage") {
		out = append(out, pageReachRole)
	}
	if rec.OwnerCrewID != "" && viewer.Crews[rec.OwnerCrewID] {
		out = append(out, pageReachCrew+ownerCrewSlug)
	}
	seen := map[string]bool{}
	for _, p := range panels {
		if !viewer.Crews[p.OwnerCrewID] || seen[p.OwnerCrewID] {
			continue
		}
		seen[p.OwnerCrewID] = true
		out = append(out, pageReachPanelCrew+p.OwnerCrew)
	}
	if folderSlug != "" {
		out = append(out, pageReachFolder+folderSlug)
	}
	if granted {
		out = append(out, pageReachGrant)
	}
	return out
}

// pageReachedWithoutGrant answers the part of page reachability that needs no
// grant lookup: ownership, the workspace role, and "may this viewer see any
// panel on this page at all". It is pageReach with the grant arm off, and it
// is defined that way rather than restated so the index's `reach` and the
// single-page verdict (canSeePage) are one function's opinion. The owning
// crew's slug is never compared, only printed, so no caller of this predicate
// needs to have loaded it.
//
// A nil viewer means an unscoped render (Create and Update echo the page back
// to the author, Import to the importer); those callers have already made their
// own decision and pageDocument serves them everything.
func (h *PageHandler) pageReachedWithoutGrant(rec *pageRecord, panels []*panelRecord, viewer *pageViewer) bool {
	if viewer == nil {
		return true
	}
	return len(h.pageReach(rec, "", panels, viewer, "", false)) > 0
}

// canSeePage is the page-level twin of canSeePanel: may this caller open this
// page at all. See pageReachRule (pages_grants_authz.go) for the decision it
// implements and the endpoints that must call it.
//
// A false is a 404, not a 403 — a page outside the caller's reach must look
// exactly like one that does not exist, or the endpoint becomes an existence
// oracle for every page in the workspace. That is the same posture §11b
// decision 14 takes for a panel, one level up.
//
// The grant lookup comes after the free arms because it costs a query, and
// it goes through grantsFor so the issuer's use-time standing is re-derived
// here exactly as it is for `produce` and `write` (§7.1b). The folder arm is
// last and costs one more statement, only when the page is filed: the folder's
// ACL names the viewer, or it does not (#2533 §3/3).
func (h *PageHandler) canSeePage(ctx context.Context, wsID string, rec *pageRecord,
	panels []*panelRecord, viewer *pageViewer) (bool, error) {
	if rec.PrivateAudience {
		return privatePageViewer(rec, viewer), nil
	}
	if h.pageReachedWithoutGrant(rec, panels, viewer) {
		return true, nil
	}
	grants, err := h.grantsFor(ctx, wsID, rec, viewer)
	if err != nil {
		return false, err
	}
	if anyGrantReachesPage(grants) {
		return true, nil
	}
	verdict, err := h.folderACLVerdictFor(ctx, rec, viewer)
	if err != nil {
		return false, err
	}
	return verdict.read, nil
}

// anyGrantReachesPage is the shared verdict over an already-resolved grant set,
// so the single-page path (canSeePage) and the bulk listing path
// (PageHandler.List) reach it by the same route.
func anyGrantReachesPage(grants []pageGrant) bool {
	for _, g := range grants {
		if reachesPage(g.Level) {
			return true
		}
	}
	return false
}

// pageGrant is one row of page_grants as the checks read it.
type pageGrant struct {
	Level    string
	PanelIDs []string // nil = every panel; only meaningful for level = produce
}

// grantsFor — which grants apply to this caller — lives in
// pages_grants_authz.go, together with the use-time evaluation of the
// authorising human that every grant read is subject to (§7.1b). It is one
// function rather than a query in each consumer for one reason: a grant read
// that skipped the issuer check would be a privilege-escalation primitive, and
// the way to make that impossible is to leave nowhere to skip it from.

// covers reports whether a produce grant reaches this panel. A NULL panel_ids
// covers every panel; a list covers exactly what it names, so an agent granted
// produce on one panel cannot overwrite another agent's panel on the same page
// (§7.1b).
func (g pageGrant) covers(panelID string) bool {
	if g.PanelIDs == nil {
		return true
	}
	for _, id := range g.PanelIDs {
		if id == panelID {
			return true
		}
	}
	return false
}

// isPageOwner reports whether the caller IS the page's owner — the user named
// in owner_user_id, or a member of the crew named in owner_crew_id (§7.1
// rule 1: exactly one of the two) while that crew is not deleted and belongs
// to the page's workspace. A deleted crew owns nothing (#5259): its
// crew_members rows can outlive it (a restore, an older build), and they
// must not keep owner rights. pageOwnerForDelegation, pageGrantIssuerCurrent
// and the issuer_standing arm of page_grant_verdicts read the same rule.
func (h *PageHandler) isPageOwner(ctx context.Context, wsID, userID string, rec *pageRecord) bool {
	owner, err := h.ownsPage(ctx, wsID, userID, rec)
	return err == nil && owner
}

// ownsPage is isPageOwner for a caller that tells "no" from "could not read".
func (h *PageHandler) ownsPage(ctx context.Context, wsID, userID string, rec *pageRecord) (owner bool, err error) {
	if rec.OwnerUserID != "" {
		return rec.OwnerUserID == userID, nil
	}
	if rec.OwnerCrewID == "" {
		return false, nil
	}
	err = h.pageAuthReader(ctx).QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM crew_members cm JOIN crews c ON c.id = cm.crew_id
		 WHERE cm.crew_id = ? AND cm.user_id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL)`,
		rec.OwnerCrewID, userID, wsID).Scan(&owner)
	return owner, err
}

// mayEditSpec answers the `write` verb for every kind of page and artifact:
// its owner, the members of its owning crew, and whoever holds Edit through a
// page grant or a folder. The workspace OWNER and ADMIN roles are not Edit:
// they read other people's artifacts, audited (mayReadWholeArtifact), and an
// administrator who needs to change one gives themselves Edit, which is
// recorded. A private page takes no grants, so only its owner edits it.
func (h *PageHandler) mayEditSpec(ctx context.Context, wsID, userID, role string, rec *pageRecord) bool {
	if rec.PrivateAudience {
		return rec.OwnerUserID != "" && rec.OwnerUserID == userID
	}
	if h.isPageOwner(ctx, wsID, userID, rec) {
		return true
	}
	viewer, err := h.loadViewer(ctx, wsID, userID)
	if err != nil {
		return false
	}
	viewer.Role = role
	grants, err := h.grantsFor(ctx, wsID, rec, viewer)
	if err != nil {
		return false
	}
	for _, g := range grants {
		if g.Level == pageGrantWrite {
			return true
		}
	}
	// `w` on the folder the page is in is `write` on the page (#2533 §3/2-3),
	// and it is subject to the same whole-document check as a page `write`
	// (#2502): requireProjectDefinitions runs after this, not instead of it.
	verdict, err := h.folderACLVerdictFor(ctx, rec, viewer)
	if err != nil {
		return false
	}
	return verdict.write
}

// mayProduce answers §7.1 rule 4 — "Only the declared producer may write a
// panel's payload" — for a caller on the PUBLIC surface, which is always a
// human (agents reach the platform through the sidecar).
//
// The reasoning, because the rule is easy to get wrong in either direction:
//
//   - An explicit `produce` grant covering the panel is always sufficient. It
//     is the mechanism §7.1b defines for exactly this, and it is journalled
//     when it is issued.
//   - For a `routine` or `agent` producer there IS a stronger identity
//     available — the run, the token — so a human pushing by hand is refused
//     unless they hold that grant. Letting an admin write an agent's panel
//     would forge that agent's data, and provenance would then record a
//     producer that did not produce it.
//   - For a `script` or `webhook` producer there is no identity to check
//     against: `script/watch-services.sh` is a name, not a principal, and the
//     script runs under whichever human's CLI token invoked it. The honest
//     gate is therefore "who may act as this page's producer at all" — the
//     page's owner, or, for a webhook issued before migration 20261222140000,
//     a workspace ADMIN/OWNER. What a person sends or sets up themselves is decided by
//     mayProduceByHand, which has no role arm.
//
// Returns the reason on refusal so the 403, the journal entry and the owner's
// notification all say the same thing. A check that could not read its own
// state is an error, never a refusal.
func (h *PageHandler) mayProduce(ctx context.Context, wsID, userID, role string, rec *pageRecord, panel *panelRecord) (bool, string, error) {
	// Read visibility must never turn role management or an ordinary legacy
	// produce grant into control of another human's private output.
	if rec.PrivateAudience && !privatePageCustodian(rec, &pageViewer{UserID: userID, Role: role}) {
		return false, "private output production requires its custodian or workspace OWNER", nil
	}
	viewer, err := h.loadViewer(ctx, wsID, userID)
	if err != nil {
		return false, "", fmt.Errorf("read the caller's crew membership: %w", err)
	}
	grants, err := h.grantsFor(ctx, wsID, rec, viewer)
	if err != nil {
		return false, "", fmt.Errorf("read the page's grants: %w", err)
	}
	for _, g := range grants {
		if g.Level == pageGrantProduce && g.covers(panel.PanelID) {
			return true, "", nil
		}
	}
	switch panel.ProducerKind {
	case "script", "webhook":
		owner, err := h.ownsPage(ctx, wsID, userID, rec)
		if err != nil {
			return false, "", fmt.Errorf("read the page's owner crew: %w", err)
		}
		if owner || canRole(role, "manage") {
			return true, "", nil
		}
		return false, "panel " + panel.PanelID + " is produced by " + panel.producerRef() +
			"; pushing to it needs a produce grant, or ownership of the page", nil
	default:
		return false, "panel " + panel.PanelID + " is produced by " + panel.producerRef() +
			"; only that producer may write it, and a human push needs an explicit produce grant", nil
	}
}

// mayProduceByHand is mayProduce for a person who pushes data themselves or
// issues a webhook that will. A workspace role reads other people's pages and
// does not write them, so an ADMIN or OWNER needs what anybody else needs: to
// own the page, or a produce grant.
func (h *PageHandler) mayProduceByHand(ctx context.Context, wsID, userID string, rec *pageRecord, panel *panelRecord) (bool, string, error) {
	return h.mayProduce(ctx, wsID, userID, "MEMBER", rec, panel)
}

// pageOwnerUserID returns the user to notify about something that happened to
// this page, or "" when the page is crew-owned (in which case the notification
// goes to the workspace rather than to a person).
func pageOwnerUserID(rec *pageRecord) string { return rec.OwnerUserID }
