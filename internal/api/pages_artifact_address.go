package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

/*
 * Short addresses: /artifacts/<name>. A name belongs to one artifact in the
 * whole installation. It grants nothing: opening it takes the same right as
 * opening the artifact, and a name that is free, reserved or somebody else's
 * answers the same way.
 */

// artifactAddressTriesPerHour bounds how many names one person can try, so
// the answer "not free" cannot be used to list the names of others.
const (
	artifactAddressTriesPerHour = 30
	artifactAddressTriesBurst   = 10
)

const (
	auditActionArtifactAddressSet      = "artifact.address_set"
	auditActionArtifactAddressReassign = "artifact.address_reassigned"
	auditActionArtifactAddressRemove   = "artifact.address_removed"
)

var (
	artifactAddressName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$`)
	// What an ID looks like: those of generateCUID and UUIDs.
	artifactAddressLikeID = regexp.MustCompile(`^(c[a-z0-9]{20,}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)
	// Words the interface uses, or may use, for a view of its own.
	artifactAddressReserved = strings.Fields(`access account admin all api app apps archive archived artifact artifacts assets auth
		crewship create data delete design docs draft drafts edit favorites files folder folders guest guests help home index
		library login logout mine new null page pages preview private public recent search settings share shared static
		status system templates trash undefined user users version versions view workspace workspaces`)
)

var errArtifactAddressTaken = errors.New("artifact address is not free")
var errArtifactAddressReserved = errors.New("artifact address belonged to another artifact of this workspace")

type artifactAddressResponse struct {
	// Name is the address in use; empty without one.
	Name string `json:"name"`
	URL  string `json:"url"`
	// Earlier names still open the artifact.
	Earlier []string `json:"earlier"`
}

type artifactAddressTargetResponse struct {
	PageID      string `json:"page_id"`
	WorkspaceID string `json:"workspace_id"`
	// Version is the shared version; 0 tells the owner that nothing is shared yet.
	Version int64 `json:"version"`
}

func artifactAddressURL(name string) string {
	if name == "" {
		return ""
	}
	return "/artifacts/" + name
}

