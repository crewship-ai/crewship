package craftapps

import (
	"slices"
	"strings"
	"testing"
)

func TestSheetPathCheckAcceptsCorrectInstructions(t *testing.T) {
	for _, tc := range []struct {
		path SheetPath
		text string
	}{
		{SheetNativeApply, "Call craft_acquire first. Then call craft_read and send craft_apply with its version as base_version. Call craft_release after the receipt."},
		{SheetNativePropose, "This document is shared: never call craft_apply. Call craft_read, then craft_propose over that base_version."},
		{SheetChatGridCraft, "Use inspect_workbook, then read_range. If write_range is offered, pass the read_receipt from the read."},
		{SheetChatCraftTools, "Read with craft_sheet_read, then craft_sheet_acquire, craft_sheet_apply with params.sheet and craft_sheet_release."},
	} {
		if got := tc.path.Check(tc.text); len(got) > 0 {
			t.Errorf("%s: %v", tc.path.Name, got)
		}
	}
}

func TestSheetPathCheckFindsMisleadingInstructions(t *testing.T) {
	for _, tc := range []struct {
		name string
		path SheetPath
		text string
		want string
	}{
		{"read before lease", SheetNativeApply, "Call craft_read first. Then craft_acquire, craft_apply over base_version and craft_release.", "names craft_read before craft_acquire"},
		{"apply in propose mode", SheetNativePropose, "Call craft_read, then craft_apply or craft_propose over base_version.", "directs craft_apply"},
		{"unconditional GridCraft write", SheetChatGridCraft, "Use inspect_workbook and read_range. Use write_range with the read_receipt.", "directs write_range without the condition"},
		{"GridCraft write without receipt", SheetChatGridCraft, "Use inspect_workbook and read_range. If write_range is offered, use it.", "without read_receipt"},
		{"sheet write without its sheet", SheetChatCraftTools, "Use craft_sheet_read, craft_sheet_acquire, craft_sheet_apply and craft_sheet_release.", "without params.sheet"},
		{"native tools in a chat run", SheetChatCraftTools, "Use craft_read.", "names craft_read, which the chat attachment"},
		{"missing step", SheetNativeApply, "Call craft_acquire, then craft_apply over base_version and craft_release.", "does not name step craft_read"},
		{"receipt on one of two writes", SheetChatGridCraft, "Use inspect_workbook and read_range. If write_range is offered, send it with the read_receipt. If set_cell is offered, use it for one cell.", "directs set_cell without read_receipt"},
		{"receipt negated", SheetChatGridCraft, "Use inspect_workbook and read_range. If write_range is offered, never send read_receipt with it.", "directs write_range without read_receipt"},
		{"condition covers another write only", SheetChatGridCraft, "Use inspect_workbook and read_range. If write_range is offered, use it with the read_receipt, and use clear_range with the read_receipt.", "directs clear_range without the condition"},
		{"tool that does not exist", SheetChatCraftTools, "Use craft_sheet_read, craft_sheet_acquire, craft_sheet_write with params.sheet and craft_sheet_release.", "names craft_sheet_write, which no Sheet path offers"},
		{"base on the apply only", SheetNativeApply, "Call craft_acquire, then craft_read, then craft_apply over base_version. If it is refused, call craft_propose. Call craft_release.", "directs craft_propose without base_version"},
	} {
		got := tc.path.Check(tc.text)
		if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, tc.want) }) {
			t.Errorf("%s: want %q in %v", tc.name, tc.want, got)
		}
	}
}

func TestSheetPathDirectionsSeparateConditionalWrites(t *testing.T) {
	text := "Call inspect_workbook, then read_range. If write_range or set_cell is offered, send one write with the read_receipt. Never call clear_range."
	unconditional, conditional := SheetChatGridCraft.Directions(text)
	if !slices.Equal(unconditional, []string{"inspect_workbook", "read_range"}) || !slices.Equal(conditional, []string{"write_range", "set_cell"}) {
		t.Fatalf("unconditional %v, conditional %v", unconditional, conditional)
	}
}

// A sentence about every write carries its argument for each write.
func TestSheetPathEveryWriteCarriesTheArgument(t *testing.T) {
	text := "Read with craft_sheet_read, then change it with craft_sheet_acquire, craft_sheet_apply and craft_sheet_release. Name the sheet in every write with params.sheet."
	if got := SheetChatCraftTools.Check(text); len(got) > 0 {
		t.Fatal(got)
	}
	if got := SheetChatCraftTools.Check(strings.Replace(text, "in every write with params.sheet", "without params.sheet in every write", 1)); len(got) == 0 {
		t.Fatal("a negated every-write sentence carried the argument")
	}
}

func TestSheetPathsDifferInOrder(t *testing.T) {
	// The lease comes first in a native apply task but after the read in a
	// chat run; one shared Sheet procedure cannot be right for both.
	if SheetNativeApply.Order[0] != "craft_acquire" || SheetChatCraftTools.Order[0] != "craft_sheet_read" {
		t.Fatal("path order changed; review every Sheet text")
	}
}
