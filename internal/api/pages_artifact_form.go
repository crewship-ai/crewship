package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/pages"
)

/*
 * Forms of an App: a person who may change the App's data adds a row by
 * filling in a form instead of writing JSON. Fields and limits come from the
 * version the person sees, never from the request, and the server adds the
 * author and the time. An agent run cannot send a form or delete a row.
 */

const (
	artifactFormSendsPerHour = 60
	artifactFormSendsBurst   = 10
	// Twenty long answers fit, in any language.
	artifactFormMaxBody = 256 << 10
)

const (
	auditActionArtifactFormSent       = "artifact.form_sent"
	auditActionArtifactDataRowDeleted = "artifact.data_row_deleted"
)

var errFormKeepsAnswers = errors.New("form keeps answers per person")

var artifactFormKey = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

type artifactFormResponse struct {
	ID string `json:"id"`
	// Repeated: the same request had saved the row before.
	Repeated bool `json:"repeated"`
}

type artifactDataRowDeletedResponse struct {
	Deleted bool `json:"deleted"`
}

// artifactPersonOnly keeps agent runs out of auth, whatever their human may do.
func artifactPersonOnly(r *http.Request, auth artifacts.VersionAuthorize) artifacts.VersionAuthorize {
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		actor, err := auth(ctx, tx)
		if err != nil {
			return "", err
		}
		agent, _ := pageGrantCallerIsAgent(r.WithContext(ctx))
		if agent || UserFromContext(ctx) == nil || projectAgentFrom(ctx) != nil || InternalTokenWorkspaceFromContext(ctx) != "" || ctx.Value(artifactRunKey{}) != nil {
			return "", errArtifactProjectAccess
		}
		return actor, nil
	}
}

// artifactFormAuthority is the right to write data, from the latest version or
// the shared one. Only a form may write from the shared version: that is the
// App people fill in while a newer one is being prepared, and the values are
// checked against that very version.
func (h *PageHandler) artifactFormAuthority(r *http.Request, k artifacts.VersionKey, version int64) artifacts.VersionAuthorize {
	return artifactPersonOnly(r, func(ctx context.Context, tx *sql.Tx) (string, error) {
		ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
		if !h.artifactDataEnabled(ctx) {
			return "", artifacts.ErrDisabled
		}
		actor, err := h.artifactProjectAuthority(r, k, true, false)(ctx, tx)
		if err != nil {
			return "", err
		}
		return actor, artifactVersionInUse(ctx, tx, k, version)
	})
}

