package chatbridge

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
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
type deckRecorder struct {
	ArtifactRefRecorder
	on  bool
	err error
}

func (deckRecorder) CraftApplicationOf(context.Context, *chataudience.Receipt, string) string {
	return "deckcraft"
}
func (d deckRecorder) CraftAgentTools(context.Context, *chataudience.Receipt, string) (bool, error) {
	return d.on, d.err
}

// Only a flag that is off means that agents have no tools; one that could not be read does not.
func TestAttachedAppsWithoutToolsNeedAReadFlag(t *testing.T) {
	for _, c := range []struct {
		on   bool
		err  error
		want int
	}{{false, nil, 1}, {true, nil, 0}, {false, errors.New("database is locked"), 0}} {
		b := &Bridge{artifactRefRecorder: deckRecorder{on: c.on, err: c.err}, logger: slog.New(slog.DiscardHandler)}
		apps, toolless := b.craftAttachedApps(t.Context(), &ChatInfo{HumanAuthority: &chataudience.Receipt{}}, []string{"a", "b"})
		if len(apps) != 2 || apps[1] != "deckcraft" || len(toolless) != c.want {
			t.Errorf("%+v: %v %v", c, apps, toolless)
		}
	}
}

func TestAttachedCraftRunNamesTheApplication(t *testing.T) {
	msg, grid := AttachedCraftRun("Make the button blue.", []string{"cmxsbu1m700ab85b33068"}, []string{"figcraft"}, nil, true)
	if grid || strings.Contains(msg, "Sheet") || strings.Contains(msg, "craft_sheet") || !strings.Contains(msg, "a FigCraft design") || !strings.Contains(msg, "craft_call") {
		t.Fatalf("grid=%v %q", grid, msg)
	}
	if _, grid = AttachedCraftRun("x", []string{"sheet1"}, []string{"gridcraft"}, nil, true); !grid {
		t.Fatal("a single Sheet lost the GridCraft path")
	}
	if msg, grid = AttachedCraftRun("x", []string{"a"}, []string{"deckcraft"}, nil, true); grid || !strings.Contains(msg, "a presentation") || !strings.Contains(msg, "craft_call") || strings.Contains(msg, "craft_sheet") {
		t.Fatalf("presentation: grid=%v %q", grid, msg)
	}
	// The workspace has no agent tools for presentations: none are promised.
	const no = "Agents have no tools for @deck (a presentation) in this workspace"
	if msg, _ = AttachedCraftRun("x", []string{"deck"}, []string{"deckcraft"}, []string{"deckcraft"}, true); !strings.Contains(msg, no) || strings.Contains(msg, "craft_") {
		t.Fatalf("presentation without tools: %q", msg)
	}
	if msg, _ = AttachedCraftRun("x", []string{"deck", "word"}, []string{"deckcraft", "wordcraft"}, []string{"deckcraft"}, true); !strings.Contains(msg, no) || !strings.Contains(msg, "For the rest: ") || !strings.Contains(msg, "craft_call") {
		t.Fatalf("beside a Word document: %q", msg)
	}
	if msg, _ = AttachedCraftRun("x", []string{"deck", "word"}, []string{"deckcraft", "wordcraft"}, nil, true); strings.Contains(msg, "no tools") {
		t.Fatalf("with tools for both: %q", msg)
	}
	if msg, _ = AttachedCraftRun("x", []string{"deck", "sheet"}, []string{"deckcraft", "gridcraft"}, []string{"deckcraft"}, true); !strings.Contains(msg, no) || !strings.Contains(msg, "craft_sheet_read") {
		t.Fatalf("beside a Sheet: %q", msg)
	}
	// Unknown or mixed attachments keep the Sheet path.
	if msg, _ = AttachedCraftRun("x", []string{"a", "b"}, []string{"figcraft", ""}, nil, false); !strings.Contains(msg, "craft_sheet_read") {
		t.Fatalf("mixed: %q", msg)
	}
	if msg, _ = AttachedCraftRun("x", []string{"a"}, nil, nil, false); !strings.Contains(msg, "craft_sheet_read") {
		t.Fatalf("unknown: %q", msg)
	}
}
