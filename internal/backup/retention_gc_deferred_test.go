package backup

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// captureSlog routes the default logger into a buffer for one test. It is
// not parallel, so no other test logs through the swapped default.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// Retention drops bundles and then collects environment layers. When a
// bundle beside the store cannot be read, collection is deferred: retention
// still succeeds (the dropped bundles are gone and their remote copies must
// still be dropped), but the deferral is logged with its reason instead of
// being silently ignored.
func TestRotateWithPolicy_LogsDeferredEnvironmentGC(t *testing.T) {
	ctx := context.Background()
	db := testutil.MigratedSQLDB(t)
	dir := t.TempDir()
	now := time.Now().UTC()
	newest := writeBundleFile(t, dir, covManifestForWorkspace("ws_gc", now.Add(-time.Hour)), "p")
	old := writeBundleFile(t, dir, covManifestForWorkspace("ws_gc", now.AddDate(0, 0, -100)), "p")
	for _, p := range []string{newest, old} {
		if err := UpsertCatalogEntry(ctx, db, CatalogEntry{FilePath: p, Scope: "workspace", WorkspaceID: "ws_gc", CreatedAt: now, SHA256: p}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "damaged.tar.zst"), []byte("not a bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	deleted, err := RotateWithPolicy(ctx, db, dir, "ws_gc", RetentionPolicy{KeepMin: 1}, false)
	if err != nil {
		t.Fatalf("a deferred collection must not fail retention: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != old {
		t.Fatalf("deleted = %v, want only %s", deleted, old)
	}
	if !strings.Contains(logs.String(), "not collected after retention") || !strings.Contains(logs.String(), "damaged.tar.zst") {
		t.Fatalf("deferral not logged with its reason:\n%s", logs.String())
	}
}

// Deleting one bundle returns the collection report, so the API can show
// a deferral instead of dropping it.
func TestReleaseBundleEnvironments_ReturnsDeferred(t *testing.T) {
	db := openEnvDB(t)
	dir := t.TempDir()
	store := EnvironmentStoreFor(dir)
	d := gcOrphan(t, store)
	if err := os.WriteFile(filepath.Join(dir, "damaged.tar.zst"), []byte("not a bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	gc, err := ReleaseBundleEnvironments(context.Background(), db, filepath.Join(dir, "gone.tar.zst"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gc.Deferred, "damaged.tar.zst") || !store.Has(d) {
		t.Fatalf("gc = %+v; want a deferral naming the unreadable bundle and the layer kept", gc)
	}
	if LogEnvironmentGCDeferred(EnvironmentGC{}, "x") {
		t.Fatal("a collection that ran was logged as deferred")
	}
}
