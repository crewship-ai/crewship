package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
)

var errCraftRealtimeUnproved = errors.New("workbook changes could not be proved")

const craftRealtimeCellLimit = 2000

type craftRealtimeCell struct {
	sheet    string
	col, row int
}

func (c craftRealtimeCell) address() string {
	return "'" + strings.ReplaceAll(c.sheet, "'", "''") + "'!" + craftUndoA1(c.col, c.row)
}

func (c craftRealtimeCell) wireRange() craftSheetRange {
	return craftSheetRange{Sheet: c.sheet, A1: craftUndoA1(c.col, c.row)}
}

// craftRealtimeInputs extracts only cells in the declared edit scope. The
// caller separately verifies the projection of everything outside that scope.
func craftRealtimeInputs(raw []byte, edits craftWorkbookEdits, limit int) (map[craftRealtimeCell][32]byte, error) {
	z, parts, ok := craftWorkbookPartFiles(raw)
	if !ok {
		return nil, errCraftRealtimeUnproved
	}
	sheets, err := craftsession.WorkbookWorksheetParts(z)
	if err != nil {
		return nil, err
	}
	inputs := make(map[craftRealtimeCell][32]byte)
	edits.sharedString = craftSharedStringReader(parts)
	edits.observe = func(sheet string, col, row int, input [32]byte) error {
		if input == ([32]byte{}) {
			return nil
		}
		if len(inputs) >= limit {
			return errCraftRealtimeUnproved
		}
		inputs[craftRealtimeCell{sheet, col, row}] = input
		return nil
	}
	for name, sheet := range sheets {
		if len(edits.cells[strings.ToLower(sheet)]) == 0 {
			continue
		}
		if parts[name] == nil {
			return nil, errCraftRealtimeUnproved
		}
		if _, err := craftWorksheetProjection(parts[name], sheet, edits, false); err != nil {
			return nil, err
		}
	}
	return inputs, nil
}

func craftRealtimeChangedCells(base, submitted []byte, edits craftWorkbookEdits) ([]craftRealtimeCell, error) {
	if edits.allowScalarValues {
		return nil, errCraftRealtimeUnproved
	}
	original, err := craftRealtimeInputs(base, edits, craftRealtimeCellLimit)
	if err != nil {
		return nil, err
	}
	candidate, err := craftRealtimeInputs(submitted, edits, craftRealtimeCellLimit)
	if err != nil {
		return nil, err
	}
	changed := make([]craftRealtimeCell, 0, len(candidate))
	digestCounts := make(map[[32]byte]int)
	for cell, value := range candidate {
		if original[cell] != value {
			changed = append(changed, cell)
			digestCounts[original[cell]]--
			digestCounts[value]++
		}
		delete(original, cell)
	}
	for cell, value := range original {
		changed = append(changed, cell)
		digestCounts[value]--
		digestCounts[[32]byte{}]++
	}
	if len(changed) > craftRealtimeCellLimit {
		return nil, errCraftRealtimeUnproved
	}
	// A permutation of the same inputs could be a sort whose intended
	// logical cell identities cannot be inferred from two snapshots.
	permuted := len(changed) > 1
	for _, n := range digestCounts {
		if n != 0 {
			permuted = false
			break
		}
	}
	if permuted {
		return nil, errCraftRealtimeUnproved
	}
	sort.Slice(changed, func(i, j int) bool {
		a, b := changed[i], changed[j]
		if a.sheet != b.sheet {
			return a.sheet < b.sheet
		}
		if a.row != b.row {
			return a.row < b.row
		}
		return a.col < b.col
	})
	return changed, nil
}

type craftRealtimeVersion struct {
	version int64
	agent   bool
	// recalculated: the server filled in formula results and changed no input.
	recalculated bool
	edits        craftWorkbookEdits
}

type craftRealtimeChanges struct {
	versions []craftRealtimeVersion
	hasAgent bool
}

// craftRecalculatedVersion is the condition that version v holds the server's own
// calculation of the version before it: nobody else can store its author, only
// SaveRecalculated writes one, and only over the version it calculated. It has
// no journal row, because nobody changed the Sheet.
const craftRecalculatedVersion = `v.actor='` + mooring.RecalculationActor + `' AND v.restored_from=0 AND NOT EXISTS(SELECT 1 FROM craft_version_ops j WHERE j.workspace_id=v.workspace_id AND j.page_id=v.page_id AND j.version=v.version)`

