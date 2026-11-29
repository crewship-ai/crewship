package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Undo of an agent change of a workbook Sheet. With the change the server keeps, per operation,
// the values its range held before (the inverse, read through the engine). Undo reads the same
// ranges again and puts back only the cells that still hold what the agent wrote; a cell the
// person changed since is kept and counted skipped. Text constants keep their type and formulas
// are allowed for Undo only (craftNativeUndoContext). Excel-held values cannot be restored by
// re-entering their formulas, so changes that replace them have no inverse.

const (
	craftUndoMaxCells = 10000 // one range read (nativeAgentReadCells)
	craftUndoMaxRows  = 1000  // one range.setValues
	craftUndoMaxCols  = 200
)

type craftUndoRead struct{ sheet, rng, address string }

type craftUndoOp struct {
	Command string                     `json:"command"`
	Params  map[string]json.RawMessage `json:"params"`
}

type craftInverseEntry struct {
	Range  string  `json:"range"`
	Values [][]any `json:"values"`
}

// Older versions stored just the array, without distinguishing text and formulas.
type craftTypedInverse struct {
	Inputs []craftInverseEntry `json:"typedInputs"`
}

// craftUndoReads names the range each resolved operation wrote, its sheet apart.
func craftUndoReads(ops json.RawMessage) ([]craftUndoRead, bool) {
	var list []craftUndoOp
	if json.Unmarshal(ops, &list) != nil || len(list) == 0 {
		return nil, false
	}
	out := make([]craftUndoRead, 0, len(list))
	for _, op := range list {
		key := "range"
		if op.Command == "cell.set" {
			key = "cell"
		}
		var address string
		if json.Unmarshal(op.Params[key], &address) != nil {
			return nil, false
		}
		cut := strings.LastIndex(address, "!")
		if cut < 1 {
			return nil, false
		}
		sheet, rng := address[:cut], address[cut+1:]
		if len(sheet) >= 2 && sheet[0] == '\'' && sheet[len(sheet)-1] == '\'' {
			sheet = strings.ReplaceAll(sheet[1:len(sheet)-1], "''", "'")
		}
		area, ok := nativeAgentEngineRange(json.RawMessage(strconv.Quote(rng)))
		if !ok || area.cells() > craftUndoMaxCells || area.width() > craftUndoMaxCols {
			return nil, false
		}
		out = append(out, craftUndoRead{sheet: sheet, rng: rng, address: address})
	}
	return out, true
}

// craftInverseFrom keeps the input of each range before the change.
func craftInverseFrom(ops json.RawMessage, old [][][]any) (json.RawMessage, bool) {
	reads, ok := craftUndoReads(ops)
	if !ok || len(reads) != len(old) {
		return nil, false
	}
	out := make([]craftInverseEntry, len(reads))
	for i, rd := range reads {
		// Every cell of the range, as the engine read it: an answer that does not cover the whole
		// rectangle (fewer rows, a shorter row) leaves the change without an undo, never with a
		// partial one that would report cells it did not put back.
		area, ok := nativeAgentEngineRange(json.RawMessage(strconv.Quote(rd.rng)))
		if !ok || len(old[i]) != area.height() {
			return nil, false
		}
		for _, row := range old[i] {
			if len(row) != area.width() {
				return nil, false
			}
			for _, value := range row {
				switch value := value.(type) {
				case nil, bool, float64:
				case string:
					if len(value) > craftsession.MaxInputBytes || strings.ContainsRune(value, 0) {
						return nil, false
					}
				default:
					return nil, false
				}
			}
		}
		out[i] = craftInverseEntry{Range: rd.address, Values: old[i]}
	}
	raw, err := json.Marshal(craftTypedInverse{Inputs: out})
	return raw, err == nil
}

// craftUndoTouched names the cells touched since the agent's version by a logged operation of a
// later version; all reports that a later log said it does not know.
type craftUndoTouched struct {
	all   bool
	areas map[string][]nativeAgentEngineArea
}

func (t craftUndoTouched) has(sheet string, col, row int) bool {
	if t.all {
		return true
	}
	for _, a := range t.areas[strings.ToLower(sheet)] {
		if col >= a.col1 && col <= a.col2 && row >= a.row1 && row <= a.row2 {
			return true
		}
	}
	return false
}

