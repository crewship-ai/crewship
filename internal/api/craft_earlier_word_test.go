package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func earlierWordProfile(mark string) CraftNativeDocumentProfile {
	bundle := strings.Repeat(mark, 64)
	return CraftNativeDocumentProfile{Application: craftapps.Word, EngineRevision: strings.Repeat(mark, 40),
		Engine: &wordProfileTestEngine{digest: bundle}, EditorBundle: bundle, EditorURL: "/_editor/b/" + bundle + "/index.html", Bundled: true}
}

func wordIdentity(p CraftNativeDocumentProfile) CraftWordIdentity {
	return CraftWordIdentity{EngineRevision: p.EngineRevision, EngineSHA256: p.Engine.SHA256(), EditorBundle: p.EditorBundle}
}

// earlierWordRig is a server whose current Word runs and whose documents were
// written with the given versions, none of which it has.
type earlierWordRig struct {
	f       *pagesTransferRig
	router  *Router
	h       *CraftAppsAdminHandler
	current CraftNativeDocumentProfile
	call    func(method, page, route, bearer, session string, body any) (int, json.RawMessage)
	bearer  string
}

func newEarlierWordRig(t *testing.T, current CraftNativeDocumentProfile, policy *craftapps.Policy, install CraftEarlierWordInstall, documents ...CraftWordIdentity) *earlierWordRig {
	t.Helper()
	first, longest, again := craftInstallRetryFirst, craftInstallRetryMax, craftEarlierWordCheck
	craftInstallRetryFirst, craftInstallRetryMax, craftEarlierWordCheck = 5*time.Millisecond, 20*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { craftInstallRetryFirst, craftInstallRetryMax, craftEarlierWordCheck = first, longest, again })
	f, _, _ := craftNativeHTTPFixture(t)
	mustExec(t, f.db, "DELETE FROM craft_native_documents WHERE page_id='native-page'")
	rig := &earlierWordRig{f: f, current: current}
	for _, want := range documents {
		rig.document(t, want)
	}
	router, err := NewRouter(f.db, "earlier-word-test-secret-32-chars", newTestLogger(), WithCraftNativeHTTP(CraftNativeHTTPConfig{
		Enabled: true, AutoInstall: true, InstallEarlierWord: install, RequireWordCompatibility: true, Policy: policy,
		Profiles:   map[string]CraftNativeDocumentProfile{craftapps.Word: current},
		Components: map[string]craftapps.Component{craftapps.Word: {Available: true}},
		Install: func(context.Context, string, io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error) {
			return CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("unused")
		},
		newOwnerClock: func() (mooring.OwnerClock, error) {
			return &collaborationAdmissionTestClock{boot: "earlier-word", now: time.Second}, nil
		}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	rig.router, rig.h = router, &CraftAppsAdminHandler{r: router}
	rig.call = craftNativeInitializeTCP(t, router, f.wsID)
	rig.bearer = mintIngressScopedToken(t, f.db, f.userID, "earlier-word", "pages:*")
	return rig
}

func (rig *earlierWordRig) document(t *testing.T, want CraftWordIdentity) {
	t.Helper()
	page := "word-" + want.EditorBundle[:4]
	rig.f.seedPage(t, page, page, "Earlier Word document", rig.f.userID, "")
	mustExec(t, rig.f.db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle)
		VALUES(?,?,'wordcraft',?,?,?)`, page, rig.f.wsID, want.EngineRevision, want.EngineSHA256, want.EditorBundle)
}

func (rig *earlierWordRig) state(t *testing.T, want CraftWordIdentity) string {
	return rig.router.craftEditorState(t.Context(), rig.router.craftNativeHTTP.apps, craftapps.Word,
		craftNativeDocumentPin{revision: want.EngineRevision, sha256: want.EngineSHA256, bundle: want.EditorBundle})
}

func (rig *earlierWordRig) create(t *testing.T, page string) int {
	t.Helper()
	rig.f.seedPage(t, page, page, "New Word document", rig.f.userID, "")
	status, raw := rig.call(http.MethodPost, page, "initialize", rig.bearer, "", map[string]any{"application_id": "wordcraft", "bytes": []byte(`{"text":"new"}`)})
	if status == 503 && !strings.Contains(string(raw), "word_profile_unavailable") {
		t.Fatalf("create %s: %d %s", page, status, raw)
	}
	var partial bool
	if err := rig.f.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM artifact_version_heads WHERE page_id=?
		UNION ALL SELECT 1 FROM craft_native_documents WHERE page_id=?)`, page, page).Scan(&partial); err != nil || partial != (status == 201) {
		t.Fatalf("create %s: %d, state written %v, %v", page, status, partial, err)
	}
	var made craftNativeInitializeResponse
	if status == 201 && json.Unmarshal(raw, &made) != nil {
		t.Fatal("unreadable answer")
	}
	return status
}

var wordOn = &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Word: true}}

