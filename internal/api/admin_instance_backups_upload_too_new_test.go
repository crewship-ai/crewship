package api

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/klauspost/compress/zstd"
)

// futureFormatArchive is an outer archive whose manifest declares a format
// this server does not read yet, with a version string that must not be
// echoed back.
func futureFormatArchive(t *testing.T) []byte {
	t.Helper()
	manifest, err := json.Marshal(map[string]any{
		"format_version":             backup.FormatVersion + 1,
		"scope":                      "fleet",
		"crewship_version_at_backup": "<script>9.9.9</script>",
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	encoder, err := zstd.NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	writer := tar.NewWriter(encoder)
	if err = writer.WriteHeader(&tar.Header{Name: "MANIFEST.json", Mode: 0o600, Size: int64(len(manifest)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Write(manifest); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err = encoder.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// A backup from a newer Crewship is not a broken archive: the upload answer
// names the bundle's format, the formats this server reads and the fix,
// instead of the generic "not a supported encrypted backup archive".
func TestInstanceBackupUploadReportsTooNewFormat(t *testing.T) {
	f := newInstanceFixture(t)
	f.r.instanceBackups.SetRecovery(InstanceRecoveryConfig{OutputDir: t.TempDir()})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/instance/backups/bundles/upload", bytes.NewReader(futureFormatArchive(t)))
	req.Header.Set("Authorization", "Bearer "+f.boss)
	req.Header.Set("Content-Type", "application/octet-stream")
	response := httptest.NewRecorder()
	f.r.ServeHTTP(response, req)
	wantCode(t, response, http.StatusUnprocessableEntity, "too-new upload")
	var body map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	msg := body["error"]
	for _, want := range []string{fmt.Sprintf("format v%d", backup.FormatVersion+1), fmt.Sprintf("v%d to v%d", backup.MinSupportedFormatVersion, backup.FormatVersion), "Upgrade Crewship"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q does not contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "not a supported") || strings.Contains(msg, "9.9.9") {
		t.Fatalf("message %q is the generic one or echoes the uploaded version", msg)
	}
}

func TestUploadTooNewMessageWithoutVersion(t *testing.T) {
	msg := uploadTooNewMessage(fmt.Errorf("wrapped: %w", backup.ErrFormatTooNew))
	if !strings.Contains(msg, "Upgrade Crewship") || !strings.Contains(msg, "newer Crewship") {
		t.Fatalf("message %q", msg)
	}
}
