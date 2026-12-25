package api

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

type namedEngine struct {
	craftengine.Engine
	name string
}

func (n *namedEngine) SHA256() string { return n.name }

// With no saved documents, Word and Sheet are prepared first after a start,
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
	recent, err := recentApplications(t.Context(), setupTestDB(t))
	if err != nil || len(recent) != 0 {
		t.Fatalf("fresh database returned %v, err %v", recent, err)
	}
	for _, engine := range d.startupEngines(recent) {
		got = append(got, engine.SHA256())
	}
	want := []string{"wordcraft", "gridcraft", "word-a", "word-b", "deckcraft", "pdfcraft", "figcraft", "cadcraft", "newcraft"}
	if !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

// preparedEngine tells the test when its preparation starts.
type preparedEngine struct {
	craftengine.Engine
	name    string
	started chan<- string
}

func (p *preparedEngine) Application() string { return p.name }
func (p *preparedEngine) Runtime() string     { return "test" }
func (p *preparedEngine) SHA256() string      { return p.name }
func (p *preparedEngine) Prepare(context.Context) error {
	p.started <- p.name
	return nil
}

// After a restart people go on with what they worked on: the application of the
// document saved last is prepared first, whatever the default order says.
func TestStartupPreparesRecentlyUsedApplicationsFirst(t *testing.T) {
	f := pagesTransferSetup(t)
	saved := func(page, app string, version int, at string) {
		if version == 1 {
			f.seedPage(t, page, page, page, f.userID, "")
			mustExec(t, f.db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) VALUES(?,?,?,?,?,?)`,
				page, f.wsID, app, strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64))
			mustExec(t, f.db, `INSERT INTO artifact_version_heads(workspace_id,page_id,content_type,latest_version) VALUES(?,?,?,1)`, f.wsID, page, app)
		} else {
			mustExec(t, f.db, `UPDATE artifact_version_heads SET latest_version=? WHERE workspace_id=? AND page_id=?`, version, f.wsID, page)
		}
		mustExec(t, f.db, `INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,actor,created_at) VALUES(?,?,?,'{"entry_point":"d","files":{}}','user',?)`, f.wsID, page, version, at)
	}
	saved("old-deck", "deckcraft", 1, "2026-12-01T08:00:00Z")
	saved("a-word", "wordcraft", 1, "2026-12-20T08:00:00Z")
	saved("a-pdf", "pdfcraft", 1, "2026-12-10T08:00:00Z")
	saved("old-deck", "deckcraft", 2, "2026-12-24T17:30:00Z")

	started := make(chan string, 16)
	d := &craftNativeDocumentsHTTP{profiles: map[string]CraftNativeDocumentProfile{}, retainedWord: map[craftNativeDocumentPin]qualifiedNativeDocumentProfile{}}
	for _, app := range []string{"cadcraft", "deckcraft", "figcraft", "gridcraft", "pdfcraft", "wordcraft"} {
		d.profiles[app] = CraftNativeDocumentProfile{Application: app, Engine: &preparedEngine{name: app, started: started}}
	}
	d.retainedWord[craftNativeDocumentPin{sha256: "earlier"}] = qualifiedNativeDocumentProfile{profile: CraftNativeDocumentProfile{Engine: &preparedEngine{name: "earlier", started: started}}}
	defer d.forgetEngines()
	d.warmEngines(f.db, slog.New(slog.DiscardHandler))

	want := []string{"deckcraft", "wordcraft", "earlier", "pdfcraft", "gridcraft", "figcraft", "cadcraft"}
	var got []string
	for range want {
		select {
		case name := <-started:
			got = append(got, name)
		case <-time.After(10 * time.Second):
			t.Fatalf("prepared only %v", got)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

// Without an answer from the database the start keeps the default order.
func TestStartupKeepsTheDefaultOrderWithoutTheDatabase(t *testing.T) {
	db := setupTestDB(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if recent, err := recentApplications(ctx, db); err == nil || recent != nil {
		t.Fatalf("recent %v, err %v", recent, err)
	}
	if got := orderedApplications(nil); !slices.Equal(got, engineOrder) {
		t.Fatalf("order %v, want %v", got, engineOrder)
	}
	// An application this server does not know is not invented.
	if got := orderedApplications([]string{"newcraft"}); !slices.Equal(got, engineOrder) {
		t.Fatalf("order %v, want %v", got, engineOrder)
	}
}
