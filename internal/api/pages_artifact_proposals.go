package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// What agents propose for the entries of an App and its owner has not decided
// about. It has addresses of its own, for the controls of Crewship and people
// signed in to them: the App's data never holds it, so an App with its own
// script does not get it, and neither does a token or an agent.

const (
	auditActionArtifactEntryAccepted  = "artifact.entry_accepted"
	auditActionArtifactEntryDiscarded = "artifact.entry_discarded"
)

type artifactProposalsResponse struct {
	// CanDecide: the caller owns the App. Anybody else gets only what came from
	// their own messages.
	CanDecide bool               `json:"can_decide"`
	Proposals []artifactProposal `json:"proposals"`
}

type artifactProposal struct {
	ID         string `json:"id"`
	Collection string `json:"collection"`
	Document   string `json:"document"`
	// Kind is text or photo, and says which of the next two is there.
	Kind       string              `json:"kind"`
	Value      json.RawMessage     `json:"value,omitempty"`
	Photo      *artifactEntryPhoto `json:"photo,omitempty"`
	ProposedAt string              `json:"proposed_at"`
	// Stale: somebody changed the text of the entry since.
	Stale bool `json:"stale"`
	// CanAccept: the team can get it while clients see what they see now.
	CanAccept bool `json:"can_accept"`
	// CanShow: clients can get this and nothing else with it.
	CanShow bool `json:"can_show"`
	// NoPlace: this version of the App has no such collection, so the owner can
	// only discard it.
	NoPlace bool `json:"no_place,omitempty"`
}

func projectArtifactProposal(p artifacts.Proposal, owner bool) artifactProposal {
	out := artifactProposal{ID: p.ID, Collection: p.Collection, Document: p.Document, Kind: p.Kind, ProposedAt: p.ProposedAt, Stale: p.Stale, CanAccept: owner && p.CanAccept, CanShow: owner && p.CanShow}
	if p.Kind == artifacts.ProposalPhoto {
		out.Photo = &projectEntryPhotos(artifacts.DataDocument{Photos: []artifacts.EntryPhoto{p.Photo}}).Photos[0]
	} else {
		out.Value = p.Value
	}
	return out
}

// artifactProposalReader is the right to read the App now, for a person signed
// in here. Which proposals they get is decided in the same transaction.
func (h *PageHandler) artifactProposalReader(r *http.Request, k artifacts.VersionKey, version int64) (artifacts.VersionAuthorize, *artifactDataSelection) {
	reader, selection := h.artifactDataAuthority(r, k, "", version, false)
	person := artifactPersonOnly(r, reader)
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		if AuthKindFromContext(ctx) != AuthKindSession {
			return "", errArtifactContentSession
		}
		return person(ctx, tx)
	}, selection
}

func (h *PageHandler) startArtifactProposalRead(w http.ResponseWriter, r *http.Request) (*http.Request, artifacts.VersionKey, int64, bool) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return r, k, 0, false
	}
	r = ensureDesignAdminAuditRequest(r, false)
	if err := h.artifactProjectCheck(r, k, false); err != nil {
		artifactDataError(w, err)
		return r, k, 0, false
	}
	version, ok := dataCodeVersion(w, r)
	return r, k, version, ok
}

// nothingProposed answers the App of the owner, which asks every few seconds,
// without the writer lock. Everybody else, whose read may have to be recorded,
// and every refusal take the ordinary way.
func (h *PageHandler) nothingProposed(r *http.Request) bool {
	ctx := r.Context()
	k := artifacts.VersionKey{WorkspaceID: WorkspaceIDFromContext(ctx)}
	version, err := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64)
	user := UserFromContext(ctx)
	if err != nil || version < 1 || user == nil || !h.artifactDataEnabled(ctx) {
		return false
	}
	ref := r.PathValue("slug")
	if h.db.QueryRowContext(ctx, `SELECT id FROM pages WHERE workspace_id=?1 AND iif(substr(?2,1,1)='@',id=substr(?2,2),slug=?2) AND owner_user_id=?3`, k.WorkspaceID, ref, user.ID).Scan(&k.PageID) != nil {
		return false
	}
	auth, _ := h.artifactProposalReader(r, k, version)
	none, err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).NothingProposed(ctx, k, auth)
	return err == nil && none
}