// Check that the journal covers the whole interval, the server's own
// recalculations aside. A missing journal, unknown
// write, or change by another human cannot establish the authority to rebase.
func craftReadRealtimeChanges(ctx context.Context, db *sql.DB, scope mooring.EditLeaseScope, user, agent, chat, pin string, base, head int64) (craftRealtimeChanges, error) {
	var out craftRealtimeChanges
	rows, err := db.QueryContext(ctx, `SELECT version,base_version,actor_kind,actor_id,engine_pin,COALESCE(chat_id,''),COALESCE(run_id,''),replayable,ops,0
		FROM craft_version_ops WHERE workspace_id=?1 AND page_id=?2 AND version>?3 AND version<=?4
		UNION ALL SELECT v.version,v.version-1,'','','','','',0,'[]',1 FROM artifact_versions v
		WHERE v.workspace_id=?1 AND v.page_id=?2 AND v.version>?3 AND v.version<=?4 AND `+craftRecalculatedVersion+` ORDER BY 1 LIMIT 129`, scope.WorkspaceID, scope.ArtifactID, base, head)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	next := base
	for rows.Next() {
		var version, from int64
		var kind, actor, engine, rowChat, run, ops string
		var replayable, recalculated bool
		if err := rows.Scan(&version, &from, &kind, &actor, &engine, &rowChat, &run, &replayable, &ops, &recalculated); err != nil {
			return out, err
		}
		if recalculated && from == next && head-base <= 128 {
			next = version
			out.versions = append(out.versions, craftRealtimeVersion{version: version, recalculated: true})
			continue
		}
		if from != next || version != from+1 || engine != pin || rowChat != chat || head-base > 128 {
			return out, errCraftRealtimeUnproved
		}
		next = version
		entry := craftRealtimeVersion{version: version, agent: kind == "agent"}
		if entry.agent {
			if actor != agent || run == "" || !replayable {
				return out, errCraftRealtimeUnproved
			}
			out.hasAgent = true
		} else if kind != "human" || actor != user || run != "" {
			return out, errCraftRealtimeUnproved
		}
		if ops != "[]" || entry.agent {
			reads, ok := craftUndoReads(json.RawMessage(ops))
			if !ok {
				return out, errCraftRealtimeUnproved
			}
			for _, read := range reads {
				if !entry.edits.add(read.address) {
					return out, errCraftRealtimeUnproved
				}
			}
		}
		out.versions = append(out.versions, entry)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if next != head {
		return out, errCraftRealtimeUnproved
	}
	return out, nil
}

func craftRealtimeOps(cells []craftRealtimeCell) json.RawMessage {
	ops := make([]craftUndoOp, 0, len(cells))
	for _, cell := range cells {
		ops = append(ops, craftUndoOp{Command: "touched", Params: map[string]json.RawMessage{"range": json.RawMessage(strconv.Quote(cell.address()))}})
	}
	raw, _ := json.Marshal(ops)
	return raw
}

type craftRealtimeReplayKey struct{}

// CraftNativeSheetRealtimeSave identifies the interactive save path, which
// returns worker contention to the editor so it can retry the same capture.
func CraftNativeSheetRealtimeSave(ctx context.Context) bool {
	return ctx.Value(craftRealtimeReplayKey{}) == true
}

func craftRealtimeReplay(ctx context.Context, agents *craftNativeAgentManager, p CraftNativeDocumentProfile, head, submitted []byte, cells []craftRealtimeCell) ([]byte, error) {
	if len(cells) == 0 {
		return head, nil
	}
	ctx = context.WithValue(craftNativeUndoContext(ctx), craftRealtimeReplayKey{}, true)
	ops := craftRealtimeOps(cells)
	before, err := craftUndoInspectValues(ctx, agents.config.AgentInspect, p, submitted, ops, true)
	if err != nil {
		if errors.Is(err, ErrCraftNativeSheetBusy) {
			return nil, err
		}
		return nil, errCraftRealtimeUnproved
	}
	commands := make([]json.RawMessage, 0, len(cells))
	var edits craftWorkbookEdits
	for i, cell := range cells {
		if len(before[i]) != 1 || len(before[i][0]) != 1 {
			return nil, errCraftRealtimeUnproved
		}
		edits.add(cell.address())
		value := before[i][0][0]
		cmd := "range.setValues"
		params := map[string]any{"sheet": cell.sheet, "range": craftUndoA1(cell.col, cell.row)}
		if value == nil || value == "" {
			cmd = "range.clear"
		} else {
			params["values"] = [][]any{{value}}
		}
		raw, err := json.Marshal(map[string]any{"command": cmd, "params": params})
		if err != nil {
			return nil, err
		}
		commands = append(commands, raw)
	}
	var proof craftWorkbookFidelityProof
	applyCtx := ctx
	if len(commands) > 0 && len(commands) <= craftUndoBatch {
		applyCtx = context.WithValue(ctx, craftWorkbookFidelityProofKey{}, &proof)
	}
	candidate := head
	for offset := 0; offset < len(commands); offset += craftUndoBatch {
		batch, _ := json.Marshal(commands[offset:min(offset+craftUndoBatch, len(commands))])
		var err error
		candidate, err = agents.config.AgentApply(applyCtx, p, candidate, batch)
		if err != nil {
			return nil, err
		}
	}
	if lost := proof.check(ctx, head, candidate, edits); lost != nil {
		return nil, &craftsession.FidelityLossError{Parts: lost}
	}
	after, err := craftUndoInspectValues(ctx, agents.config.AgentInspect, p, candidate, ops, true)
	if err != nil {
		if errors.Is(err, ErrCraftNativeSheetBusy) {
			return nil, err
		}
		return nil, errCraftRealtimeUnproved
	}
	for i := range cells {
		if len(after[i]) != 1 || len(after[i][0]) != 1 || !craftUndoSameInput(after[i][0][0], before[i][0][0]) {
			return nil, errCraftRealtimeUnproved
		}
	}
	return candidate, nil
}
