package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// The tools an agent adds content with. They need no exact-run consent and no
// workspace flag: each one checks the run and the owner's permission itself
// (pages_artifact_content.go). None of them returns text somebody else wrote.

const (
	artifactContentTargets = "artifact_content_targets"
	artifactEntryAdd       = "artifact_entry_add"
	artifactContentRequest = "artifact_content_request"
	artifactContentMaxBody = 256 << 10
)

// artifactContentOperation reads the request and reports which content tool it
// calls; for any other it leaves the body as it was and reports none.
func artifactContentOperation(r *http.Request) ([]byte, string) {
	head, err := io.ReadAll(io.LimitReader(r.Body, artifactContentMaxBody+1))
	rest := r.Body
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), rest), rest}
	if err != nil || len(head) > artifactContentMaxBody {
		return nil, ""
	}
	var body struct {
		Operation string `json:"operation"`
	}
	if json.Unmarshal(head, &body) != nil {
		return nil, ""
	}
	switch body.Operation {
	case artifactContentTargets, artifactEntryAdd, artifactContentRequest:
		return head, body.Operation
	}
	return nil, ""
}

type artifactContentTargetsResponse struct {
	Apps []artifactContentTarget `json:"apps"`
	Next string                  `json:"next"`
}

type artifactContentTarget struct {
	Slug        string                      `json:"slug"`
	Name        string                      `json:"name"`
	Collections []artifactContentCollection `json:"collections"`
}

type artifactContentCollection struct {
	Collection string                 `json:"collection"`
	DateField  string                 `json:"date_field"`
	Fields     []artifactContentField `json:"fields"`
	// Photos: an entry here can have photos.
	Photos bool `json:"photos,omitempty"`
	// Waiting is what this chat proposed and the person has not decided about.
	Waiting []artifactContentWaiting `json:"waiting,omitempty"`
}

type artifactContentWaiting struct {
	Date   string `json:"date"`
	Text   bool   `json:"text,omitempty"`
	Photos int    `json:"photos,omitempty"`
}

type artifactContentField struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Required bool     `json:"required,omitempty"`
	Options  []string `json:"options,omitempty"`
}

func artifactContentCollections(places []appkit.EntryPlace) []artifactContentCollection {
	out := []artifactContentCollection{}
	for _, place := range places {
		collection := artifactContentCollection{Collection: place.Collection, DateField: place.DateField, Photos: place.Photos}
		for _, field := range place.Fields {
			collection.Fields = append(collection.Fields, artifactContentField{Name: field.Name, Kind: field.Kind, Required: field.Required, Options: field.Options})
		}
		out = append(out, collection)
	}
	return out
}

func (h *PageHandler) artifactContentTool(w http.ResponseWriter, r *http.Request, operation string, raw []byte) {
	a, _ := r.Context().Value(artifactRunKey{}).(*artifactRunAuthority)
	var body struct {
		Operation string          `json:"operation"`
		Slug      string          `json:"slug"`
		Payload   json.RawMessage `json:"payload"`
	}
	var input artifactEntryInput
	payload := []string{}
	if operation == artifactEntryAdd {
		payload = []string{"collection", "date", "values", "version", "photos"}
	}
	// The names in values are those of the App, so any spelling is allowed there.
	if artifacts.DecodeDataJSON(raw, &body, "operation", "slug", "payload") != nil || len(body.Payload) > 0 && artifacts.DecodeDataJSON(body.Payload, &input, payload...) != nil ||
		operation != artifactEntryAdd && body.Slug != "" {
		replyError(w, http.StatusBadRequest, "invalid closed artifact request")
		return
	}
	switch operation {
	case artifactContentTargets:
		h.listArtifactContentTargets(w, r, a)
	case artifactContentRequest:
		h.requestArtifactContent(w, r, a)
	default:
		h.addArtifactEntry(w, r, a, body.Slug, input)
	}
}