// ListArtifactProposals returns what waits for the owner of an App.
func (h *PageHandler) ListArtifactProposals(w http.ResponseWriter, r *http.Request) {
	if h.nothingProposed(r) {
		artifactCommentHeaders(w)
		writeArtifactData(w, artifactProposalsResponse{CanDecide: true, Proposals: []artifactProposal{}})
		return
	}
	r, k, version, ok := h.startArtifactProposalRead(w, r)
	if !ok {
		return
	}
	auth, selection := h.artifactProposalReader(r, k, version)
	found, owner, err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).Proposals(r.Context(), k, auth)
	if err != nil {
		artifactProposalError(w, err)
		return
	}
	notifyDesignAdminAudit(r)
	out := artifactProposalsResponse{CanDecide: owner, Proposals: []artifactProposal{}}
	for _, p := range found {
		item := projectArtifactProposal(p, owner)
		if !slices.Contains(selection.collections, p.Collection) {
			if !owner {
				continue
			}
			item.NoPlace, item.CanAccept, item.CanShow = true, false, false
		}
		out.Proposals = append(out.Proposals, item)
	}
	writeArtifactData(w, out)
}

// GetArtifactProposalPhoto serves one copy of a proposed photo to those who may
// read the proposal.
func (h *PageHandler) GetArtifactProposalPhoto(w http.ResponseWriter, r *http.Request) {
	r, k, version, ok := h.startArtifactProposalRead(w, r)
	if !ok {
		return
	}
	auth, _ := h.artifactProposalReader(r, k, version)
	file, err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).ProposalPhotoFile(r.Context(), k, r.PathValue("proposal"), r.PathValue("sha256"), auth)
	if err != nil {
		artifactProposalError(w, err)
		return
	}
	notifyDesignAdminAudit(r)
	h.serveArtifactFile(w, r, k, file, cacheChecked)
}

// DecideArtifactProposal carries out what the owner decided about one proposal.
func (h *PageHandler) DecideArtifactProposal(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	var body struct {
		Decision artifacts.Decision `json:"decision"`
	}
	if !decodeArtifactProjectToolJSON(w, r, &body, 1<<10) {
		return
	}
	var notes auditNotes
	err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).Decide(r.Context(), k, r.PathValue("proposal"), body.Decision, h.artifactContentOwner(r, k), func(ctx context.Context, tx *sql.Tx, actor string, p artifacts.Proposal) error {
		fields := map[string]any{"proposal_id": p.ID, "kind": p.Kind}
		if body.Decision == artifacts.DecisionShow {
			return notes.keep(h.auditEntrySeen(ctx, tx, k, actor, auditActionArtifactEntryShown, p.Collection, p.Document, fields))
		}
		action := auditActionArtifactEntryAccepted
		if body.Decision == artifacts.DecisionDiscard {
			action = auditActionArtifactEntryDiscarded
		}
		fields["collection"], fields["document"] = p.Collection, p.Document
		return h.auditArtifactChange(ctx, tx, k, actor, action, fields)
	})
	if err != nil {
		artifactProposalError(w, err)
		return
	}
	notes.announce()
	writeJSON(w, http.StatusOK, artifactProposalDecided{Decided: true})
}

type artifactProposalDecided struct {
	Decided bool `json:"decided"`
}

func artifactProposalError(w http.ResponseWriter, err error) {
	refuse := func(code, text string) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": text, "code": code})
	}
	switch {
	case errors.Is(err, errArtifactContentSession):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Review what agents propose while signed in to Crewship. A token cannot do it.", "code": "content_needs_session"})
	case errors.Is(err, artifacts.ErrProposalShowsMore):
		refuse("proposal_shows_more", "Clients don't see this entry, and this would show them all of it. Accept it for the team, then show the entry.")
	case errors.Is(err, artifacts.ErrProposalHides):
		refuse("proposal_hides", "Clients see this entry and would lose it. Show this to clients too, or leave it for later.")
	case errors.Is(err, artifacts.ErrProposalNoPlace):
		refuse("proposal_no_place", "The App no longer has the collection this is for. Discard it.")
	case errors.Is(err, artifacts.ErrProposalNoClients):
		refuse("proposal_no_clients", "This App has no clients yet. Accept it for the team.")
	case errors.Is(err, artifacts.ErrDataConflict):
		refuse("proposal_stale", "Somebody changed the text of this entry since. Nothing was changed.")
	default:
		entryPhotoChangeError(w, err)
	}
}
