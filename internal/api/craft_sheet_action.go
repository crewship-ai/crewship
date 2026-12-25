package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

type sheetSortKey struct {
	Column string `json:"column"`
	Order  string `json:"order"`
}

type sheetActionRequest struct {
	Header   *bool          `json:"header,omitempty"`
	Language string         `json:"language,omitempty"`
	By       []sheetSortKey `json:"by,omitempty"`
	Session  string         `json:"sessionId"`
	Pin      string         `json:"enginePin"`
	Base     string         `json:"baseVersion"`
	Attempt  string         `json:"attemptId"`
	Action   string         `json:"action"`
	Sheet    string         `json:"sheet"`
	Range    string         `json:"range"`
	UndoOf   string         `json:"undoOf,omitempty"`
	Count    *int           `json:"count,omitempty"`
}

var sheetLineActions = [...]string{"insert_rows", "delete_rows", "insert_columns", "delete_columns", "sort"}

func (a sheetActionRequest) plan() (sheetedit.Request, error) {
	if a.Action != "sort" && (a.Header != nil || a.Language != "" || a.By != nil) {
		return sheetedit.Request{}, mooring.ErrInvalid
	}
	if a.Action == "undo" && strings.HasPrefix(a.UndoOf, "lines:sha256:") && a.Range == "" && a.Sheet == "" && a.Count == nil {
		return sheetedit.Request{}, nil
	}
	if a.UndoOf != "" {
		return sheetedit.Request{}, mooring.ErrInvalid
	}
	var value any
	switch a.Action {
	case "sort":
		if a.Count != nil || a.Header == nil || a.Language == "" {
			return sheetedit.Request{}, mooring.ErrInvalid
		}
		value = map[string]any{"range": a.Range, "header": a.Header, "by": a.By, "language": a.Language}
	case "insert_rows", "insert_columns":
		value = []any{struct {
			Before string `json:"before"`
			Count  *int   `json:"count,omitempty"`
		}{a.Range, a.Count}}
	case "delete_rows", "delete_columns":
		if a.Count != nil {
			return sheetedit.Request{}, mooring.ErrInvalid
		}
		value = []string{a.Range}
	default:
		return sheetedit.Request{}, mooring.ErrInvalid
	}
	if strings.TrimSpace(a.Sheet) == "" || len(a.Range) > 32 {
		return sheetedit.Request{}, mooring.ErrInvalid
	}
	raw, err := json.Marshal(map[string]any{"sheets": []any{map[string]any{"sheet": a.Sheet, a.Action: value}}})
	if err != nil {
		return sheetedit.Request{}, err
	}
	return sheetedit.Parse(raw, CraftAgentFormulaRefusal)
}

type sheetSortHint struct {
	Range    string   `json:"range"`
	Headings []string `json:"headings,omitempty"`
	Header   bool     `json:"header"`
}

type sheetActionOffer struct {
	SortHints map[string]sheetSortHint     `json:"sortHints,omitempty"`
	Version   string                       `json:"version"`
	Sheets    []string                     `json:"sheets"`
	Actions   map[string]sheetActionOption `json:"actions"`
}

type sheetActionOption struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
}

type sheetActionReceipt struct {
	Version   string `json:"version"`
	Base      string `json:"baseVersion"`
	Hash      string `json:"contentHash"`
	Operation string `json:"operationId"`
}

// An attempt belongs to one admitted editor. Only the fingerprint of the
// command is kept, never a sheet name or range in the audit log.
func actionOperation(entry *craftNativeSession, attempt string) string {
	return "lines:" + craftContentHash([]byte(entry.id+"\x00"+attempt))
}

