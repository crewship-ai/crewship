package backupplan

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/backup/offsite"
)

// instanceFileExec writes real instance bundles an hour apart, so rotation
// can read their manifests from disk. Each bundle may name environment blobs
// it needs from the shared store. With a recipient the bundle is sealed like
// a real one (an off-site fetch refuses plaintext); without one it is a
// test-only plaintext bundle.
type instanceFileExec struct {
	db        *sql.DB
	dir       string
	recipient age.Recipient
	mu        sync.Mutex
	n         int
	blobs     func(n int) []string // digests the n-th bundle needs (1-based)
	paths     []string
}

func (e *instanceFileExec) Run(ctx context.Context, spec RunSpec, progress func(string)) (*RunResult, error) {
	e.mu.Lock()
	e.n++
	n := e.n
	e.mu.Unlock()
	for _, p := range []string{"copy", "pack", "encrypt"} {
		progress(p)
	}
	created := time.Now().UTC().Add(time.Duration(n-10) * time.Hour).Truncate(time.Second)
	m := &backup.Manifest{
		FormatVersion: backup.FormatVersion, Scope: backup.ScopeInstance, CreatedAt: created, CreatedBy: spec.Actor,
		CompatibleTargets: []backup.Target{backup.TargetAnyInstance},
		Encryption:        backup.Encryption{Enabled: true},
	}
	var digests []string
	if e.blobs != nil {
		digests = e.blobs(n)
		m.Contents.Environments = []backup.EnvironmentSummary{{Crew: "c", ID: "env", Blobs: digests}}
	}
	path := filepath.Join(e.dir, backup.BundleFileName(backup.ScopeInstance, "all", created))
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	opts := backup.WriteBundleOptions{NoEncrypt: true}
	if e.recipient != nil {
		opts = backup.WriteBundleOptions{Recipients: []age.Recipient{e.recipient}}
	}
	if err := backup.WriteBundle(f, m, strings.NewReader("payload "+spec.RunID), opts); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if len(digests) > 0 {
		if err := backup.AddEnvironmentRefs(ctx, e.db, backup.EnvironmentStoreFor(e.dir), path, digests); err != nil {
			return nil, err
		}
	}
	st, _ := os.Stat(path)
	e.mu.Lock()
	e.paths = append(e.paths, path)
	e.mu.Unlock()
	return &RunResult{Path: path, Size: st.Size(), SHA256: "sha-" + spec.RunID, Manifest: m}, nil
}

