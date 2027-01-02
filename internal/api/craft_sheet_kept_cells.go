package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// craftSheetKeptCells refuses an agent change that reaches cells the person
// saved after the agent read them: their values stay and nothing of the call is
// saved. It names cells only, never what is in them.
type craftSheetKeptCells struct {
	ranges []string // the first of them
	cells  int      // all of them
}

func (e *craftSheetKeptCells) Error() string { return "the person changed cells of this change" }

func (e *craftSheetKeptCells) reply(w http.ResponseWriter) {
	writeJSON(w, http.StatusConflict, map[string]any{
		"error": craftSheetReasonText[CraftSheetReasonCellsChanged], "reason": CraftSheetReasonCellsChanged, "ranges": e.ranges, "cells": e.cells,
	})
}

// keptCells compares the cells the person was the last to change after version
// seen, up to head, with the cells ops write. A change that cannot be traced cell by cell counts
// as one the agent was not allowed to pass over.
func (m *craftNativeAgentManager) keptCells(ctx context.Context, e *craftNativeAgentEntry, store *mooring.NativeStore, seen, head int64, content []byte, ops json.RawMessage) error {
	reads, ok := craftUndoReads(ops)
	if !ok {
		return errCraftNativeConsentStale
	}
	var written craftWorkbookEdits
	for _, read := range reads {
		if !written.add(read.address) {
			return errCraftNativeConsentStale
		}
	}
	a := e.chat.authority
	history, err := craftReadRealtimeChanges(ctx, m.human.pages.db, e.grant.Scope, a.HumanUserID, a.AgentID, a.ChatID, store.EnginePin(), seen, head)
	if errors.Is(err, errCraftRealtimeUnproved) {
		return errCraftNativeConsentStale
	}
	if err != nil {
		return err
	}
	manifest, _, err := store.ReadVersion(ctx, e.grant.Scope, seen)
	if err != nil {
		return err
	}
	file, err := store.DocumentFile(manifest)
	if err != nil {
		return err
	}
	effects, err := craftProveRealtimeHistory(ctx, store, e.grant.Scope, history.versions, head, file.Content, content)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errCraftNativeConsentStale
	}
	var cells []craftRealtimeCell
	for cell, effect := range effects {
		if !effect.lastAgent && effect.base != effect.head && written.includes(strings.ToLower(cell.sheet), cell.col, cell.row) {
			cells = append(cells, cell)
		}
	}
	if len(cells) == 0 {
		return nil
	}
	sort.Slice(cells, func(i, j int) bool {
		a, b := cells[i], cells[j]
		if a.sheet != b.sheet {
			return a.sheet < b.sheet
		}
		if a.row != b.row {
			return a.row < b.row
		}
		return a.col < b.col
	})
	kept := &craftSheetKeptCells{cells: len(cells)}
	for _, cell := range cells[:min(len(cells), craftNativeSummaryRanges)] {
		kept.ranges = append(kept.ranges, cell.address())
	}
	return kept
}