// add reads one later version's logged operations: every range they name, or all when one names
// "*" (the editor did not know what it changed) or a range it cannot read.
func (t *craftUndoTouched) add(ops json.RawMessage) {
	var list []craftUndoOp
	if json.Unmarshal(ops, &list) != nil {
		return
	}
	for _, op := range list {
		var address string
		if json.Unmarshal(op.Params["range"], &address) != nil && json.Unmarshal(op.Params["cell"], &address) != nil {
			continue
		}
		sheet, area, ok := craftSheetAddress(address)
		if address == "*" || !ok {
			// Not knowing which cells, or an address it cannot read, counts as every cell.
			t.all = true
			return
		}
		if t.areas == nil {
			t.areas = map[string][]nativeAgentEngineArea{}
		}
		t.areas[strings.ToLower(sheet)] = append(t.areas[strings.ToLower(sheet)], area)
	}
}

// craftUndoCommands are the writes that put back the untouched cells, latest operation first,
// with how many cells come back and how many are kept. A cell comes back only when no later logged
// operation names it and its raw input in the head is exactly the one in the agent's version.
func craftUndoCommands(ops, inverse json.RawMessage, atAgent, current [][][]any, touched craftUndoTouched) ([]json.RawMessage, int, int, bool) {
	reads, ok := craftUndoReads(ops)
	var inv craftTypedInverse
	if !ok || json.Unmarshal(inverse, &inv) != nil || len(inv.Inputs) != len(reads) || len(current) != len(reads) || len(atAgent) != len(reads) {
		return nil, 0, 0, false
	}
	var commands []json.RawMessage
	skipped, restored := 0, 0
	for i := len(reads) - 1; i >= 0; i-- {
		area, _ := nativeAgentEngineRange(json.RawMessage(strconv.Quote(reads[i].rng)))
		h, w := area.height(), area.width()
		col0, row0, _ := nativeAgentEngineAddress(strings.SplitN(reads[i].rng, ":", 2)[0])
		restore := make([][]bool, h)
		all := true
		for r := 0; r < h; r++ {
			restore[r] = make([]bool, w)
			for c := 0; c < w; c++ {
				restore[r][c] = !touched.has(reads[i].sheet, col0+c, row0+r) && craftUndoSameInput(craftUndoCell(current[i], r, c), craftUndoCell(atAgent[i], r, c))
				if restore[r][c] {
					restored++
				} else {
					skipped++
					all = false
				}
			}
		}
		emit := func(r, c0, rows, cols int) {
			values := make([][]any, rows)
			empty := true
			for y := 0; y < rows; y++ {
				values[y] = make([]any, cols)
				for x := 0; x < cols; x++ {
					values[y][x] = craftUndoCell(inv.Inputs[i].Values, r+y, c0+x)
					if values[y][x] != nil && values[y][x] != "" {
						empty = false
					}
				}
			}
			rng := craftUndoA1(col0+c0, row0+r)
			if rows > 1 || cols > 1 {
				rng += ":" + craftUndoA1(col0+c0+cols-1, row0+r+rows-1)
			}
			params := map[string]any{"range": rng, "sheet": reads[i].sheet}
			command := "range.clear"
			if !empty {
				command, params["values"] = "range.setValues", values
			}
			raw, _ := json.Marshal(map[string]any{"command": command, "params": params})
			commands = append(commands, raw)
		}
		if all {
			for r := 0; r < h; r += craftUndoMaxRows {
				emit(r, 0, min(craftUndoMaxRows, h-r), w)
			}
			continue
		}
		for r := 0; r < h; r++ {
			for c := 0; c < w; {
				if !restore[r][c] {
					c++
					continue
				}
				end := c
				for end < w && restore[r][end] {
					end++
				}
				emit(r, c, 1, end-c)
				c = end
			}
		}
	}
	return commands, restored, skipped, true
}

func craftUndoCell(grid [][]any, r, c int) any {
	if r < len(grid) && c < len(grid[r]) {
		return grid[r][c]
	}
	return nil
}

// craftUndoSameInput: the cell's raw input (a formula as its text, a constant with its type) is
// the same in both reads, without normalizing: "001" is not 1. An empty cell reads as nil or "".
func craftUndoSameInput(a, b any) bool {
	blank := func(v any) bool { return v == nil || v == "" }
	if blank(a) || blank(b) {
		return blank(a) && blank(b)
	}
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(x) == string(y)
}

