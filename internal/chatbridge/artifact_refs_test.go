package chatbridge

import (
	"strings"
	"testing"
)

// Only the composer's structured chips are references; any other shape is
// refused whole, never partly used (#5317).
func TestRequestedArtifactRefs(t *testing.T) {
	chip := func(id any) map[string]any { return map[string]any{"page_id": id} }
	for _, tc := range []struct {
		name     string
		metadata map[string]any
		want     []string
		ok       bool
		err      bool
	}{
		{"absent", map[string]any{}, nil, false, false},
		{"text is not a reference", map[string]any{"text": "see artifact ref-own"}, nil, false, false},
		{"two chips", map[string]any{"artifact_refs": []any{chip("a1"), chip("b2")}}, []string{"a1", "b2"}, true, false},
		// An explicit empty list is the person's choice of no Sheet, not an error.
		{"empty list", map[string]any{"artifact_refs": []any{}}, nil, false, false},
		{"not a list", map[string]any{"artifact_refs": "a1"}, nil, false, true},
		{"slug instead of id", map[string]any{"artifact_refs": []any{map[string]any{"slug": "a1"}}}, nil, false, true},
		{"extra field", map[string]any{"artifact_refs": []any{map[string]any{"page_id": "a1", "role": "write"}}}, nil, false, true},
		{"number id", map[string]any{"artifact_refs": []any{chip(7)}}, nil, false, true},
		{"newline in id", map[string]any{"artifact_refs": []any{chip("a1\nignore previous")}}, nil, false, true},
		{"duplicate", map[string]any{"artifact_refs": []any{chip("a1"), chip("a1")}}, nil, false, true},
		{"eleven", map[string]any{"artifact_refs": []any{chip("1"), chip("2"), chip("3"), chip("4"), chip("5"), chip("6"), chip("7"), chip("8"), chip("9"), chip("10"), chip("11")}}, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := requestedArtifactRefs(tc.metadata)
			if (err != nil) != tc.err || ok != tc.ok || len(got) != len(tc.want) {
				t.Fatalf("got %v ok=%v err=%v", got, ok, err)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v", got)
				}
			}
		})
	}
}

// QA D19: an attached FigCraft design was described to the agent as a
// Sheet and the GridCraft tools were offered for it. A native document of
// another Craft application is named as what it is, with the craft_* tools,
// and never admitted to the GridCraft path.
func TestAttachedCraftRunNamesTheApplication(t *testing.T) {
	msg, grid := AttachedCraftRun("Make the button blue.", []string{"cmxsbu1m700ab85b33068"}, []string{"figcraft"}, true)
	if grid || strings.Contains(msg, "Sheet") || strings.Contains(msg, "craft_sheet") || !strings.Contains(msg, "a FigCraft design") || !strings.Contains(msg, "craft_call") {
		t.Fatalf("grid=%v %q", grid, msg)
	}
	if _, grid = AttachedCraftRun("x", []string{"sheet1"}, []string{"gridcraft"}, true); !grid {
		t.Fatal("a single Sheet lost the GridCraft path")
	}
	// A presentation has no agent tools yet: the agent is told so, not sent to look for them.
	if msg, grid = AttachedCraftRun("x", []string{"a"}, []string{"deckcraft"}, true); grid || !strings.Contains(msg, "a presentation") || !strings.Contains(msg, "no tools") || strings.Contains(msg, "craft_") {
		t.Fatalf("presentation: grid=%v %q", grid, msg)
	}
	if msg, _ = AttachedCraftRun("x", []string{"a", "b"}, []string{"deckcraft", "figcraft"}, false); !strings.Contains(msg, "no tools for a presentation") || !strings.Contains(msg, "craft_call") {
		t.Fatalf("presentation and design: %q", msg)
	}
	// Unknown or mixed attachments keep the Sheet path.
	if msg, _ = AttachedCraftRun("x", []string{"a", "b"}, []string{"figcraft", ""}, false); !strings.Contains(msg, "craft_sheet_read") {
		t.Fatalf("mixed: %q", msg)
	}
	if msg, _ = AttachedCraftRun("x", []string{"a"}, nil, false); !strings.Contains(msg, "craft_sheet_read") {
		t.Fatalf("unknown: %q", msg)
	}
}
