package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/mooring"
	"modernc.org/sqlite"
)

// Craft presence: who has a native Word or Sheet open and who edits it now.
//
// It is the Docs presence hub (documents_presence.go) behind the Craft read
// authority, not a second presence: the same rooms, TTL, limits, colours and
// removal on revoke. Only editors also see the live
// edit-lease holder, a person or an agent. The wire extends the Docs peer with
// kind and editing, so a later co-editing runtime can fill the same list.

// craftPresenceInterval is slower than Docs: there are no carets to follow.
const craftPresenceInterval = 2 * time.Second

type craftPresencePeer struct {
	documentPresencePeer
	// Kind is "human" or "agent".
	Kind string `json:"kind"`
	// Editing: this person or agent holds the edit lease now.
	Editing *bool `json:"editing,omitempty"`
}

type craftPresenceResponse struct {
	Peers []craftPresencePeer `json:"peers"`
	Color int                 `json:"color"`
	// Editing: the caller holds the lease, in this tab or another one.
	Editing *bool `json:"editing,omitempty"`
	// Version is the latest saved version, only for a caller who may read it.
	Version string `json:"version,omitempty"`
	// SharedVersion is the version its owner shared, when there is one.
	SharedVersion string `json:"shared_version,omitempty"`
	TTL           int64  `json:"ttl_ms"`
	Interval      int64  `json:"interval_ms"`
}

// craftPresenceState is what one heartbeat reads in its authority transaction.
type craftPresenceState struct {
	canEdit        bool
	name           string
	holder         mooring.EditLeasePrincipal
	holderName     string
	latest, shared int64
}

