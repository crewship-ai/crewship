package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// slowPreparingWordEngine is a Word engine whose one-time preparation takes
// prepare. It refuses to run before it was prepared and counts preparations.
type slowPreparingWordEngine struct {
	wordProfileTestEngine
	prepare  time.Duration
	prepared atomic.Int32
}

func (e *slowPreparingWordEngine) Prepare(context.Context) error {
	time.Sleep(e.prepare)
	e.prepared.Add(1)
	return nil
}

func (e *slowPreparingWordEngine) Run(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	if e.prepared.Load() == 0 {
		return errors.New("run before the engine was prepared")
	}
	return e.wordProfileTestEngine.Run(ctx, dir, args, stdout, stderr)
}

func slowWordProfile(rev, engineHash, bundleHash string, prepare time.Duration) (CraftNativeDocumentProfile, *slowPreparingWordEngine) {
	bundle := strings.Repeat(bundleHash, 64)
	engine := &slowPreparingWordEngine{wordProfileTestEngine: wordProfileTestEngine{digest: strings.Repeat(engineHash, 64)}, prepare: prepare}
	return CraftNativeDocumentProfile{
		Application: "wordcraft", EngineRevision: strings.Repeat(rev, 40), Engine: engine,
		EditorBundle: bundle, EditorURL: "/_editor/b/" + bundle + "/index.html", Bundled: true,
	}, engine
}

// The live activation of a new WordCraft version starts its engine's
// preparation in the background. A document created right after it waits for
// that preparation (it does not compile a second time) and validates against a
// deadline that starts only once the engine is ready, however slow the
// preparation was: never "invalid native document".
func TestCraftWordValidatesRightAfterActivationWithASlowPreparation(t *testing.T) {
	old, oldEngine := slowWordProfile("a", "b", "c", 0)
	next, nextEngine := slowWordProfile("d", "e", "f", 400*time.Millisecond)
	initial := []byte("{\n  \"text\": \"Word profile one\"\n}\n")
	edited := []byte(`{"text":"Word profile one edited"}`)
	testCraftWordProfilesAcrossDefaultChange(t, old, next, initial, edited)
	// The helper opens a second router over the same engines after a shutdown (which releases
	// them), so each router prepares an engine once; Run itself refuses an unprepared engine.
	if oldEngine.prepared.Load() == 0 || nextEngine.prepared.Load() == 0 || nextEngine.prepared.Load() > 2 {
		t.Fatalf("preparations: old %d, new %d", oldEngine.prepared.Load(), nextEngine.prepared.Load())
	}
}

// When the engine is still being prepared past the short wait, the answer says
// so (503 craft_engine_preparing, Retry-After) and nothing is stored.
func TestCraftWordInitializeWhileTheEngineIsPreparing(t *testing.T) {
	wait := mooring.EnginePrepareWait
	mooring.EnginePrepareWait = 50 * time.Millisecond
	t.Cleanup(func() { mooring.EnginePrepareWait = wait })
	profile, engine := slowWordProfile("1", "2", "3", 2*time.Second)
	f, _, _ := craftNativeHTTPFixture(t)
	const page = "word-preparing"
	f.seedPage(t, page, page, "Word while preparing", f.userID, "")
	router, err := NewRouter(f.db, "word-preparing-test-secret-32-char", newTestLogger(), WithCraftNativeHTTP(CraftNativeHTTPConfig{
		Enabled: true, Profiles: map[string]CraftNativeDocumentProfile{"wordcraft": profile},
		newOwnerClock: func() (mooring.OwnerClock, error) {
			return &collaborationAdmissionTestClock{boot: "word-preparing-test", now: time.Second}, nil
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	bearer := mintIngressScopedToken(t, f.db, f.userID, "word-preparing", "pages:*")
	call := craftNativeInitializeTCP(t, router, f.wsID)
	body := map[string]any{"application_id": "wordcraft", "bytes": []byte(`{"text":"while preparing"}`)}
	status, raw := call(http.MethodPost, page, "initialize", bearer, "", body)
	var refusal struct{ Code, Error string }
	if status != http.StatusServiceUnavailable || json.Unmarshal(raw, &refusal) != nil || refusal.Code != "craft_engine_preparing" || !strings.Contains(refusal.Error, "Preparing WordCraft") {
		t.Fatalf("initialize while preparing: %d %s", status, raw)
	}
	var stored int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM craft_native_documents WHERE page_id=?`, page).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("a document was stored while the engine was preparing: %d %v", stored, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for engine.prepared.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if status, raw = call(http.MethodPost, page, "initialize", bearer, "", body); status != 201 {
		t.Fatalf("initialize once prepared: %d %s", status, raw)
	}
	if engine.prepared.Load() != 1 {
		t.Fatalf("the engine was prepared %d times", engine.prepared.Load())
	}
}