// artifactVersionInUse accepts the latest version and the shared one.
func artifactVersionInUse(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, version int64) error {
	var latest, shared int64
	if err := tx.QueryRowContext(ctx, `SELECT latest_version,shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&latest, &shared); err != nil {
		return err
	}
	if version != latest && (shared == 0 || version != shared) {
		return artifacts.ErrVersionConflict
	}
	return nil
}

// SendArtifactForm saves one filled-in form as a row of its collection.
func (h *PageHandler) SendArtifactForm(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	if err := h.artifactProjectCheck(r, k, true); err != nil {
		artifactDataError(w, err)
		return
	}
	var body struct {
		// Version is the code version the person has on screen.
		Version int64 `json:"version"`
		// Key is new for every filled-in form and the same when it is sent again.
		Key    string         `json:"key"`
		Values map[string]any `json:"values"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, artifactFormMaxBody+1))
	if err != nil || len(raw) > artifactFormMaxBody {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "The answers are too long together. Shorten them; nothing was saved.", "code": "form_too_long"})
		return
	}
	// The names in values are the author's, so any spelling and null are allowed there.
	if err := artifacts.DecodeDataJSON(raw, &body, "version", "key", "values"); err != nil {
		replyError(w, http.StatusBadRequest, "invalid form request")
		return
	}
	if body.Version < 1 || body.Version > artifacts.MaxDataVersion || !artifactFormKey.MatchString(body.Key) {
		replyError(w, http.StatusBadRequest, "version and a key of 16 to 64 letters, digits, _ or - are required")
		return
	}
	if user := UserFromContext(r.Context()); user != nil {
		if allowed, wait := h.formSends.Allow(h.clock.Now(), user.ID); !allowed {
			w.Header().Set("Retry-After", fmt.Sprint(pages.RetryAfterSeconds(wait)))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many forms sent. Wait a moment and send this one again; nothing was saved.", "code": "form_limit"})
			return
		}
	}
	name := r.PathValue("form")
	read := func(app []byte, actor string) (artifacts.FormRow, error) {
		form, ok := appkit.FindForm(app, name)
		if !ok {
			return artifacts.FormRow{}, artifacts.ErrVersionNotFound
		}
		if form.Answers {
			return artifacts.FormRow{}, errFormKeepsAnswers
		}
		row, err := form.Row(body.Values, h.clock.Now())
		if err != nil {
			return artifacts.FormRow{}, err
		}
		// The same answers with the same key are one form, however often they
		// arrive. Without the time, which differs each time.
		answers := map[string]any{}
		for field, value := range row {
			if field != appkit.FormSentAt {
				answers[field] = value
			}
		}
		identity, err := json.Marshal([]any{actor, k.PageID, name, body.Key, answers})
		if err != nil {
			return artifacts.FormRow{}, err
		}
		sum := sha256.Sum256(identity)
		value, err := artifacts.MarshalDataJSON(row)
		return artifacts.FormRow{Collection: form.Collection, ID: "f-" + hex.EncodeToString(sum[:20]), Value: value}, err
	}
	audit := func(ctx context.Context, tx *sql.Tx, actor string, row artifacts.FormRow) error {
		return h.auditArtifactChange(ctx, tx, k, actor, auditActionArtifactFormSent, map[string]any{"form": name, "collection": row.Collection, "document": row.ID, "version": body.Version})
	}
	id, repeated, err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).AddFormRow(r.Context(), k, body.Version, h.artifactFormAuthority(r, k, body.Version), read, audit)
	var invalid *appkit.FormError
	switch {
	case errors.As(err, &invalid):
		replyFormInvalid(w, invalid)
	case errors.Is(err, errFormKeepsAnswers):
		replyCode(w, http.StatusConflict, "form_answers", "This form keeps one set of answers for each person. Send it to the answers of the App; nothing was saved.")
	case errors.Is(err, artifacts.ErrVersionConflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "This version of the App is no longer in use. Open the current one and send the form again; nothing was saved.", "code": "form_changed"})
	case errors.Is(err, artifacts.ErrDataQuota):
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "There is no room for more entries in this form. Nothing was saved.", "code": "artifact_data_quota"})
	case err != nil:
		artifactDataError(w, err)
	default:
		writeJSON(w, http.StatusOK, artifactFormResponse{ID: id, Repeated: repeated})
	}
}

// DeleteArtifactDataRow removes one row of a collection for good.
func (h *PageHandler) DeleteArtifactDataRow(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	// First of all, so that a wrong request says nothing about a private page.
	if err := h.artifactProjectCheck(r, k, true); err != nil {
		artifactDataError(w, err)
		return
	}
	version, ok := dataCodeVersion(w, r)
	if !ok {
		return
	}
	ifVersion, err := strconv.ParseInt(r.URL.Query().Get("if_version"), 10, 64)
	if err != nil {
		artifactDataError(w, artifacts.ErrDataInvalid)
		return
	}
	collection, document := r.PathValue("collection"), r.PathValue("document")
	auth, _ := h.artifactDataAuthority(r, k, collection, version, true)
	err = artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).DeleteRow(r.Context(), k, collection, document, ifVersion, artifactPersonOnly(r, auth), func(ctx context.Context, tx *sql.Tx, actor string) error {
		return h.auditArtifactChange(ctx, tx, k, actor, auditActionArtifactDataRowDeleted, map[string]any{"collection": collection, "document": document, "document_version": ifVersion, "version": version})
	})
	switch {
	case errors.Is(err, artifacts.ErrDataRefreshing):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "This data is being refreshed right now. Delete the entry when the refresh has ended.", "code": "artifact_data_refreshing"})
	case err != nil:
		artifactDataError(w, err)
	default:
		writeJSON(w, http.StatusOK, artifactDataRowDeletedResponse{Deleted: true})
	}
}
