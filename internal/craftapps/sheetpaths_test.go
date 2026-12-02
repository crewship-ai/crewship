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
	} {
		got := tc.path.Check(tc.text)
		if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, tc.want) }) {
			t.Errorf("%s: want %q in %v", tc.name, tc.want, got)
		}
	}
}

func TestSheetPathsDifferInOrder(t *testing.T) {
	// The lease comes first in a native apply task but after the read in a
	// chat run; one shared Sheet procedure cannot be right for both.
	if SheetNativeApply.Order[0] != "craft_acquire" || SheetChatCraftTools.Order[0] != "craft_sheet_read" {
		t.Fatal("path order changed; review every Sheet text")
	}
}
