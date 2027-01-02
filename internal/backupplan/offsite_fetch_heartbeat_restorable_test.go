package backupplan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/backup/offsite"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// putTestBundle writes an instance bundle under key at dst, sealed to rcpt or
// plaintext when rcpt is nil.
func putTestBundle(t *testing.T, dst *memDest, key string, rcpt age.Recipient) {
	t.Helper()
	m := &backup.Manifest{
		FormatVersion: backup.FormatVersion, Scope: backup.ScopeInstance,
		CreatedAt: time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC), CreatedBy: backup.Actor{UserID: "u1"},
		CompatibleTargets: []backup.Target{backup.TargetAnyInstance},
	}
	opts := backup.WriteBundleOptions{NoEncrypt: true}
	if rcpt != nil {
		opts = backup.WriteBundleOptions{Recipients: []age.Recipient{rcpt}}
	}
	var buf bytes.Buffer
	if err := backup.WriteBundle(&buf, m, strings.NewReader("instance payload"), opts); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	if _, err := dst.Put(context.Background(), key, bytes.NewReader(buf.Bytes()), int64(buf.Len()), hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
}

// A copy at a destination whose manifest says it is not encrypted is not a
// bundle any supported Crewship writes. Fetching it is refused the same way
// an upload of it is, and nothing is published or cataloged.
func TestFetchOffsiteCopy_RefusesPlaintext(t *testing.T) {
	ctx := t.Context()
	db := testutil.MigratedSQLDB(t)
	dst := newMemDest()
	open := func(context.Context, string) (offsite.Destination, *Destination, error) {
		return dst, &Destination{ID: "dest"}, nil
	}
	plainName := backup.BundleFileName(backup.ScopeInstance, "all", time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC))
	plainKey := "instance/" + plainName
	putTestBundle(t, dst, plainKey, nil)

	dir := t.TempDir()
	path, _, err := FetchOffsiteCopy(ctx, db, open, "dest", plainKey, dir)
	if !errors.Is(err, ErrFetchedBundleNotEncrypted) || path != "" {
		t.Fatalf("plaintext copy fetched: path=%q err=%v", path, err)
	}
	if !strings.Contains(err.Error(), "age-v1") {
		t.Fatalf("refusal does not name the required encryption: %v", err)
	}
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".zst") || strings.HasPrefix(e.Name(), ".offsite-fetch-") {
			t.Fatalf("refused fetch left %s behind", e.Name())
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM backup_catalog`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("refused fetch cataloged %d bundle(s), err=%v", n, err)
	}

	// The same bundle sealed with age-v1 is fetched and cataloged.
	id, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	sealedKey := "instance/sealed-" + plainName
	putTestBundle(t, dst, sealedKey, id.Recipient())
	got, _, err := FetchOffsiteCopy(ctx, db, open, "dest", sealedKey, dir)
	if err != nil {
		t.Fatalf("sealed copy refused: %v", err)
	}
	if entry, err := backup.GetCatalogEntry(ctx, db, got); err != nil || !entry.Encrypted {
		t.Fatalf("sealed copy not cataloged as encrypted: %+v %v", entry, err)
	}
}

type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A heartbeat check URL carries its secret in the path. A transport failure
// (*url.Error) must not copy it into the server log or the stored status.
func TestPingHeartbeat_RedactsURL(t *testing.T) {
	const secret = "check-path-secret"
	raw := "https://hc-ping.example.com/" + secret + "?token=qsecret"
	h := newHarness(t, "2026-09-30T02:00:00Z")
	logs := &syncBuffer{}
	h.svc.Logger = slog.New(slog.NewTextHandler(logs, nil))
	h.svc.HeartbeatClient = &http.Client{Transport: failingTransport{err: errors.New("dial tcp 203.0.113.7:443: i/o timeout")}}
	h.svc.allowPrivateHeartbeat = true
	set := DefaultSettings()
	set.HeartbeatURL = &raw
	if err := SaveSettings(context.Background(), h.db, set, "u1", h.clock.Now()); err != nil {
		t.Fatal(err)
	}

	h.svc.pingHeartbeat(raw)
	h.svc.wg.Wait()

	got, err := LoadSettings(context.Background(), h.db)
	if err != nil {
		t.Fatal(err)
	}
	if got.HeartbeatLastError == nil {
		t.Fatalf("failed ping not recorded: %+v", got)
	}
	stored := *got.HeartbeatLastError
	for _, leak := range []string{secret, "qsecret"} {
		if strings.Contains(stored, leak) {
			t.Fatalf("stored heartbeat status leaks the URL secret: %q", stored)
		}
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("heartbeat log leaks the URL secret: %s", logs.String())
		}
	}
	if !strings.Contains(stored, "hc-ping.example.com") || !strings.Contains(stored, "i/o timeout") {
		t.Fatalf("redacted status lost the host or the cause: %q", stored)
	}
	if !strings.Contains(logs.String(), "backup heartbeat ping failed") {
		t.Fatalf("failure was not logged: %s", logs.String())
	}

	// The helper also masks a URL copied verbatim into a non-url.Error.
	plain := redactHeartbeatError(errors.New("heartbeat refused "+raw), raw)
	if strings.Contains(plain.Error(), secret) {
		t.Fatalf("plain error leaks the secret: %v", plain)
	}
	if redactHeartbeatError(nil, raw) != nil {
		t.Fatal("nil error became an error")
	}
}

// A bundle of a readable format can come from a newer Crewship: when its
// manifest lists a migration this binary does not know, a restore refuses
// it, so the label must not say "direct".
func TestRestorableLabel_SchemaNewer(t *testing.T) {
	versions := database.KnownMigrationVersions()
	known := versions[len(versions)-1]
	if got := restorable(backup.FormatVersion, []int{versions[len(versions)-2], known}); got == nil || *got != "direct" {
		t.Fatalf("current schema: %v want direct", got)
	}
	if got := restorable(backup.FormatVersion, []int{known, known + 1}); got == nil || *got != "unsupported" {
		t.Fatalf("newer schema: %v want unsupported", got)
	}
	if got := restorable(backup.MinSupportedFormatVersion, []int{known + 1}); got == nil || *got != "unsupported" {
		t.Fatalf("newer schema on an older format: %v want unsupported", got)
	}
	if got := restorable(backup.FormatVersion, nil); got == nil || *got != "direct" {
		t.Fatalf("unknown schema: %v want direct", got)
	}
	if restorable(0, []int{known + 1}) != nil {
		t.Fatal("unknown format described")
	}
}