// artifactAddressFree reports whether nothing in the installation uses name:
// an address, or an ID or slug that an older link may hold.
func artifactAddressFree(ctx context.Context, tx *sql.Tx, name, except string) (bool, error) {
	if artifactAddressLikeID.MatchString(name) || slices.Contains(artifactAddressReserved, name) {
		return false, nil
	}
	var used bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_addresses WHERE name=?1) OR EXISTS(SELECT 1 FROM pages WHERE id=?1) OR EXISTS(SELECT 1 FROM pages WHERE slug=?1 AND id<>?2)`, name, except).Scan(&used)
	return !used, err
}

// artifactAddressVariant is a free name close to the one asked for.
func artifactAddressVariant(ctx context.Context, tx *sql.Tx, name, except string) (string, error) {
	base := strings.TrimRight(name[:min(len(name), 55)], "-")
	for n := 2; n < 12; n++ {
		ending := fmt.Sprint(n)
		if n > 9 {
			ending = strings.ToLower(rand.Text()[:8])
		}
		variant := base + "-" + ending
		if free, err := artifactAddressFree(ctx, tx, variant, except); err != nil || free {
			return variant, err
		}
	}
	return "", nil
}

func readArtifactAddress(ctx context.Context, q pageAuthQueryer, k artifacts.VersionKey) (out artifactAddressResponse, err error) {
	out.Earlier = []string{}
	rows, err := q.QueryContext(ctx, `SELECT name,is_current FROM artifact_addresses WHERE workspace_id=? AND page_id=? AND released_at IS NULL ORDER BY created_at DESC,name`, k.WorkspaceID, k.PageID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var current bool
		if err = rows.Scan(&name, &current); err != nil {
			return out, err
		}
		if current {
			out.Name, out.URL = name, artifactAddressURL(name)
		} else {
			out.Earlier = append(out.Earlier, name)
		}
	}
	return out, rows.Err()
}

// artifactAddressChange runs change in one transaction with the check that
// the caller may share this artifact now, and answers with the addresses after it.
func (h *PageHandler) artifactAddressChange(w http.ResponseWriter, r *http.Request, k artifacts.VersionKey, change func(ctx context.Context, tx *sql.Tx, actor string) error) error {
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	actor, err := h.artifactProjectAuthority(r, k, true, true)(ctx, tx)
	if err != nil {
		return err
	}
	if change != nil {
		if err = change(ctx, tx, actor); err != nil {
			return err
		}
	}
	out, err := readArtifactAddress(ctx, tx, k)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// auditArtifactChange records what a person did to an artifact in the same
// transaction. fields never hold content. What a client did has no user.
func (h *PageHandler) auditArtifactChange(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, actor, action string, fields map[string]any) error {
	metadata, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	user := sql.NullString{String: actor, Valid: !strings.HasPrefix(actor, clientActorPrefix) && !strings.HasPrefix(actor, "agent:")}
	return execOneRow(ctx, tx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		generateCUID(), k.WorkspaceID, user, action, "page", k.PageID, string(metadata), tsformat.Format(h.clock.Now()))
}

// GetArtifactAddress shows the addresses of an artifact to those who may change them.
func (h *PageHandler) GetArtifactAddress(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	if err := h.artifactAddressChange(w, r, k, nil); err != nil {
		artifactProjectError(w, err)
	}
}

func (h *PageHandler) PutArtifactAddress(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	var p struct {
		Name string `json:"name"`
		// Reassign is the decision of a workspace owner or admin to give this
		// artifact a name that another one of the workspace had.
		Reassign bool `json:"reassign"`
	}
	if !artifactProjectDecode(w, r, &p) {
		return
	}
	if !artifactAddressName.MatchString(p.Name) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "An address has 3 to 64 characters: small letters, digits and hyphens, with a letter or digit at both ends.", "code": "artifact_address_invalid"})
		return
	}
	if user := UserFromContext(r.Context()); user != nil {
		if allowed, wait := h.addressTries.Allow(h.clock.Now(), user.ID); !allowed {
			w.Header().Set("Retry-After", fmt.Sprint(pages.RetryAfterSeconds(wait)))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many addresses tried. Wait before you try another one.", "code": "artifact_address_tries"})
			return
		}
	}
	var variant string
	err := h.artifactAddressChange(w, r, k, func(ctx context.Context, tx *sql.Tx, actor string) error {
		before, err := readArtifactAddress(ctx, tx, k)
		if err != nil || before.Name == p.Name {
			return err
		}
		action := auditActionArtifactAddressSet
		fields := map[string]any{"name": p.Name, "previous": before.Name}
		var workspace string
		var page, released sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT workspace_id,page_id,released_at FROM artifact_addresses WHERE name=?`, p.Name).Scan(&workspace, &page, &released)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			var free bool
			if free, err = artifactAddressFree(ctx, tx, p.Name, k.PageID); err != nil {
				return err
			}
			if !free {
				err = errArtifactAddressTaken
			}
		case err != nil:
			return err
		case workspace == k.WorkspaceID && page.String == k.PageID:
			// Its own earlier name, also one it had given up.
		case workspace == k.WorkspaceID && (!page.Valid || released.Valid):
			role, roleErr := h.liveContentHumanRole(ctx, k.WorkspaceID, actor)
			if roleErr != nil {
				return roleErr
			}
			switch {
			case !workspaceArtifactReader(role):
				err = errArtifactAddressTaken
			case !p.Reassign:
				err = errArtifactAddressReserved
			default:
				action = auditActionArtifactAddressReassign
				if page.Valid {
					fields["from_page_id"] = page.String
				}
			}
		default:
			err = errArtifactAddressTaken
		}
		if errors.Is(err, errArtifactAddressTaken) {
			if variant, err = artifactAddressVariant(ctx, tx, p.Name, k.PageID); err == nil {
				err = errArtifactAddressTaken
			}
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE artifact_addresses SET is_current=0 WHERE page_id=? AND is_current=1`, k.PageID); err != nil {
			return err
		}
		if err = execOneRow(ctx, tx, `INSERT INTO artifact_addresses(name,workspace_id,page_id,is_current,created_at) VALUES(?,?,?,1,?)
			ON CONFLICT(name) DO UPDATE SET page_id=excluded.page_id,is_current=1,released_at=NULL WHERE artifact_addresses.workspace_id=excluded.workspace_id`,
			p.Name, k.WorkspaceID, k.PageID, tsformat.Format(h.clock.Now())); err != nil {
			return err
		}
		return h.auditArtifactChange(ctx, tx, k, actor, action, fields)
	})
	switch {
	case errors.Is(err, errArtifactAddressTaken):
		body := map[string]any{"error": "This address is not free.", "code": "artifact_address_taken"}
		if variant != "" {
			body["error"], body["suggestion"] = "This address is not free. "+variant+" is.", variant
		}
		writeJSON(w, http.StatusConflict, body)
	case errors.Is(err, errArtifactAddressReserved):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Another artifact of this workspace had this address. Old links to it would open this one. Confirm to use it.", "code": "artifact_address_reassign"})
	case err != nil:
		artifactProjectError(w, err)
	}
}

// DeleteArtifactAddress gives up every address of the artifact: none of them
// opens it any more, and nobody else gets them.
func (h *PageHandler) DeleteArtifactAddress(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	err := h.artifactAddressChange(w, r, k, func(ctx context.Context, tx *sql.Tx, actor string) error {
		before, err := readArtifactAddress(ctx, tx, k)
		if err != nil || before.Name == "" && len(before.Earlier) == 0 {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE artifact_addresses SET is_current=0,released_at=? WHERE page_id=? AND released_at IS NULL`, tsformat.Format(h.clock.Now()), k.PageID); err != nil {
			return err
		}
		return h.auditArtifactChange(ctx, tx, k, actor, auditActionArtifactAddressRemove, map[string]any{"name": before.Name, "earlier": before.Earlier})
	})
	if err != nil {
		artifactProjectError(w, err)
	}
}