// Plans with scope instance apply their keep rules after a good run, like
// workspace plans: the keep_min floor and pins protect, everything else
// beyond them goes — its file, its environment layers (unless another
// kept bundle still needs them) and its off-site copies.
func TestService_InstancePlanRotatesItsBundles(t *testing.T) {
	h := newHarness(t, "2026-09-30T02:00:00Z")
	ctx := context.Background()
	dir := t.TempDir()
	h.svc.BackupsDir = func() (string, error) { return dir, nil }

	store := backup.EnvironmentStoreFor(dir)
	// The store holds layers encrypted (and the off-site copy refuses any
	// that is not): each test layer is sealed under one store generation.
	id, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	storeKey, err := store.KeyFor([]age.Recipient{id.Recipient()}, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	put := func(s string) string {
		_, obj, _, err := store.PutSealed(strings.NewReader(s), "", storeKey)
		if err != nil {
			t.Fatal(err)
		}
		return obj
	}
	shared, own1, own2, own3 := put("base layer every bundle shares"), put("layer of bundle 1"), put("layer of bundle 2"), put("layer of bundle 3")
	own := map[int]string{1: own1, 2: own2, 3: own3}
	exec := &instanceFileExec{db: h.db, dir: dir, recipient: id.Recipient(), blobs: func(n int) []string {
		if d, ok := own[n]; ok {
			return []string{shared, d}
		}
		return []string{shared}
	}}
	h.svc.Instance = exec

	remote := newMemDest()
	h.svc.Destinations = func(_ context.Context, id string) (offsite.Destination, *Destination, error) {
		return remote, &Destination{ID: id, Name: "remote"}, nil
	}
	d := &Destination{Name: "remote", Endpoint: "https://s3.example.com", Bucket: "b", AccessKeyID: "AK"}
	if err := InsertDestination(ctx, h.db, d, "enc", "u1", h.clock.Now()); err != nil {
		t.Fatal(err)
	}

	p := h.plan(func(p *Plan) {
		*p = Defaults(backup.PresetComplete)
		p.RecipientIDs = []string{h.key}
		p.KeepMin, p.KeepDaily, p.KeepWeekly, p.KeepMonthly = 1, 0, 0, 0
		p.Destinations = []string{"local", d.ID}
	})
	if p.Scope != ScopeInstance {
		t.Fatalf("plan scope = %s", p.Scope)
	}

	manual := func() string {
		t.Helper()
		ids, err := h.svc.StartManual(ctx, ManualRequest{PlanID: p.ID}, "")
		if err != nil || len(ids) != 1 {
			t.Fatalf("StartManual = %v, %v", ids, err)
		}
		h.svc.Wait()
		r, err := GetRun(ctx, h.db, ids[0])
		if err != nil || r.Status != StatusDone {
			t.Fatalf("run = %+v, %v", r, err)
		}
		return r.BundlePath
	}
	b1 := manual()
	if err := backup.PinCatalogEntry(ctx, h.db, b1); err != nil {
		t.Fatal(err)
	}
	b2 := manual()
	if _, err := os.Stat(b2); err != nil {
		t.Fatalf("the floor (keep_min 1) must keep the newest bundle: %v", err)
	}
	b3 := manual()

	// keep_min 1 keeps b3, the pin keeps b1; b2 goes.
	for _, keep := range []string{b1, b3} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("%s deleted: %v", filepath.Base(keep), err)
		}
	}
	if _, err := os.Stat(b2); !os.IsNotExist(err) {
		t.Fatalf("b2 survived rotation: %v", err)
	}
	if _, err := backup.GetCatalogEntry(ctx, h.db, b2); err == nil {
		t.Errorf("b2 is still in the catalog")
	}
	// Its own layer went; the shared one and the kept bundles' layers stay.
	if store.Has(own2) {
		t.Error("the dropped bundle's own environment layer was not collected")
	}
	for _, d := range []string{shared, own1, own3} {
		if !store.Has(d) {
			t.Errorf("layer %s a kept bundle needs was collected", d[:15])
		}
	}
	var refs int
	_ = h.db.QueryRow(`SELECT COUNT(*) FROM bundle_environment_refs WHERE bundle_ref = ?`, b2).Scan(&refs)
	if refs != 0 {
		t.Errorf("b2 still holds %d environment refs", refs)
	}
	// Its off-site copy went too; the kept bundles' copies stay.
	if copies, _ := CopiesOf(ctx, h.db, b2); len(copies) != 0 {
		t.Errorf("b2's copy record survived: %+v", copies)
	}
	b2Key := ObjectKey(ScopeInstance, "", b2)
	if _, ok := remote.objects[b2Key]; ok {
		t.Errorf("b2's remote copy survived")
	}
	for _, keep := range []string{b1, b3} {
		if _, ok := remote.objects[ObjectKey(ScopeInstance, "", keep)]; !ok {
			t.Errorf("remote copy of kept %s deleted", filepath.Base(keep))
		}
	}
	// The layers went off-site with the bundles; b2's own layer left the
	// destination with it, the ones the kept copies need stayed.
	layerKey := func(d string) string { k, _ := offsite.EnvironmentBlobKey("", d); return k }
	if _, ok := remote.objects[layerKey(own2)]; ok {
		t.Error("b2's own layer is still at the destination")
	}
	for _, d := range []string{shared, own1, own3} {
		if _, ok := remote.objects[layerKey(d)]; !ok {
			t.Errorf("layer %s a kept remote bundle needs was deleted", d[:15])
		}
	}

	// A catalog failure must not strand a downloaded file and prevent retry.
	retryDir := t.TempDir()
	if _, err := h.db.Exec(`CREATE TRIGGER reject_fetch_catalog BEFORE INSERT ON backup_catalog BEGIN SELECT RAISE(ABORT, 'catalog unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	failedPath, _, err := FetchOffsiteCopy(ctx, h.db, h.svc.Destinations, d.ID, ObjectKey(ScopeInstance, "", b3), retryDir)
	if err == nil {
		t.Fatal("catalog error was hidden")
	}
	if _, err := os.Stat(failedPath); !os.IsNotExist(err) {
		t.Fatalf("failed fetch left an unregistered bundle: %v", err)
	}
	if _, err := h.db.Exec(`DROP TRIGGER reject_fetch_catalog`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := FetchOffsiteCopy(ctx, h.db, h.svc.Destinations, d.ID, ObjectKey(ScopeInstance, "", b3), retryDir); err != nil {
		t.Fatalf("retry: %v", err)
	}

	// Restore from off-site onto a server that has neither the bundle nor
	// its layers: both come back, and the layers are the bundle's refs.
	fresh := t.TempDir()
	got, tr, err := FetchOffsiteCopy(ctx, h.db, h.svc.Destinations, d.ID, ObjectKey(ScopeInstance, "", b3), fresh)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Environments.Transferred != 2 {
		t.Fatalf("fetch = %+v", tr)
	}
	if m, err := backup.Inspect(ctx, got); err != nil || m.Scope != backup.ScopeInstance {
		t.Fatalf("fetched bundle: %+v, %v", m, err)
	}
	if entry, err := backup.GetCatalogEntry(ctx, h.db, got); err != nil || entry.Scope != string(backup.ScopeInstance) {
		t.Fatalf("fetched bundle is not usable through the catalog: %+v, %v", entry, err)
	}
	freshStore := backup.EnvironmentStoreFor(fresh)
	for _, d := range []string{shared, own3} {
		if !freshStore.Has(d) {
			t.Errorf("layer %s not restored from off-site", d[:15])
		}
	}
	_ = h.db.QueryRow(`SELECT COUNT(*) FROM bundle_environment_refs WHERE bundle_ref = ?`, got).Scan(&refs)
	if refs != 2 {
		t.Errorf("fetched bundle holds %d refs, want 2", refs)
	}
	// Two admissions can race before either local file exists. Exactly one
	// fetch publishes, and the loser must never remove the winner's bundle.
	concurrentDir := t.TempDir()
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, _, err := FetchOffsiteCopy(ctx, h.db, h.svc.Destinations, d.ID, ObjectKey(ScopeInstance, "", b3), concurrentDir)
			results <- err
		}()
	}
	close(start)
	wins := 0
	for range 2 {
		if <-results == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent fetch successes = %d, want 1", wins)
	}
	published := filepath.Join(concurrentDir, filepath.Base(b3))
	if _, err := backup.Inspect(ctx, published); err != nil {
		t.Fatalf("winner removed: %v", err)
	}
	if _, err := backup.GetCatalogEntry(ctx, h.db, published); err != nil {
		t.Fatalf("winner missing from catalog: %v", err)
	}

	if _, _, err := FetchOffsiteCopy(ctx, h.db, h.svc.Destinations, d.ID, ObjectKey(ScopeInstance, "", b3), fresh); err == nil {
		t.Error("fetching over an existing bundle must be refused")
	}
}