func (d *craftNativeDocumentsHTTP) sheetAction(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r, e, s, app, err := d.bind(r)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if !s.Workbook() || app.ChatSheetPreviewOnly {
		craftNativeDocumentError(w, errCraftNativeAccess)
		return
	}
	ctx := r.Context()
	if !d.human.apps.allows(ctx, e.application, craftSnapshotOperation("save")) {
		d.human.apps.refuse(w, ctx, e.application)
		return
	}
	gen := r.Header.Get("X-Craft-Generation")
	generation, err := craftNativeGeneration(gen)
	if err != nil {
		replyError(w, 400, "Invalid editor generation.")
		return
	}
	l := mooring.EditLease{Scope: e.scope, Holder: craftNativePrincipal(e), Generation: generation}
	if e.chatID != "" {
		if !e.realtimeWrite || gen != craftRealtimeGeneration {
			craftNativeDocumentError(w, errCraftNativeAccess)
			return
		}
		ctx = context.WithValue(ctx, craftRealtimeWriteKey{}, true)
	}
	var a sheetActionRequest
	var plan sheetedit.Request
	var base int64
	post := r.Method == http.MethodPost
	attempt := r.URL.Query().Get("attemptId")
	if post {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&a) != nil || dec.Decode(new(any)) != io.EOF || a.Session != e.id || a.Pin != s.EnginePin() {
			replyError(w, 400, "Invalid Sheet action or editor binding.")
			return
		}
		base, err = craftNativeVersion(a.Base)
		if err != nil {
			replyError(w, 400, "Invalid base version.")
			return
		}
		plan, err = a.plan()
		if err != nil {
			replyError(w, 400, "Choose one row or column action and a valid range on an existing sheet.")
			return
		}
		attempt = a.Attempt
	}
	if (post || attempt != "") && !mooring.ValidNativeAttemptID(attempt) {
		replyError(w, 400, "Invalid attemptId.")
		return
	}
	op := actionOperation(e, attempt)
	canonical, _ := json.Marshal(a)
	digest := craftContentHash(canonical)
	lookup := func() bool {
		var receipt sheetActionReceipt
		// Recheck the human's current rights even when returning a past receipt.
		// The publication below repeats this check with the head CAS.
		err := s.WithConcurrentWorkbookAuthority(ctx, l, func(tx *sql.Tx) error {
			if e.chatID == "" {
				if err := d.human.leases.CheckWrite(ctx, tx, l); err != nil {
					return err
				}
			}
			if attempt == "" {
				return nil
			}
			var saved string
			err := tx.QueryRowContext(ctx, `SELECT o.version,o.base_version,o.digest,json_extract(f.value,'$.hash')
 FROM craft_version_ops o JOIN artifact_versions v USING(workspace_id,page_id,version),json_each(v.manifest_json,'$.files') f
 WHERE o.workspace_id=? AND o.page_id=? AND o.actor_kind='human' AND o.actor_id=? AND o.operation_id=?
 AND f.key=json_extract(v.manifest_json,'$.entry_point')`, e.scope.WorkspaceID, e.scope.ArtifactID, e.source.UserID, op).Scan(&receipt.Version, &receipt.Base, &saved, &receipt.Hash)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if post && saved != digest {
				return artifacts.ErrVersionConflict
			}
			receipt.Hash = "sha256:" + receipt.Hash
			receipt.Operation = op
			return nil
		})
		if err != nil {
			craftNativeDocumentError(w, err)
			return true
		}
		if receipt.Version == "" {
			return false
		}
		writeJSON(w, 200, receipt)
		return true
	}
	if lookup() {
		return
	}
	if !post && attempt != "" {
		replyCode(w, 404, "unconfirmed", "No committed action found.")
		return
	}
	state, err := s.Read(ctx, e.scope)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if post && state.LatestVersion != base {
		if lookup() {
			return
		}
		craftNativeDocumentError(w, artifacts.ErrVersionConflict)
		return
	}
	if !d.auditRead(w, r, e, state.LatestVersion) {
		return
	}
	f, err := s.DocumentFile(state.Manifest)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	agents := d.human.agents
	profile, ok := d.profile(e.application)
	var engine sheetedit.Engine
	if ok && agents != nil && agents.config.SheetEdit != nil {
		engine = agents.config.SheetEdit(profile)
	}
	reason := ""
	switch {
	case len(f.Content) > sheetedit.MaxFileBytes && a.Action != "undo":
		reason = "Sheet actions require a workbook of at most 8 MiB."
	case engine == nil:
		reason = "The Sheet engine is unavailable."
	case !agents.sheetMadeHere(ctx, e.scope.WorkspaceID, e.scope.ArtifactID):
		reason = "Rows and columns can only be changed in a workbook created in Crewship."
	case len(craftWorkbookEditSignatures(f.Content)) != 0:
		reason = "This workbook is signed."
	default:
		if known, err := craftWorkbookLocksKnown(f.Content); err != nil || !known {
			reason = "Workbook protection cannot be verified."
		}
	}
	if !post {
		sheets := []string{}
		hints := make(map[string]sheetSortHint)
		if reason == "" {
			book, err := sheetproof.Read(ctx, f.Content)
			if err == nil && book.Fixed == "" {
				for _, sheet := range book.Sheets {
					if !sheet.Hidden && !sheet.Locks.On {
						sheets = append(sheets, sheet.Name)
						if area, labels, header := sheet.SortHint(); area.Row1 > 0 {
							hints[sheet.Name] = sheetSortHint{Range: area.String(), Headings: labels, Header: header}
						}
					}
				}
			}
			if len(sheets) == 0 {
				reason = "No visible, unprotected sheet supports these actions."
			}
		}
		actions := map[string]sheetActionOption{}
		for _, name := range sheetLineActions {
			actions[name] = sheetActionOption{Available: reason == "", Reason: reason}
		}
		writeJSON(w, 200, sheetActionOffer{SortHints: hints, Version: strconv.FormatInt(state.LatestVersion, 10), Actions: actions, Sheets: sheets})
		return
	}
	if reason != "" {
		replyCode(w, 422, "action_unavailable", reason)
		return
	}
	source := craftSheetSavedByEditor
	var candidate []byte
	if a.Action == "undo" {
		// Only the predecessor of this person's own action, still at the head.
		var previous int64
		err = d.human.pages.db.QueryRowContext(ctx, `SELECT base_version FROM craft_version_ops WHERE workspace_id=? AND page_id=? AND version=? AND actor_kind='human' AND actor_id=? AND operation_id=? AND engine_pin=?`, e.scope.WorkspaceID, e.scope.ArtifactID, base, e.source.UserID, a.UndoOf, s.EnginePin()).Scan(&previous)
		if errors.Is(err, sql.ErrNoRows) {
			craftNativeDocumentError(w, artifacts.ErrVersionConflict)
			return
		}
		if err != nil {
			craftNativeDocumentError(w, err)
			return
		}
		candidate, ok = craftWorkbookVersionFile(ctx, s, e, previous)
		if !ok {
			replyCode(w, 409, "cannot_undo", "The preceding version is unavailable.")
			return
		}
		source = craftSheetSavedByUndo
	} else {
		active, cancel := context.WithTimeout(ctx, craftNativeChatRunEngineWindow)
		defer cancel()
		result, err := plan.Apply(active, engine, f.Content)
		if err != nil {
			var problem *sheetedit.Problem
			if errors.As(err, &problem) {
				replyCode(w, 422, "action_refused", problem.Why)
			} else {
				replyCode(w, 422, "action_refused", "The workbook change could not be verified.")
			}
			return
		}
		candidate = result.File
	}
	hash := craftContentHash(candidate)
	if hash == craftContentHash(f.Content) {
		replyCode(w, 422, "unchanged", "The action would not change the workbook.")
		return
	}
	upload, err := s.ReserveUpload(ctx, e.scope, craftNativeReservation(int64(len(candidate))))
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	defer upload.Close()
	recorded := false
	record := func(ctx context.Context, tx *sql.Tx, rc artifacts.VersionReceipt, native []byte) error {
		recorded = true
		if err := craftSheetRecord(e.scope, e.application, e.source.UserID, source)(ctx, tx, rc, native); err != nil {
			return err
		}
		return recordCraftVersionOps(ctx, tx, craftVersionOps{WorkspaceID: e.scope.WorkspaceID, PageID: e.scope.ArtifactID, Version: rc.Version, BaseVersion: base, ActorKind: "human", ActorID: e.source.UserID, ChatID: e.chatID, OperationID: op, EnginePin: s.EnginePin(), Calculate: "calculated", Ops: craftWorkbookTouchedUnknown(), Digest: digest})
	}
	var saved mooring.NativeSaveReceipt
	if e.chatID != "" {
		saved, err = s.SaveConcurrentWorkbook(upload.Context(ctx), l, base, op, hash, candidate, record, nil)
	} else {
		saved, err = s.SaveAttemptRecorded(upload.Context(ctx), l, base, op, hash, candidate, attempt, record)
	}
	// A lease save can return a matching snapshot without calling record.
	// Two different commands can produce identical bytes, so compare the
	// operation digest even on that path.
	if errors.Is(err, artifacts.ErrVersionConflict) || (err == nil && !recorded) {
		if lookup() {
			return
		}
		err = artifacts.ErrVersionConflict
	}
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if source == craftSheetSavedByEditor && d.computed != nil {
		d.computed(profile, candidate)
	}
	writeJSON(w, 201, sheetActionReceipt{saved.Version, a.Base, hash, op})
}