// presence is one heartbeat: authorize the live read, record this tab, and
// return who else is here, who edits and which version is current.
func (m *craftNativeHTTP) presence(hub *documentPresenceHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !m.enabled || m.pages == nil || m.clock == nil || hub == nil {
			replyError(w, 503, "native Craft unavailable")
			return
		}
		source, err := craftNativeHuman(r.Context())
		if err != nil {
			craftNativeHTTPError(w, err)
			return
		}
		var input struct {
			Client string `json:"client"`
			Leave  bool   `json:"leave"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || !documentPresenceClientPattern.MatchString(input.Client) {
			replyError(w, 400, "presence needs a tab id")
			return
		}
		user, workspace := UserFromContext(r.Context()), WorkspaceIDFromContext(r.Context())
		rec, err := m.pages.loadPageForRead(r.Context(), workspace, r.PathValue("slug"))
		if err != nil {
			craftPresenceRefusal(w, err)
			return
		}
		room := documentPresenceRoom(workspace, rec.ID)
		scope := mooring.EditLeaseScope{WorkspaceID: workspace, ArtifactID: rec.ID}
		state, err := m.presenceState(r.Context(), source, scope)
		if err != nil {
			// Without an answer nobody is told anything, and the tab keeps only
			// the rest of its TTL.
			if !craftPresenceUnanswered(err) {
				hub.drop(room, user.ID)
			}
			craftPresenceRefusal(w, err)
			return
		}
		if input.Leave {
			hub.leave(room, user.ID, input.Client)
			writeJSON(w, 200, craftPresenceResponse{Peers: []craftPresencePeer{}, TTL: documentPresenceTTL.Milliseconds(), Interval: craftPresenceInterval.Milliseconds()})
			return
		}
		if documentPresenceBeforeBeat != nil {
			documentPresenceBeforeBeat()
		}
		color, people, ok := hub.beatAs(room, user.ID, input.Client, user.SessionID, user.TokenID, state.name, "", "")
		// As in Docs: a revocation that landed after the authorization must not
		// leave the revoked tab listed for a TTL.
		if !auth.StreamCredentialCurrent(r.Context()) {
			hub.leave(room, user.ID, input.Client)
			replyError(w, 404, "document not found")
			return
		}
		if !ok {
			replyError(w, 429, "too many people on this document right now")
			return
		}
		out := craftPresenceResponse{Color: color, TTL: documentPresenceTTL.Milliseconds(), Interval: craftPresenceInterval.Milliseconds()}
		out.Peers, out.Editing = craftPresencePeers(room, user.ID, people, state)
		if state.latest > 0 {
			out.Version = strconv.FormatInt(state.latest, 10)
		}
		if state.shared > 0 {
			out.SharedVersion = strconv.FormatInt(state.shared, 10)
		}
		writeJSON(w, 200, out)
	}
}

// craftPresenceUnanswered reports that the database did not answer, so the
// caller's access is not known. Every other error is a refusal.
func craftPresenceUnanswered(err error) bool {
	var database *sqlite.Error
	return errors.As(err, &database) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, sql.ErrTxDone)
}

// craftPresenceRefusal answers 404 when access ended, after which a client
// stops asking, and 503 when it should ask again.
func craftPresenceRefusal(w http.ResponseWriter, err error) {
	if craftPresenceUnanswered(err) {
		replyError(w, 503, "presence is not available right now")
		return
	}
	replyError(w, 404, "document not found")
}

// IDs are stable for this server process and this document only. Never
// expose hub tab IDs or account IDs in a Craft presence response.
var craftPresenceKey = []byte(rand.Text())

func craftPresenceID(room, kind, id string) string {
	h := hmac.New(sha256.New, craftPresenceKey)
	h.Write([]byte(room + "\x00" + kind + "\x00" + id))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func craftPresencePeers(room, caller string, people []documentPresencePeer, state craftPresenceState) ([]craftPresencePeer, *bool) {
	peers := make([]craftPresencePeer, 0, len(people)+1)
	holder, human := strings.CutPrefix(state.holder.ActorID, "user:")
	listed := false
	add := func(kind, id, name string, color, tabs int, editing bool) {
		opaque := craftPresenceID(room, kind, id)
		// Project only Craft fields, even if a different client populated the hub.
		p := craftPresencePeer{Kind: kind, documentPresencePeer: documentPresencePeer{Client: opaque, UserID: opaque, Name: name, Color: color, Tabs: tabs}}
		if state.canEdit {
			p.Editing = &editing
		}
		peers = append(peers, p)
	}
	for _, person := range people {
		editing := human && person.UserID == holder
		listed = listed || editing
		add("human", person.UserID, person.Name, person.Color, person.Tabs, editing)
	}
	if !state.canEdit {
		return peers, nil
	}
	mine := human && holder == caller
	if state.holder.ActorID != "" && !listed && !mine {
		kind := "human"
		if !human {
			kind = "agent"
		}
		add(kind, holder, state.holderName, documentPresenceColour(nil, room, holder), 1, true)
	}
	return peers, &mine
}

// presenceState reads the caller's authority, names, live holder and versions
// in one transaction, so nothing here outlives the read right that covers it.
func (m *craftNativeHTTP) presenceState(ctx context.Context, source auth.OriginalCredential, scope mooring.EditLeaseScope) (craftPresenceState, error) {
	var state craftPresenceState
	tx, err := m.pages.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return state, err
	}
	defer func() { _ = tx.Rollback() }()
	proof, err := m.pageAuthorityForView(ctx, tx, source, scope, false, true)
	if err != nil {
		return state, err
	}
	// Private output has its custodian alone, as in Docs: an administrator's
	// audited read of it is no presence.
	if proof.record.PrivateAudience && proof.record.OwnerUserID != source.UserID {
		return state, errCraftNativeAccess
	}
	if state.name, err = craftPresenceMemberName(ctx, tx, scope.WorkspaceID, source.UserID); err != nil {
		return state, err
	}
	err = tx.QueryRowContext(ctx, `SELECT latest_version,shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, scope.WorkspaceID, scope.ArtifactID).Scan(&state.latest, &state.shared)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return state, err
	}
	// Read and Comment see the shared version only, so not that a newer exists.
	if !proof.privateRead {
		state.latest = 0
	}
	// Private read can come from crew membership alone. Require a separate
	// current Edit decision before even looking up the lease in this snapshot.
	if _, err := m.pageAuthority(ctx, tx, source, scope, true); err != nil {
		return state, nil
	}
	if err := m.checkChatSheetWrite(ctx, tx, scope, proof.application); err != nil {
		return state, nil
	}
	state.canEdit = true
	if state.holder, err = m.presenceHolder(ctx, tx, scope); err != nil || state.holder.ActorID == "" {
		return state, err
	}
	if user, human := strings.CutPrefix(state.holder.ActorID, "user:"); human {
		state.holderName, err = craftPresenceMemberName(ctx, tx, scope.WorkspaceID, user)
		return state, err
	}
	state.holderName = "Agent"
	if proof.privateRead {
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(name,''),'Agent') FROM agents WHERE id=? AND workspace_id=?`, strings.TrimPrefix(state.holder.ActorID, "agent:"), scope.WorkspaceID).Scan(&state.holderName)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
	}
	return state, err
}

// presenceHolder is the live lease holder, or none. A person whose editor
// connection closed (a closed tab, an ended access) no longer counts as
// editing while the rest of their lease runs out.
func (m *craftNativeHTTP) presenceHolder(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope) (mooring.EditLeasePrincipal, error) {
	var none, holder mooring.EditLeasePrincipal
	var boot string
	var expires int64
	err := tx.QueryRowContext(ctx, `SELECT actor_id,session_id,boot_id,expires_ns FROM mooring_edit_leases WHERE page_id=? AND workspace_id=?`, scope.ArtifactID, scope.WorkspaceID).Scan(&holder.ActorID, &holder.SessionID, &boot, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	currentBoot, now, err := m.clock.Now()
	if err != nil {
		return none, err
	}
	if holder.ActorID == "" || boot != currentBoot || int64(now) >= expires {
		return none, nil
	}
	if strings.HasPrefix(holder.ActorID, "user:") && !m.sessionConnected(holder) {
		return none, nil
	}
	return holder, nil
}

// craftPresenceMemberName is a member's display name, never an email.
func craftPresenceMemberName(ctx context.Context, tx *sql.Tx, workspace, user string) (string, error) {
	var name string
	err := tx.QueryRowContext(ctx, `SELECT coalesce(u.full_name,'') FROM users u JOIN workspace_members m ON m.user_id=u.id AND m.workspace_id=? WHERE u.id=?`, workspace, user).Scan(&name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if strings.TrimSpace(name) == "" {
		return "Workspace member", nil
	}
	return name, nil
}