func craftUndoA1(col, row int) string {
	name := ""
	for col > 0 {
		col--
		name = string(rune('A'+col%26)) + name
		col /= 26
	}
	return name + strconv.Itoa(row)
}

// craftUndoReadValues reads the raw inputs of each affected range. Capture
// refuses ranges with held values because typing their formulas cannot put
// back the value saved by Excel. Comparing versions can still read them.
func craftUndoReadValues(ctx context.Context, inspect CraftNativeAgentInspect, p CraftNativeDocumentProfile, raw []byte, ops json.RawMessage, forRestore bool) ([][][]any, bool) {
	out, err := craftUndoInspectValues(ctx, inspect, p, raw, ops, forRestore)
	return out, err == nil
}

func craftUndoInspectValues(ctx context.Context, inspect CraftNativeAgentInspect, p CraftNativeDocumentProfile, raw []byte, ops json.RawMessage, forRestore bool) ([][][]any, error) {
	reads, ok := craftUndoReads(ops)
	if !ok || inspect == nil {
		return nil, errCraftNativeAgentUndoUnavailable
	}
	out := make([][][]any, len(reads))
	for i, rd := range reads {
		query, _ := json.Marshal(map[string]any{"command": "sheet.read", "params": map[string]any{"range": rd.rng, "sheet": rd.sheet, "formulas": true}})
		answer, err := inspect(craftNativeUndoContext(ctx), p, raw, query)
		var view struct {
			Result struct {
				Values     [][]any  `json:"values"`
				HeldValues []string `json:"heldValues"`
			} `json:"result"`
		}
		if err != nil {
			return nil, err
		}
		if json.Unmarshal(answer, &view) != nil || forRestore && len(view.Result.HeldValues) > 0 {
			return nil, errCraftNativeAgentUndoUnavailable
		}
		out[i] = view.Result.Values
	}
	return out, nil
}

func craftUndoCapture(ctx context.Context, inspect CraftNativeAgentInspect, p CraftNativeDocumentProfile, raw []byte, ops json.RawMessage) (json.RawMessage, bool) {
	old, ok := craftUndoReadValues(ctx, inspect, p, raw, ops, true)
	if !ok {
		return nil, false
	}
	return craftInverseFrom(ops, old)
}

// craftUndoReceipt answers an undo.
type craftUndoReceipt struct {
	Version string `json:"version"`
	// Restored and Skipped: the cells that got their old value back and the cells kept because
	// they were touched since the agent's change.
	Restored int64 `json:"restored"`
	Skipped  int64 `json:"skipped"`
	// SignatureInvalidated: the workbook's XML package signature was kept but no longer matches.
	SignatureInvalidated bool `json:"signature_invalidated,omitempty"`
}

func readCraftUndoReceipt(ctx context.Context, db pageAuthQueryer, scope mooring.EditLeaseScope, operationID string) (craftUndoReceipt, error) {
	var receipt craftUndoReceipt
	var version int64
	err := db.QueryRowContext(ctx, `SELECT version, restored, skipped FROM craft_version_undos
 WHERE workspace_id=? AND page_id=? AND operation_id=?`,
		scope.WorkspaceID, scope.ArtifactID, operationID).Scan(&version, &receipt.Restored, &receipt.Skipped)
	receipt.Version = strconv.FormatInt(version, 10)
	return receipt, err
}

