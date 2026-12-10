package backup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func gapIDsDump(present, missing string) *DBDump {
	return &DBDump{Tables: map[string][]map[string]any{"attachments": {
		{"id": "att-present", "owner_type": "issue", "sha256": present, "workspace_id": "ws1", "file_name": "secret-plan.pdf"},
		{"id": "att-missing", "owner_type": "issue", "sha256": missing, "workspace_id": "ws1", "file_name": "payroll.xlsx"},
		{"id": "att-invalid", "owner_type": "issue", "sha256": "not-a-digest", "workspace_id": "ws1", "file_name": "x.txt"},
		{"id": "att-output-chat", "owner_type": "chat", "sha256": missing, "workspace_id": "ws1", "storage_key": "c/a/attachments/ch/id/f"},
	}}}
}

// A workspace backup names the attachment rows whose file it could not
// collect, by id only: the item an operator reads says which uploads to
// look for, and never carries the uploader's file names.
func TestWorkspaceBackupAttachmentGapNamesIDs(t *testing.T) {
	present := strings.Repeat("a", 64)
	missing := strings.Repeat("b", 64)
	root := t.TempDir()
	blob := filepath.Join(root, "attachments", "ws1", present[:2], present)
	if err := os.MkdirAll(filepath.Dir(blob), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, []byte("present"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := NewTarZstWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	res, err := WriteAttachmentBlobsSection(w, root, gapIDsDump(present, missing), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if want := []string{"att-invalid", "att-missing"}; !slices.Equal(res.MissingIDs, want) {
		t.Fatalf("MissingIDs = %v, want %v", res.MissingIDs, want)
	}
	item := attachmentIncomplete(res, "ws1")
	if item == nil || item.Count != 2 || !strings.Contains(item.Detail, "attachment ids: att-invalid, att-missing") {
		t.Fatalf("item = %+v", item)
	}
	for _, name := range []string{"payroll", "secret-plan", "x.txt"} {
		if strings.Contains(item.Detail, name) {
			t.Fatalf("detail leaks a file name: %q", item.Detail)
		}
	}

	// No attachment root: every content-addressed row is named.
	res, err = WriteAttachmentBlobsSection(w, "", gapIDsDump(present, missing), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"att-invalid", "att-missing", "att-present"}; !slices.Equal(res.MissingIDs, want) {
		t.Fatalf("root unset MissingIDs = %v, want %v", res.MissingIDs, want)
	}
}

// The restore side names the restored rows whose file did not land.
func TestWorkspaceRestoreAttachmentGapNamesIDs(t *testing.T) {
	present := strings.Repeat("a", 64)
	missing := strings.Repeat("b", 64)
	st, err := RestoreAttachmentBlobs(context.Background(), t.TempDir(), nil, gapIDsDump(present, missing), false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"att-invalid", "att-missing", "att-present"}; !slices.Equal(st.MissingIDs, want) {
		t.Fatalf("MissingIDs = %v, want %v", st.MissingIDs, want)
	}
	if st.Missing != 3 {
		t.Fatalf("Missing = %d, want 3 (count unchanged)", st.Missing)
	}
	items := st.Incomplete("ws1")
	if len(items) != 1 || !strings.Contains(items[0].Detail, "attachment ids: att-invalid, att-missing, att-present") || strings.Contains(items[0].Detail, "payroll") {
		t.Fatalf("items = %+v", items)
	}
	if got := (AttachmentRestoreStats{}).Incomplete("ws1"); len(got) != 0 {
		t.Fatalf("clean restore reported %+v", got)
	}
}

func TestNamedAttachmentIDsIsBounded(t *testing.T) {
	var ids []string
	for i := 0; i < maxNamedMissingAttachments+5; i++ {
		ids = append(ids, fmt.Sprintf("att-%02d", i))
	}
	got := namedAttachmentIDs(ids)
	if !strings.Contains(got, "(and 5 more)") || strings.Contains(got, fmt.Sprintf("att-%02d", maxNamedMissingAttachments)) {
		t.Fatalf("namedAttachmentIDs = %q", got)
	}
	if namedAttachmentIDs(nil) != "" {
		t.Fatal("no ids rendered text")
	}
}
