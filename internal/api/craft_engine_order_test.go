package api

import (
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

type namedEngine struct {
	craftengine.Engine
	name string
}

func (n *namedEngine) SHA256() string { return n.name }

// People open Word and Sheet first, so those are prepared first after a start,
// then the Word versions kept for existing documents, then the other editors.
func TestStartupPreparesWordAndSheetFirst(t *testing.T) {
	d := &craftNativeDocumentsHTTP{profiles: map[string]CraftNativeDocumentProfile{}, retainedWord: map[craftNativeDocumentPin]qualifiedNativeDocumentProfile{}}
	for _, app := range []string{"cadcraft", "deckcraft", "figcraft", "gridcraft", "newcraft", "pdfcraft", "wordcraft"} {
		d.profiles[app] = CraftNativeDocumentProfile{Application: app, Engine: &namedEngine{name: app}}
	}
	for _, name := range []string{"word-b", "word-a"} {
		d.retainedWord[craftNativeDocumentPin{sha256: name}] = qualifiedNativeDocumentProfile{profile: CraftNativeDocumentProfile{Engine: &namedEngine{name: name}}}
	}
	var got []string
	for _, engine := range d.startupEngines() {
		got = append(got, engine.SHA256())
	}
	want := []string{"wordcraft", "gridcraft", "word-a", "word-b", "deckcraft", "pdfcraft", "figcraft", "cadcraft", "newcraft"}
	if !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}