// Documents of two earlier versions, both missing. Each is added while the
// server runs, one at a time and only because a document needs it. New Word
// documents wait until the last one is there; then old and new both work.
func TestEarlierWordVersionsAreAddedForTheirDocuments(t *testing.T) {
	a, b := earlierWordProfile("a"), earlierWordProfile("b")
	var mu sync.Mutex
	var asked []CraftWordIdentity
	running, online := 0, false
	install := func(_ context.Context, want CraftWordIdentity) (CraftNativeDocumentProfile, error) {
		mu.Lock()
		asked = append(asked, want)
		running++
		if running > 1 {
			t.Error("two versions were added at once")
		}
		up := online
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		if want == wordIdentity(b) && !up {
			return CraftNativeDocumentProfile{}, errors.New("dial tcp: network is unreachable")
		}
		if want == wordIdentity(a) {
			return a, nil
		}
		return b, nil
	}
	rig := newEarlierWordRig(t, earlierWordProfile("f"), wordOn, install, wordIdentity(a), wordIdentity(b))
	if got := rig.state(t, wordIdentity(a)); got != craftEditorPreparing {
		t.Fatalf("before the first attempt = %q", got)
	}
	rig.router.StartCraftInstalls()
	waitCraft(t, "the reachable version", func() bool { return rig.state(t, wordIdentity(a)) == "" })
	waitCraft(t, "the failure of the other", func() bool { return rig.state(t, wordIdentity(b)) == craftEditorFailed })
	if got := rig.create(t, "word-too-early"); got != 503 {
		t.Fatalf("a new document while a needed version is missing = %d, want 503", got)
	}
	mu.Lock()
	online = true
	mu.Unlock()
	waitCraft(t, "the other version after a retry", func() bool { return rig.state(t, wordIdentity(b)) == "" })
	if got := rig.create(t, "word-afterwards"); got != 201 {
		t.Fatalf("a new document once every version is there = %d, want 201", got)
	}
	mu.Lock()
	for _, want := range asked {
		if want != wordIdentity(a) && want != wordIdentity(b) {
			t.Errorf("asked for %+v, which no document needs", want)
		}
	}
	mu.Unlock()

	// A restore while the server runs brings a document of one more version.
	c := earlierWordProfile("c")
	rig.document(t, wordIdentity(c))
	waitCraft(t, "a version asked for after the restore", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(asked, wordIdentity(c))
	})
}

// A version no release has is not asked for over and over as a failure, does
// not keep another one away, and the server says the document cannot open.
func TestEarlierWordVersionNobodyPublished(t *testing.T) {
	a, unknown := earlierWordProfile("b"), earlierWordProfile("a")
	install := func(_ context.Context, want CraftWordIdentity) (CraftNativeDocumentProfile, error) {
		if want == wordIdentity(a) {
			return a, nil
		}
		return CraftNativeDocumentProfile{}, ErrCraftWordNotPublished
	}
	rig := newEarlierWordRig(t, earlierWordProfile("f"), wordOn, install, wordIdentity(unknown), wordIdentity(a))
	if rig.h.addEarlierWords(t.Context()) {
		t.Fatal("a version no release has asks for a retry")
	}
	if got := rig.state(t, wordIdentity(unknown)); got != craftEditorFailed {
		t.Fatalf("unknown version = %q", got)
	}
	if got := rig.state(t, wordIdentity(a)); got != "" {
		t.Fatalf("published version = %q", got)
	}
}

// The package decides nothing about whose documents it opens: one with another
// identity than asked for is refused.
func TestEarlierWordRefusesAnotherVersion(t *testing.T) {
	a := earlierWordProfile("a")
	install := func(context.Context, CraftWordIdentity) (CraftNativeDocumentProfile, error) {
		return earlierWordProfile("b"), nil
	}
	rig := newEarlierWordRig(t, earlierWordProfile("f"), wordOn, install, wordIdentity(a))
	if !rig.h.addEarlierWords(t.Context()) || rig.state(t, wordIdentity(a)) != craftEditorFailed || len(rig.router.craftNativeDocuments.retainedWord) != 0 {
		t.Fatal("another version was accepted")
	}
}

func TestEarlierWordIsLeftAloneWhileWordIsOff(t *testing.T) {
	install := func(context.Context, CraftWordIdentity) (CraftNativeDocumentProfile, error) {
		t.Error("downloaded for an application that is off")
		return CraftNativeDocumentProfile{}, errors.New("off")
	}
	rig := newEarlierWordRig(t, earlierWordProfile("f"), &craftapps.Policy{}, install, wordIdentity(earlierWordProfile("a")))
	if rig.h.addEarlierWords(t.Context()) {
		t.Fatal("retry although Word is off")
	}
}

type gatedWordEngine struct {
	wordProfileTestEngine
	started, release chan struct{}
}

func (e *gatedWordEngine) Prepare(context.Context) error {
	close(e.started)
	<-e.release
	return nil
}

