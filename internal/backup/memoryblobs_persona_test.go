package backup_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/memory"
)

// The persona editor records one memory_versions row per save with
// tier 'persona' and payload_ref set to the live PERSONA.md. It writes no
// version-store blob. A workspace backup used to count every such row as
// a missing blob and mark the bundle incomplete, and a restore pointed the
// row into the version store where no file would ever exist.
func TestWorkspaceBackup_PersonaRowNotIncomplete(t *testing.T) {
	ctx := context.Background()
	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)

	sourceBlobRoot := filepath.Join(t.TempDir(), "versions")
	rec, err := memory.RecordVersion(ctx, source, memory.VersionRecord{
		WorkspaceID: workspaceID,
		Path:        "topics/pins.md",
		Tier:        memory.TierPins,
		Content:     []byte("a real version with a blob"),
		WrittenBy:   "u_admin",
		BlobRoot:    sourceBlobRoot,
	})
	if err != nil {
		t.Fatalf("RecordVersion: %v", err)
	}

	persona := filepath.Join(t.TempDir(), "crews", "c_alpha", "shared", ".memory", "PERSONA.md")
	if err := os.MkdirAll(filepath.Dir(persona), 0o700); err != nil {
		t.Fatal(err)
	}
	current := []byte("# persona, second save\n")
	if err := os.WriteFile(persona, current, 0o600); err != nil {
		t.Fatal(err)
	}
	first := []byte("# persona, first save\n")
	oldSha, curSha := sha256Hex(first), sha256Hex(current)
	for id, body := range map[string][]byte{"mv_p0": first, "mv_p1": current} {
		if _, err := source.ExecContext(ctx, `INSERT INTO memory_versions (id, workspace_id, path, tier, sha256, bytes, payload_ref)
			VALUES (?, ?, ?, 'persona', ?, ?, ?)`, id, workspaceID, persona, sha256Hex(body), len(body), persona); err != nil {
			t.Fatalf("seed persona row: %v", err)
		}
	}

	const passphrase = "persona-reference-passphrase-123"
	created, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope:       backup.ScopeWorkspace,
		WorkspaceID: workspaceID,
		OutputDir:   t.TempDir(),
		Actor:       backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
		Passphrase:  passphrase,
		BlobRoot:    sourceBlobRoot,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	c := created.Manifest.Contents
	if c.MemoryBlobsIncluded != 1 || c.MemoryBlobsMissing != 0 {
		t.Fatalf("memory blobs included=%d missing=%d, want 1 and 0 (persona rows carry no blob by design)", c.MemoryBlobsIncluded, c.MemoryBlobsMissing)
	}
	for _, item := range c.Incomplete {
		if item.Kind == backup.IncompleteMemoryBlobMissing {
			t.Fatalf("persona rows produced a false incomplete item: %+v", item)
		}
	}

	target := openMigratedDB(t)
	targetBlobRoot := filepath.Join(t.TempDir(), "target-versions")
	if _, err := backup.RestoreConfirmed(ctx, target, backup.RestoreOptions{
		Path:       created.Path,
		Passphrase: passphrase,
		Actor:      backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
		BlobRoot:   targetBlobRoot,
	}); err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	for _, id := range []string{"mv_p0", "mv_p1"} {
		var ref string
		if err := target.QueryRowContext(ctx, `SELECT payload_ref FROM memory_versions WHERE id = ?`, id).Scan(&ref); err != nil {
			t.Fatalf("restored persona row %s: %v", id, err)
		}
		if ref != persona {
			t.Errorf("persona row %s payload_ref = %q, want the untouched reference %q", id, ref, persona)
		}
	}
	var ref string
	if err := target.QueryRowContext(ctx, `SELECT payload_ref FROM memory_versions WHERE workspace_id = ? AND sha256 = ?`, workspaceID, rec.Sha256).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(targetBlobRoot, rec.Sha256[:2], rec.Sha256); ref != want {
		t.Errorf("blob-backed row payload_ref = %q, want %q", ref, want)
	}
	// The current save still reads through its reference; the superseded
	// one is refused instead of being answered with the newer content.
	if got, err := memory.ReadVersion(ctx, target, workspaceID, persona, curSha); err != nil || !bytes.Equal(got, current) {
		t.Errorf("current persona version = %q, %v", got, err)
	}
	if _, err := memory.ReadVersion(ctx, target, workspaceID, persona, oldSha); err == nil {
		t.Error("superseded persona version was served with the current PERSONA.md content")
	}
}

// A memory-blobs entry whose bytes do not hash to its name must not land
// in the instance-wide content-addressed store. Its row then reads as a
// version without content, as with a blob the source never had.
func TestRestoreMemoryBlobs_RejectsDigestMismatch(t *testing.T) {
	ctx := context.Background()
	good := []byte("the real version")
	goodSha := sha256Hex(good)
	claimedSha := sha256Hex([]byte("what the row says"))

	payloadBytes := buildMemoryBlobsPayload(t, map[string][]byte{
		"memory-blobs/" + goodSha[:2] + "/" + goodSha:       good,
		"memory-blobs/" + claimedSha[:2] + "/" + claimedSha: []byte("planted bytes"),
	})
	extracted, err := backup.ExtractPayload(ctx, bytes.NewReader(payloadBytes))
	if err != nil {
		t.Fatalf("ExtractPayload: %v", err)
	}
	defer func() { _ = extracted.Close() }()

	blobRoot := t.TempDir()
	n, err := backup.RestoreMemoryBlobs(ctx, blobRoot, extracted, map[string]string{goodSha: goodSha, claimedSha: claimedSha})
	if err != nil {
		t.Fatalf("RestoreMemoryBlobs: %v", err)
	}
	if n != 1 {
		t.Errorf("restored %d blob(s), want 1 (only the one whose bytes match)", n)
	}
	if got, err := os.ReadFile(filepath.Join(blobRoot, goodSha[:2], goodSha)); err != nil || !bytes.Equal(got, good) {
		t.Errorf("matching blob = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(blobRoot, claimedSha[:2], claimedSha)); !os.IsNotExist(err) {
		t.Errorf("mismatching blob landed under its claimed digest (stat err %v)", err)
	}
	entries, err := os.ReadDir(filepath.Join(blobRoot, claimedSha[:2]))
	if err == nil && len(entries) > 0 && claimedSha[:2] != goodSha[:2] {
		t.Errorf("a leftover file stayed next to the refused blob: %v", entries)
	}
}