// readUndoReceipt authorizes this request against current private history
// access. It never allocates an editor admission or acquires a lease.
func (d *craftNativeDocumentsHTTP) readUndoReceipt(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if d == nil || d.human == nil || !d.human.enabled || d.human.pages == nil {
		craftNativeDocumentError(w, mooring.ErrNativeDisabled)
		return
	}
	ctx := r.Context()
	source, err := craftNativeHuman(ctx)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	pages := d.human.pages
	tx, err := pages.db.BeginTx(ctx, nil)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	defer tx.Rollback()
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	workspace := WorkspaceIDFromContext(ctx)
	page, err := pages.loadPageForRead(ctx, workspace, r.PathValue("slug"))
	if err != nil {
		craftNativeDocumentError(w, errCraftNativeAccess)
		return
	}
	scope := mooring.EditLeaseScope{WorkspaceID: workspace, ArtifactID: page.ID}
	proof, err := d.human.pageAuthority(ctx, tx, source, scope, false)
	if err != nil || !proof.privateRead {
		craftNativeDocumentError(w, errCraftNativeAccess)
		return
	}
	profile, ok := d.resolveDocument(proof.application, proof.pin)
	if !ok {
		craftNativeDocumentError(w, missingNativeDocumentProfile(proof.application))
		return
	}
	if profile.application.Store.Format != mooring.NativeFormatWorkbook && proof.application != craftapps.Word {
		replyCode(w, 404, "not_workbook", "undo is kept for workbook Sheets only")
		return
	}
	operationID := r.URL.Query().Get("operation_id")
	if operationID == "" || len(operationID) > 300 {
		replyError(w, 400, "undo receipt needs operation_id")
		return
	}
	if proof.application == craftapps.Word {
		change, loadErr := loadWordCraftCommit(ctx, tx, scope, operationID)
		if loadErr != nil || !wordCraftCommitOwner(ctx, tx, scope, change.ChatID, source.UserID) {
			replyCode(w, 404, "not_found", "no saved undo for this Word operation")
			return
		}
	}
	receipt, err := readCraftUndoReceipt(ctx, tx, scope, operationID)
	_ = tx.Rollback()
	if errors.Is(err, sql.ErrNoRows) {
		replyCode(w, 404, "not_found", "no saved undo for this operation_id on this Sheet")
		return
	}
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	privateReadAuditSeam(scope.ArtifactID)
	if pages.auditPrivateOwnerAccess(w, r, proof.record) {
		writeJSON(w, 200, receipt)
	}
}

// craftUndoBatch is the most commands one engine apply takes.
const craftUndoBatch = 64