// inArtifactContentRun runs do in one transaction with the check of the run.
func (h *PageHandler) inArtifactContentRun(ctx context.Context, a *artifactRunAuthority, do func(ctx context.Context, tx *sql.Tx) error) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if err := h.checkArtifactContentRun(ctx, a); err != nil {
		return err
	}
	if err := do(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *PageHandler) listArtifactContentTargets(w http.ResponseWriter, r *http.Request, a *artifactRunAuthority) {
	out := artifactContentTargetsResponse{Apps: []artifactContentTarget{}}
	err := h.inArtifactContentRun(r.Context(), a, func(ctx context.Context, tx *sql.Tx) error {
		apps, err := h.artifactContentPages(ctx, tx, a.WorkspaceID, a.HumanUserID, a.AgentID)
		for _, app := range apps {
			if len(app.Allowed) == 0 {
				continue
			}
			collections := artifactContentCollections(app.Allowed)
			for i := range collections {
				if collections[i].Waiting, err = artifactContentWaits(ctx, tx, a, app.ID, collections[i].Collection); err != nil {
					return err
				}
			}
			out.Apps = append(out.Apps, artifactContentTarget{Slug: app.Slug, Name: app.Name, Collections: collections})
		}
		return err
	})
	if err != nil {
		artifactContentError(w, err)
		return
	}
	out.Next = "Add with artifact_entry_add. If the person means a page or a list that is not here, call artifact_content_request; do not guess."
	if len(out.Apps) == 0 {
		out.Next = "The person has not let you add to any page yet. Call artifact_content_request once; it shows them a card to choose one."
	}
	writeJSON(w, http.StatusOK, out)
}

