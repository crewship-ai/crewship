package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A restore that supplies no key must not read a bundle that only claims to
// be unencrypted: no release writes one, and the manifest that says so is
// protected by nothing. The legacy form needs the explicit opt-in.
func TestBackup_Restore_PlaintextBundleWithoutKeyNeedsOptIn(t *testing.T) {
	h, userID, wsID, bundlePath := restoreRig(t)

	for _, dry := range []bool{true, false} {
		rr := postRestore(t, h, userID, wsID, map[string]any{
			"path":                   bundlePath,
			"dry_run":                dry,
			"allow_plaintext_legacy": false,
		})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("dry_run=%v: status %d, want 400; body %s", dry, rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "allow_plaintext_legacy") || !strings.Contains(rr.Body.String(), "Nothing was restored") {
			t.Fatalf("dry_run=%v: refusal should say nothing was restored and name the opt-in; got %s", dry, rr.Body.String())
		}
	}
	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action LIKE 'backup.restore%'`).Scan(&n); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if n != 0 {
		t.Fatalf("a refused restore wrote %d restore audit row(s)", n)
	}

	rr := postRestore(t, h, userID, wsID, map[string]any{"path": bundlePath, "dry_run": true, "as_workspace": "acme-optin"})
	if rr.Code != http.StatusOK {
		t.Fatalf("opted-in dry run: status %d body %s", rr.Code, rr.Body.String())
	}
}

// The restore response and its audit row carry what the restore created,
// kept revoked, rebuilds and re-applied — on every response, as zero values
// or arrays when there is nothing to report.
func TestBackup_Restore_ReportsIdentityAndRepairFields(t *testing.T) {
	h, userID, wsID, bundlePath := restoreRig(t)

	rr := postRestore(t, h, userID, wsID, map[string]any{
		"path":         bundlePath,
		"as_workspace": "acme-surface",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("rewrite restore: status %d body %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, key := range []string{"users_created", "instance_roles_dropped", "revoked_rows_kept", "environment_rebuilds", "migration_replays"} {
		if _, ok := resp[key]; !ok {
			t.Errorf("response omits %s", key)
		}
	}
	for _, key := range []string{"users_created", "instance_roles_dropped"} {
		if _, ok := resp[key].(float64); !ok {
			t.Errorf("%s = %#v, want a number", key, resp[key])
		}
	}
	for _, key := range []string{"environment_rebuilds", "migration_replays"} {
		if _, ok := resp[key].([]any); !ok {
			t.Errorf("%s = %#v, want an array, never null", key, resp[key])
		}
	}

	var raw string
	if err := h.db.QueryRow(`SELECT metadata FROM audit_logs WHERE action = 'backup.restore' ORDER BY created_at DESC LIMIT 1`).Scan(&raw); err != nil {
		t.Fatalf("read restore audit row: %v", err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatalf("decode audit metadata %q: %v", raw, err)
	}
	for _, key := range []string{"users_created", "instance_roles_dropped", "revoked_rows_kept", "environment_rebuilds", "migration_replays", "allow_plaintext_legacy"} {
		if _, ok := meta[key]; !ok {
			t.Errorf("restore audit row omits %s: %s", key, raw)
		}
	}
	if meta["allow_plaintext_legacy"] != true {
		t.Errorf("audit row should record the plaintext opt-in; got %v", meta["allow_plaintext_legacy"])
	}
}