// undoOperation answers POST craft/document/undo {operation_id}: the person, holding the edit lease
// (X-Craft-Session, X-Craft-Generation), undoes one agent change of a workbook Sheet. The cells
// that still hold what the agent wrote get their old values back through the engine; the result is
// the person's new version (audit source undo). 201 {version, skipped}; a repeat 200 with the same.
func (d *craftNativeDocumentsHTTP) undoOperation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r, entry, s, app, err := d.bind(r)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if !d.human.apps.allows(r.Context(), entry.application, craftSnapshotOperation("undo")) {
		d.human.apps.refuse(w, r.Context(), entry.application)
		return
	}
	if !s.Workbook() && entry.application != craftapps.Word {
		replyCode(w, 404, "not_workbook", "undo is kept for workbook Sheets only")
		return
	}
	generation, err := craftNativeGeneration(r.Header.Get("X-Craft-Generation"))
	var body struct {
		OperationID string `json:"operation_id"`
	}
	if err != nil || json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body) != nil || body.OperationID == "" || len(body.OperationID) > 300 {
		replyError(w, 400, "undo needs X-Craft-Generation and operation_id")
		return
	}
	ctx, db, scope := r.Context(), d.human.pages.db, entry.scope
	if app.ChatSheetPreviewOnly {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			craftNativeDocumentError(w, err)
			return
		}
		_, err = d.human.checkEntry(ctx, tx, entry, true)
		_ = tx.Rollback()
		if err != nil {
			craftNativeDocumentError(w, err)
			return
		}
	}
	realtime := entry.chatID != ""
	lease := mooring.EditLease{Scope: scope, Holder: craftNativePrincipal(entry), Generation: generation}
	if entry.application == craftapps.Word {
		d.undoWordCraftOperation(w, r, entry, s, lease, body.OperationID)
		return
	}
	if realtime {
		if r.Header.Get("X-Craft-Generation") != craftRealtimeGeneration || !entry.realtimeWrite {
			craftNativeDocumentError(w, errCraftNativeAccess)
			return
		}
		ctx = context.WithValue(ctx, craftRealtimeWriteKey{}, true)
		if err = s.WithConcurrentWorkbookAuthority(ctx, lease, func(*sql.Tx) error { return nil }); err != nil {
			craftNativeDocumentError(w, err)
			return
		}
	} else if held, e := d.human.leases.Read(ctx, scope, craftNativePrincipal(entry)); e != nil || held.Generation != generation || held.Holder != craftNativePrincipal(entry) {
		craftNativeDocumentError(w, mooring.ErrEditLeaseStale)
		return
	}
	done, err := readCraftUndoReceipt(ctx, db, scope, body.OperationID)
	switch {
	case err == nil:
		writeJSON(w, 200, done)
		return
	case !errors.Is(err, sql.ErrNoRows):
		craftNativeDocumentError(w, err)
		return
	}
	var ops, inverse string
	var agentVersion, baseVersion int64
	err = db.QueryRowContext(ctx, `SELECT ops, inverse, version, base_version FROM craft_version_ops WHERE workspace_id=? AND page_id=? AND operation_id=? AND actor_kind='agent'`, scope.WorkspaceID, scope.ArtifactID, body.OperationID).Scan(&ops, &inverse, &agentVersion, &baseVersion)
	if errors.Is(err, sql.ErrNoRows) {
		replyCode(w, 404, "not_found", "no agent change with this operation_id on this Sheet")
		return
	}
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if inverse == "" || inverse == "[]" {
		replyCode(w, 409, "not_undoable", "the server did not keep what this change replaced")
		return
	}
	profile, ok := d.profile(app.Store.Application)
	agents := d.human.agents
	if !ok || agents == nil || agents.config.AgentApply == nil || agents.config.AgentInspect == nil {
		replyError(w, 503, "the Sheet engine is unavailable")
		return
	}
	rawOps, rawInverse := json.RawMessage(ops), json.RawMessage(inverse)
	var formatUndo gridCraftFormatUndo
	exactFormat := json.Unmarshal(rawInverse, &formatUndo) == nil && formatUndo.Kind == gridCraftExactFormatInverse
	legacyInverse := strings.HasPrefix(strings.TrimSpace(inverse), "[")
	state, err := s.Read(ctx, scope)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	f, err := s.DocumentFile(state.Manifest)
	if err != nil {
		if !craftWorkbookError(w, err) {
			craftNativeDocumentError(w, err)
		}
		return
	}
	var hosted *craftsession.Manager
	if agents.config.GridCraftMCPReader != nil {
		hosted = agents.config.GridCraftMCPReader(profile)
	}
	var prepared *craftHostedUndo
	if hosted != nil && !exactFormat && !legacyInverse && agentVersion == state.LatestVersion && !craftWorkbookSigned(f.Content) {
		key := craftsession.HostedWorkbookKey{WorkspaceID: scope.WorkspaceID, PageID: scope.ArtifactID, Version: agentVersion, EnginePin: s.EnginePin()}
		prepared, err = prepareHostedWorkbookUndo(ctx, hosted, key, profile, f.Content, rawOps, rawInverse)
		if errors.Is(err, craftsession.ErrBusy) {
			replyCode(w, 503, CraftSheetReasonBusy, "the Sheet engine is busy")
			return
		}
		if err != nil {
			craftNativeDocumentError(w, err)
			return
		}
	}
	var candidate []byte
	var commands []json.RawMessage
	var restored, skipped int
	if exactFormat {
		if formatUndo.Cells < 1 || formatUndo.Cells > gridCraftFormatCellLimit || state.LatestVersion != agentVersion {
			replyCode(w, 409, "not_undoable", "formatting can only be undone while that version is current")
			return
		}
		original, _, err := s.ReadVersion(ctx, scope, baseVersion)
		if err != nil {
			craftNativeDocumentError(w, err)
			return
		}
		file, err := s.DocumentFile(original)
		if err != nil {
			craftNativeDocumentError(w, err)
			return
		}
		candidate, restored = file.Content, formatUndo.Cells
	} else if prepared != nil {
		candidate, commands, restored, skipped = prepared.candidate, prepared.commands, prepared.restored, prepared.skipped
	} else {
		if hosted != nil {
			release, err := hosted.ReserveHostedExclusive()
			if errors.Is(err, craftsession.ErrBusy) {
				replyCode(w, 503, CraftSheetReasonBusy, "the Sheet engine is busy")
				return
			}
			if err != nil {
				craftNativeDocumentError(w, err)
				return
			}
			defer release()
		}
		if legacyInverse {
			// The legacy inverse did not preserve the difference between a formula
			// and text that starts with "=". Recover the original inputs when the
			// version is still retained.
			base, _, err := s.ReadVersion(ctx, scope, baseVersion)
			if err != nil && !errors.Is(err, artifacts.ErrVersionNotFound) {
				craftNativeDocumentError(w, err)
				return
			}
			var typed json.RawMessage
			if err == nil {
				if file, fileErr := s.DocumentFile(base); fileErr == nil {
					typed, _ = craftUndoCapture(ctx, agents.config.AgentInspect, profile, file.Content, rawOps)
				}
			}
			if typed == nil {
				replyCode(w, 409, "not_undoable", "the original cells cannot be restored from this version")
				return
			}
			rawInverse = typed
		}
		current, ok := craftUndoReadValues(ctx, agents.config.AgentInspect, profile, f.Content, rawOps, false)
		if !ok {
			replyCode(w, 422, "engine_failed", "the Sheet engine could not read the changed ranges")
			return
		}
		atAgent := current
		if agentVersion != state.LatestVersion {
			manifest, _, err := s.ReadVersion(ctx, scope, agentVersion)
			if err != nil {
				craftNativeDocumentError(w, err)
				return
			}
			then, err := s.DocumentFile(manifest)
			if err != nil {
				if !craftWorkbookError(w, err) {
					craftNativeDocumentError(w, err)
				}
				return
			}
			if atAgent, ok = craftUndoReadValues(ctx, agents.config.AgentInspect, profile, then.Content, rawOps, false); !ok {
				replyCode(w, 422, "engine_failed", "the Sheet engine could not read the agent's version")
				return
			}
		}
		touched, err := craftUndoTouchedSince(ctx, db, scope, agentVersion, state.LatestVersion, realtime)
		if err != nil {
			craftNativeDocumentError(w, err)
			return
		}
		commands, restored, skipped, ok = craftUndoCommands(rawOps, rawInverse, atAgent, current, touched)
		if !ok {
			replyCode(w, 409, "not_undoable", "the change cannot be undone")
			return
		}
		candidate = f.Content
		for start := 0; start < len(commands); start += craftUndoBatch {
			batch, _ := json.Marshal(commands[start:min(start+craftUndoBatch, len(commands))])
			if candidate, err = agents.config.AgentApply(craftNativeUndoContext(ctx), profile, candidate, batch); err != nil {
				// Names the refusal, never a cell's content.
				var first struct {
					Command string `json:"command"`
				}
				_ = json.Unmarshal(commands[start], &first)
				slog.Warn("craft workbook undo: engine refused the change", "error", err, "commands", len(commands),
					"batch", start/craftUndoBatch, "first_command", first.Command)
				if !nativeAgentChangeRefused(w, err) {
					replyCode(w, 422, "engine_failed", "the Sheet engine could not undo the change")
				}
				return
			}
		}
	}
	user, operation := entry.source.UserID, body.OperationID
	recordUndo := func(ctx context.Context, tx *sql.Tx, version int64) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO craft_version_undos(workspace_id,page_id,operation_id,version,skipped,restored,user_id,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			scope.WorkspaceID, scope.ArtifactID, operation, version, skipped, restored, user, tsformat.Format(time.Now().UTC()))
		return err
	}
	if len(commands) == 0 && !exactFormat {
		if realtime {
			err = s.WithConcurrentWorkbookAuthority(ctx, lease, func(tx *sql.Tx) error {
				var head int64
				if err := tx.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, scope.WorkspaceID, scope.ArtifactID).Scan(&head); err != nil {
					return err
				}
				if head != state.LatestVersion {
					return artifacts.ErrVersionConflict
				}
				return recordUndo(ctx, tx, head)
			})
			if err != nil {
				craftNativeDocumentError(w, err)
				return
			}
		}
		writeJSON(w, 200, craftUndoReceipt{Version: strconv.FormatInt(state.LatestVersion, 10), Restored: 0, Skipped: int64(skipped)})
		return
	}
	upload, err := s.ReserveUpload(ctx, scope, craftNativeReservation(int64(len(candidate))))
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	defer upload.Close()
	sheetRecord := craftSheetRecord(scope, app.Store.Application, user, craftSheetSavedByUndo)
	sent, _ := json.Marshal(commands)
	undoOps, replayable := craftNativeAgentResolvedOps(sent)
	signed := craftWorkbookSigned(f.Content)
	record := func(ctx context.Context, tx *sql.Tx, rc artifacts.VersionReceipt, native []byte) error {
		if err := sheetRecord(ctx, tx, rc, native); err != nil {
			return err
		}
		if signed {
			if err := recordCraftSignatureBreak(ctx, tx, scope.WorkspaceID, scope.ArtifactID, rc.Version); err != nil {
				return err
			}
		}
		calculation := "calculated"
		if exactFormat {
			calculation = "saved"
			undoOps = json.RawMessage("[]")
		}
		// The editor holding the lease replays the undo like an agent change: the commands it sent
		// to the engine, in the editor's execute names. No inverse: an undo is not undone again.
		var name string
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(full_name,'') FROM users WHERE id=?`, user).Scan(&name)
		if err := recordCraftVersionOps(ctx, tx, craftVersionOps{WorkspaceID: scope.WorkspaceID, PageID: scope.ArtifactID, Version: rc.Version, BaseVersion: state.LatestVersion,
			ActorKind: "human", ActorID: user, ActorName: name, ChatID: entry.chatID, OperationID: "undo:" + operation, EnginePin: s.EnginePin(), Calculate: calculation, Replayable: replayable, Ops: undoOps}); err != nil {
			return err
		}
		return recordUndo(ctx, tx, rc.Version)
	}
	var receipt mooring.NativeSaveReceipt
	if realtime {
		receipt, err = s.SaveConcurrentWorkbook(upload.Context(ctx), lease, state.LatestVersion, "undo:"+operation, craftContentHash(candidate), candidate, record,
			func(ctx context.Context, tx *sql.Tx, rc artifacts.VersionReceipt, _ []byte) error {
				return recordUndo(ctx, tx, rc.Version)
			})
	} else {
		receipt, err = s.SaveAttemptRecorded(upload.Context(ctx), lease, state.LatestVersion, "undo:"+operation, craftContentHash(candidate), candidate, "", record)
	}
	if err != nil {
		if errors.Is(err, artifacts.ErrVersionConflict) && d.craftWorkbookMoved(w, r, s, entry, state.LatestVersion) {
			return
		}
		if !craftWorkbookError(w, err) {
			craftNativeDocumentError(w, err)
		}
		return
	}
	writeJSON(w, 201, craftUndoReceipt{Version: receipt.Version, Restored: int64(restored), Skipped: int64(skipped), SignatureInvalidated: signed})
}

type craftNativeUndoKey struct{}

// craftNativeUndoContext marks an engine apply as a person's undo: it may put back a formula.
func craftNativeUndoContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, craftNativeUndoKey{}, true)
}

func craftNativeUndo(ctx context.Context) bool {
	v, _ := ctx.Value(craftNativeUndoKey{}).(bool)
	return v
}

// craftUndoTouchedSince reads the logged operations of every version after the agent's.
func craftUndoTouchedSince(ctx context.Context, db *sql.DB, scope mooring.EditLeaseScope, version, head int64, requireComplete bool) (craftUndoTouched, error) {
	var t craftUndoTouched
	rows, err := db.QueryContext(ctx, `SELECT v.version, o.ops FROM artifact_versions v LEFT JOIN craft_version_ops o ON o.workspace_id=v.workspace_id AND o.page_id=v.page_id AND o.version=v.version
		WHERE v.workspace_id=? AND v.page_id=? AND v.version>? AND v.version<=? ORDER BY v.version`, scope.WorkspaceID, scope.ArtifactID, version, head)
	if err != nil {
		return t, err
	}
	defer rows.Close()
	next := version
	for rows.Next() {
		var v int64
		var ops sql.NullString
		if err := rows.Scan(&v, &ops); err != nil {
			return t, err
		}
		if requireComplete && (!ops.Valid || v != next+1 || !json.Valid([]byte(ops.String))) {
			t.all = true
		}
		next = v
		// Formatting leaves raw inputs alone. Their Undo can preserve the
		// current styles while restoring the typed contents.
		if gridCraftVersionFormat(ops.String) == nil {
			t.add(json.RawMessage(ops.String))
		}
	}
	if requireComplete && next != head {
		t.all = true
	}
	return t, rows.Err()
}

// craftSheetAddress reads a sheet-qualified address ("'L'!B2", "'L'!A1:C9"), of any size.
func craftSheetAddress(address string) (string, nativeAgentEngineArea, bool) {
	cut := strings.LastIndex(address, "!")
	if cut < 3 || address[0] != '\'' || address[cut-1] != '\'' {
		return "", nativeAgentEngineArea{}, false
	}
	sheet := strings.ReplaceAll(address[1:cut-1], "''", "'")
	area, ok := nativeAgentEngineRange(json.RawMessage(strconv.Quote(address[cut+1:])))
	return sheet, area, ok && sheet != ""
}