// artifactContentWaits lists what the agent proposed in this chat.
func artifactContentWaits(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority, page, collection string) ([]artifactContentWaiting, error) {
	rows, err := tx.QueryContext(ctx, `SELECT document_id,sum(kind='text'),sum(kind='photo') FROM artifact_entry_proposals WHERE workspace_id=? AND page_id=? AND collection=? AND agent_id=? AND chat_id=? GROUP BY document_id ORDER BY document_id DESC LIMIT 20`, a.WorkspaceID, page, collection, a.AgentID, a.ChatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []artifactContentWaiting
	for rows.Next() {
		var w artifactContentWaiting
		if err := rows.Scan(&w.Date, &w.Text, &w.Photos); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

type artifactEntryInput struct {
	Collection string         `json:"collection"`
	Date       string         `json:"date"`
	Values     map[string]any `json:"values"`
	Version    int64          `json:"version"`
	// Photos replace those of the entry; left out, they stay.
	Photos *[]artifactEntryPhotoInput `json:"photos"`
}

type artifactEntryResponse struct {
	// State is added, changed or unchanged.
	State string `json:"state"`
	// Version of the entry, for changing it.
	Version int64  `json:"version"`
	Date    string `json:"date"`
	URL     string `json:"url"`
	Next    string `json:"next,omitempty"`
}

func (h *PageHandler) addArtifactEntry(w http.ResponseWriter, r *http.Request, a *artifactRunAuthority, slug string, input artifactEntryInput) {
	collection, date := input.Collection, input.Date
	day, err := time.Parse(time.DateOnly, date)
	// Tomorrow is today somewhere east of the server.
	if err != nil || day.After(h.clock.Now().UTC().AddDate(0, 0, 1)) || day.Year() < 1900 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "date is the day of the entry, written as YYYY-MM-DD and not in the future.", "code": "entry_date"})
		return
	}
	if err := checkEntryPhotoInput(input.Photos); err != nil {
		artifactFilesRefusal(w, err, true)
		return
	}
	if err := h.inArtifactContentRun(r.Context(), a, func(context.Context, *sql.Tx) error { return nil }); err != nil {
		artifactContentError(w, err)
		return
	}
	// The same allowance as a person's forms, for each agent.
	if allowed, wait := h.formSends.Allow(h.clock.Now(), "agent:"+a.AgentID); !allowed {
		w.Header().Set("Retry-After", fmt.Sprint(pages.RetryAfterSeconds(wait)))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many entries at once. Wait a moment; this one was not saved.", "code": "entry_limit"})
		return
	}
	missing := func() {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "You may not add to this list of this page. artifact_content_targets lists what you may add to; artifact_content_request asks the person for another one.", "code": "content_not_allowed"})
	}
	k := artifacts.VersionKey{WorkspaceID: a.WorkspaceID}
	if err := h.db.QueryRowContext(r.Context(), `SELECT id FROM pages WHERE workspace_id=? AND slug=?`, a.WorkspaceID, slug).Scan(&k.PageID); errors.Is(err, sql.ErrNoRows) {
		missing()
		return
	} else if err != nil {
		artifactContentError(w, err)
		return
	}
	authorize := func(ctx context.Context, tx *sql.Tx) (string, error) {
		ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
		if err := h.checkArtifactContentRun(ctx, a); err != nil {
			return "", err
		}
		var live int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_content_consents c JOIN pages p ON p.id=c.page_id AND p.workspace_id=c.workspace_id AND p.owner_user_id=c.granted_by_user_id AND COALESCE(p.owner_crew_id,'')='' AND p.archived_at IS NULL
			WHERE c.workspace_id=? AND c.page_id=? AND c.agent_id=? AND c.granted_by_user_id=? AND c.ended_at IS NULL AND EXISTS(SELECT 1 FROM json_each(c.collections_json) WHERE value=?)`, k.WorkspaceID, k.PageID, a.AgentID, a.HumanUserID, collection).Scan(&live); err != nil {
			return "", err
		}
		if live != 1 {
			return "", errArtifactRefNotFound
		}
		// Cleaning photos can take a while. The right to every source is decided
		// again in the transaction that saves.
		if _, err := h.resolveEntryPhotos(r.WithContext(ctx), tx, input.Photos); err != nil {
			return "", err
		}
		return "agent:" + a.AgentID + ":" + a.RunID, nil
	}
	var photos *[]artifacts.EntryPhoto
	var written artifacts.Entry
	read := func(app []byte) (artifacts.Entry, error) {
		for _, place := range appkit.EntryPlaces(app) {
			if place.Collection != collection {
				continue
			}
			if input.Photos != nil && len(*input.Photos) > 0 && !place.Photos {
				return artifacts.Entry{}, &artifactSourceError{http.StatusConflict, "entry_photos_not_shown", "", "This page shows no photos in " + collection + ", so nothing was saved. Its card in app.json needs \"photos\": true; tell the person, or add the entry without photos."}
			}
			row, err := place.Row(date, input.Values)
			if err != nil {
				return artifacts.Entry{}, err
			}
			value, err := artifacts.MarshalDataJSON(row)
			if err != nil {
				return artifacts.Entry{}, err
			}
			empty, err := artifacts.MarshalDataJSON(place.Day(date))
			return artifacts.Entry{Collection: collection, ID: date, Value: value, Day: empty, Photos: photos}, err
		}
		return artifacts.Entry{}, errArtifactContentNoPlace
	}
	audit := func(ctx context.Context, tx *sql.Tx, state string, entry artifacts.Entry) error {
		action := auditActionArtifactEntryAdded
		if state == artifacts.EntryChanged {
			action = auditActionArtifactEntryChanged
		}
		written = entry
		details := map[string]any{"agent_id": a.AgentID, "run_id": a.RunID, "chat_id": a.ChatID, "collection": entry.Collection, "document": entry.ID}
		if entry.Photos != nil {
			details["photos"] = len(*entry.Photos)
		}
		// What waits is for the owner alone, and administrators read this.
		return h.auditArtifactChange(ctx, tx, k, a.HumanUserID, action, details)
	}
	var state string
	var saved int64
	write := func() (err error) {
		state, saved, err = artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true, Waits: h.agentRowsWait(r, k), TeamPhotos: !artifactTeamPhotosWait}).WriteEntry(r.Context(), k, input.Version, authorize,
			artifacts.Proposer{AgentID: a.AgentID, RunID: a.RunID, ChatID: a.ChatID, HumanUserID: a.HumanUserID}, read, audit)
		return err
	}
	if input.Photos == nil || len(*input.Photos) == 0 {
		if input.Photos != nil {
			photos = &[]artifacts.EntryPhoto{}
		}
		err = write()
	} else {
		err = h.withEntryPhotos(r, k, *input.Photos, authorize, read, func(cleaned []artifacts.EntryPhoto) error {
			photos = &cleaned
			return write()
		})
	}
	var invalid *appkit.FormError
	var exists *artifacts.EntryExistsError
	if errors.As(err, &exists) && exists.Waits {
		// The refusal shows the entry, and its transaction is gone. So the chat
		// remembers first; the agent gets nothing when that fails.
		if noted := h.noteWaitingEntry(r.Context(), exists.UpdatedBy); noted != nil {
			err = noted
		}
	}
	switch {
	case errors.Is(err, errArtifactRefNotFound):
		missing()
	case errors.As(err, &invalid):
		lines := make([]string, len(invalid.Problems))
		for i, p := range invalid.Problems {
			lines[i] = strings.TrimSpace(p.Field + " " + p.Message)
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Nothing was saved: " + strings.Join(lines, "; ") + ".", "code": "entry_invalid"})
	case errors.Is(err, errArtifactContentNoPlace), errors.Is(err, artifacts.ErrVersionNotFound):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "The page people see has no such collection for entries. Read artifact_content_targets again.", "code": "content_no_place"})
	case errors.As(err, &exists):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "You already wrote an entry for this day. To change it, send the whole new entry, with what should stay, and this version. Photos stay unless you send photos; then send all of them.", "code": "entry_exists", "version": exists.Version, "entry": exists.Value, "photos": exists.Photos})
	case errors.Is(err, artifacts.ErrEntryOfOthers):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Somebody else wrote or changed the entry of this day, so you cannot change it. Tell the person; nothing was saved.", "code": "entry_of_others"})
	case errors.Is(err, artifacts.ErrDataConflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "The entry you want to change is no longer there. Nothing was saved.", "code": "entry_gone"})
	case errors.Is(err, artifacts.ErrEntryPhotosFull):
		writeJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf("An entry holds at most %d photos, with those the person has not decided about. Nothing was saved.", artifacts.MaxEntryPhotos), "code": "entry_photos_full"})
	case errors.Is(err, artifacts.ErrProposalsFull):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Too much waits for the person in this page already. Ask them to decide about it first; nothing was saved.", "code": "proposals_full"})
	case err != nil:
		entryPhotosError(w, err)
	default:
		out := artifactEntryResponse{State: state, Version: saved, Date: date, URL: artifactProjectURL(k.PageID, k.WorkspaceID, 0)}
		clients, _ := h.dataClients(r.Context(), k, nil)
		out.Next = artifactEntryNext(written, clients)
		writeJSON(w, http.StatusOK, out)
	}
}

// artifactContentRequestReceipt ends the agent's turn: the card's answer
// starts the next one.
type artifactContentRequestReceipt struct {
	Status    string `json:"status"`
	RequestID string `json:"request_id,omitempty"`
	EndTurn   bool   `json:"end_turn"`
	Next      string `json:"next"`
}

// requestArtifactContent records that the agent asked to add content. The
// agent names no App: the person picks one of their own on the card.
func (h *PageHandler) requestArtifactContent(w http.ResponseWriter, r *http.Request, a *artifactRunAuthority) {
	out := artifactContentRequestReceipt{Status: "asked", EndTurn: true,
		Next: "The person sees a card with their pages. End your turn now with one short sentence and do not ask again. If they allow it, you get a new message and finish the work then."}
	err := h.inArtifactContentRun(r.Context(), a, func(ctx context.Context, tx *sql.Tx) error {
		apps, err := h.artifactContentPages(ctx, tx, a.WorkspaceID, a.HumanUserID, a.AgentID)
		if err != nil {
			return err
		}
		open := 0
		for _, app := range apps {
			if app.open() {
				open++
			}
		}
		if open == 0 {
			out = artifactContentRequestReceipt{Status: "nothing_to_ask", Next: "The person owns no page with a dated list or table, such as a diary. Tell them; do not create one unless they ask."}
			if len(apps) > 0 {
				out.Next = "You may already add to every page of this person that takes entries. Call artifact_content_targets."
			}
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_content_requests(id,workspace_id,chat_id,agent_id,human_user_id,run_id,created_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT(run_id) DO NOTHING`,
			"acr_"+generateCUID(), a.WorkspaceID, a.ChatID, a.AgentID, a.HumanUserID, a.RunID, tsformat.Format(h.clock.Now())); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT id FROM artifact_content_requests WHERE run_id=?`, a.RunID).Scan(&out.RequestID)
	})
	if err != nil {
		artifactContentError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// artifactEntryNext tells the agent what the person still has to do.
func artifactEntryNext(e artifacts.Entry, clients bool) string {
	var next []string
	var waits []string
	if e.TextWaits {
		waits = append(waits, "the text")
	}
	if e.PhotosWait == 1 {
		waits = append(waits, "1 photo")
	} else if e.PhotosWait > 1 {
		waits = append(waits, fmt.Sprintf("%d photos", e.PhotosWait))
	}
	if len(waits) > 0 {
		next = append(next, "Not on the page yet: "+strings.Join(waits, " and ")+". The person decides about it in the page, under Waiting for you. Tell the person.")
	}
	if e.Hidden && clients {
		next = append(next, "Clients of the page see the entry when the person selects Show. Tell the person.")
	}
	if e.Kept > 0 {
		next = append(next, "Photos the page already has stay; only a person removes them.")
	}
	return strings.Join(next, " ")
}