// ResolveArtifactAddress says which artifact a short address opens for this
// caller. It names no workspace, so the caller's right is checked in the
// workspace the name belongs to; every reason not to open is the same 404.
func (h *PageHandler) ResolveArtifactAddress(w http.ResponseWriter, r *http.Request) {
	artifactCommentHeaders(w)
	missing := func() { replyError(w, http.StatusNotFound, "artifact not found") }
	name, user := r.PathValue("name"), UserFromContext(r.Context())
	if user == nil || !artifactAddressName.MatchString(name) {
		missing()
		return
	}
	var k artifacts.VersionKey
	var owner, role string
	var shared int64
	// Membership gives the request its workspace; the right to read is below.
	err := h.db.QueryRowContext(r.Context(), `SELECT p.workspace_id,p.id,COALESCE(p.owner_user_id,''),hd.shared_version,m.role FROM artifact_addresses a
		JOIN pages p ON p.id=a.page_id AND p.workspace_id=a.workspace_id
		JOIN artifact_version_heads hd ON hd.page_id=p.id AND hd.workspace_id=p.workspace_id
		JOIN workspaces w ON w.id=p.workspace_id AND w.deleted_at IS NULL
		JOIN workspace_members m ON m.workspace_id=p.workspace_id AND m.user_id=?
		WHERE a.name=? AND a.released_at IS NULL`, user.ID, name).Scan(&k.WorkspaceID, &k.PageID, &owner, &shared, &role)
	if errors.Is(err, sql.ErrNoRows) || err == nil && shared == 0 && owner != user.ID {
		missing()
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "resolve artifact address", err)
		return
	}
	r = r.WithContext(context.WithValue(context.WithValue(r.Context(), ctxWorkspaceID, k.WorkspaceID), ctxRole, role))
	// Opening the artifact comes next and records an administrator's read.
	r, _ = withArtifactReadAudit(r)
	if err = h.artifactProjectCheck(r, k, false); err != nil {
		if !errors.Is(err, artifacts.ErrVersionNotFound) && !errors.Is(err, errArtifactProjectAccess) && !errors.Is(err, artifacts.ErrVersionAuthority) && !errors.Is(err, artifacts.ErrDisabled) {
			// A failure of the server says nothing about the address, so an
			// open page does not take it for a lost one.
			replyInternalError(w, h.logger, "authorize artifact address", err)
			return
		}
		missing()
		return
	}
	writeJSON(w, http.StatusOK, artifactAddressTargetResponse{PageID: k.PageID, WorkspaceID: k.WorkspaceID, Version: shared})
}