// Preparing an engine takes most of the memory a small server has: an earlier
// version is not even fetched while a current one is being prepared.
func TestEarlierWordWaitsForTheCurrentEngines(t *testing.T) {
	current, a := earlierWordProfile("f"), earlierWordProfile("a")
	engine := &gatedWordEngine{wordProfileTestEngine: wordProfileTestEngine{digest: current.EditorBundle}, started: make(chan struct{}), release: make(chan struct{})}
	current.Engine = engine
	asked := make(chan bool, 1)
	install := func(context.Context, CraftWordIdentity) (CraftNativeDocumentProfile, error) {
		asked <- craftengine.Prepared(engine)
		return a, nil
	}
	rig := newEarlierWordRig(t, current, wordOn, install, wordIdentity(a))
	var once sync.Once
	release := func() { once.Do(func() { close(engine.release) }) }
	t.Cleanup(release)
	<-engine.started
	rig.router.StartCraftInstalls()
	select {
	case <-asked:
		t.Fatal("an earlier version was fetched while the current engine was being prepared")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if !<-asked {
		t.Fatal("the current engine was not ready")
	}
}

// While the current Word is missing, new documents use the one retained
// version. Another version added for its documents must not end that.
func TestAddedEarlierWordKeepsTheCreationVersion(t *testing.T) {
	a, b := earlierWordProfile("a"), earlierWordProfile("b")
	d := newCraftNativeDocumentsHTTP(nil, nil)
	for _, p := range []CraftNativeDocumentProfile{a, b} {
		id := wordIdentity(p)
		if err := d.addRetainedWord(craftNativeDocumentPin{revision: id.EngineRevision, sha256: id.EngineSHA256, bundle: id.EditorBundle}, p); err != nil {
			t.Fatal(err)
		}
	}
	got, ok := d.creationProfile(craftapps.Word)
	if !ok || got.Store.EditorBundle != a.EditorBundle || d.wordCreationEngine() != a.Engine {
		t.Fatalf("creation version = %+v, %v", got.Store, ok)
	}
}

// Without internet access and without the current Word, documents written with
// the current version are not said to need one that was never released. Each
// reason is logged once, and the true one still comes when Word is there.
func TestCurrentWordNotDownloadedIsNotCalledUnpublished(t *testing.T) {
	install := func(context.Context, CraftWordIdentity) (CraftNativeDocumentProfile, error) {
		return CraftNativeDocumentProfile{}, ErrCraftWordNotPublished // what the server says of the current version, too
	}
	rig := newEarlierWordRig(t, earlierWordProfile("f"), wordOn, install, wordIdentity(earlierWordProfile("a")))
	var log bytes.Buffer
	rig.router.logger = slog.New(slog.NewTextHandler(&log, nil))
	const missing, unpublished = "has not been downloaded", "no known release has"
	rounds := func() {
		for range 3 {
			if rig.h.addEarlierWords(t.Context()) {
				t.Fatal("asks for a retry of its own")
			}
		}
	}
	rig.h.setComponent(craftapps.Word, craftapps.Component{Reason: craftapps.ReasonInstallFailed})
	rounds()
	if strings.Count(log.String(), missing) != 1 || strings.Contains(log.String(), unpublished) {
		t.Fatalf("without the current Word:\n%s", log.String())
	}
	log.Reset()
	rig.h.setComponent(craftapps.Word, craftapps.Component{Available: true})
	rounds()
	if strings.Count(log.String(), unpublished) != 1 || strings.Contains(log.String(), missing) {
		t.Fatalf("with the current Word:\n%s", log.String())
	}
}

func TestEarlierWordPreparesDespiteCurrentDownloadFailure(t *testing.T) {
	old := earlierWordProfile("a")
	want := wordIdentity(old)
	offline := true
	rig := newEarlierWordRig(t, earlierWordProfile("f"), wordOn, func(_ context.Context, id CraftWordIdentity) (CraftNativeDocumentProfile, error) {
		if id != want {
			t.Fatalf("unexpected profile: %v", id)
		}
		if offline {
			return CraftNativeDocumentProfile{}, errors.New("earlier release offline")
		}
		return old, nil
	}, want)
	r := rig.router
	r.craftNativeDocuments.applications = nil
	r.craftNativeHTTPConfig.Components[craftapps.Word] = craftapps.Component{Reason: craftapps.ReasonInstallFailed}
	r.craftInstallFailed = map[string]bool{craftapps.Word: true}
	r.craftNativeHTTPConfig.EarlierWordDownloads = map[CraftWordIdentity]bool{want: true}
	if got := rig.state(t, want); got != craftEditorPreparing {
		t.Fatalf("before earlier download: %q", got)
	}
	other := want
	other.EditorBundle = strings.Repeat("b", 64)
	if got := rig.state(t, other); got != craftEditorFailed {
		t.Fatalf("unavailable editor bundle: %q", got)
	}
	if !rig.h.addEarlierWords(t.Context()) || rig.state(t, want) != craftEditorFailed {
		t.Fatal("failed earlier download left editor preparing")
	}
	offline = false
	if rig.h.addEarlierWords(t.Context()) || rig.state(t, want) != "" {
		t.Fatal("earlier editor did not open after recovery")
	}
}
