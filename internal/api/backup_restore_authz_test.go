package api

// Restore authorization beyond the bundle-to-workspace binding:
//   - replace wipes the workspace and its membership, so it needs the
//     workspace OWNER or an instance administrator, not just ADMIN;
//   - a bundle whose manifest names no workspace cannot be bound to the
//     caller's workspace, so only an instance administrator may restore it.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

const replaceDeniedMsg = "replace requires the workspace OWNER or an instance administrator"

// restoreAuthzRig is covBk2Rig with the one-time instance-admin bootstrap
// already done. Otherwise the first admin lookup would promote the seeded
// user, the OWNER of the only workspace, and every caller would look like
// an instance administrator.
func restoreAuthzRig(t *testing.T) (h *BackupHandler, userID, wsID, dir string) {
	t.Helper()
	h, userID, wsID, dir = covBk2Rig(t)
	mustExec(t, h.db, `INSERT INTO app_settings (key, value) VALUES (?, 'test')`, instanceAdminBootstrapKey)
	return h, userID, wsID, dir
}

func TestRestore_ReplaceRequiresOwner(t *testing.T) {
	h, userID, wsID, dir := restoreAuthzRig(t)
	path := covBk2WriteBundle(t, dir, wsID)

	t.Run("workspace ADMIN replace refused", func(t *testing.T) {
		rr := covRestorePost(t, h, userID, wsID, "ADMIN", `{"path":"`+path+`","replace":true}`)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), replaceDeniedMsg) {
			t.Errorf("refusal should say who may replace; body=%s", rr.Body.String())
		}
	})
	t.Run("workspace ADMIN replace dry run refused", func(t *testing.T) {
		rr := covRestorePost(t, h, userID, wsID, "ADMIN", `{"path":"`+path+`","replace":true,"dry_run":true}`)
		if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), replaceDeniedMsg) {
			t.Fatalf("status = %d, want 403 naming the replace rule; body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("workspace ADMIN plain restore passes the gate", func(t *testing.T) {
		rr := covRestorePost(t, h, userID, wsID, "ADMIN", `{"path":"`+path+`","dry_run":true}`)
		if rr.Code == http.StatusForbidden {
			t.Fatalf("a plain restore by ADMIN was refused; body=%s", rr.Body.String())
		}
	})
	t.Run("OWNER replace passes the gate", func(t *testing.T) {
		rr := covRestorePost(t, h, userID, wsID, "OWNER", `{"path":"`+path+`","replace":true,"dry_run":true}`)
		if rr.Code == http.StatusForbidden || strings.Contains(rr.Body.String(), replaceDeniedMsg) {
			t.Fatalf("OWNER replace was refused; status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("instance admin with ADMIN workspace role passes the gate", func(t *testing.T) {
		if _, err := h.db.Exec(`UPDATE users SET instance_role = 'ADMIN' WHERE id = ?`, userID); err != nil {
			t.Fatalf("promote: %v", err)
		}
		t.Cleanup(func() { _, _ = h.db.Exec(`UPDATE users SET instance_role = NULL WHERE id = ?`, userID) })
		rr := covRestorePost(t, h, userID, wsID, "ADMIN", `{"path":"`+path+`","replace":true,"dry_run":true}`)
		if rr.Code == http.StatusForbidden || strings.Contains(rr.Body.String(), replaceDeniedMsg) {
			t.Fatalf("instance admin replace was refused; status=%d body=%s", rr.Code, rr.Body.String())
		}

		// The same instance admin through a CLI token without the
		// instance:admin scope keeps only the workspace ADMIN role.
		req := httptest.NewRequest("POST", "/api/v1/admin/backups/restore",
			strings.NewReader(`{"path":"`+path+`","replace":true,"dry_run":true}`))
		req = withWorkspaceUser(req, userID, wsID, "ADMIN")
		req = req.WithContext(context.WithValue(req.Context(), ctxTokenScopes, stringSet{"workspace:admin": {}}))
		scoped := httptest.NewRecorder()
		h.Restore(scoped, req)
		if scoped.Code != http.StatusForbidden || !strings.Contains(scoped.Body.String(), replaceDeniedMsg) {
			t.Fatalf("workspace-scoped token of an instance admin: status=%d body=%s, want 403 naming the replace rule", scoped.Code, scoped.Body.String())
		}
	})
}

// writeAnchorlessBundle writes an inspectable bundle whose manifest has no
// Contents.Workspace, as a hand-built or forged upload would.
func writeAnchorlessBundle(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, backup.BundleFileName(backup.ScopeCrew, "anchorless", time.Now().UTC()))
	m := &backup.Manifest{
		FormatVersion:           backup.FormatVersion,
		CrewshipVersionAtBackup: "test-version",
		Scope:                   backup.ScopeCrew,
		ScopeLevel:              backup.ScopeLevelStandard,
		CompatibleTargets:       []backup.Target{backup.TargetSameInstance},
		CreatedAt:               time.Now().UTC(),
		CreatedBy:               backup.Actor{UserID: "u", Email: "e@x", Role: "OWNER"},
		Contents: backup.Contents{
			Crews: []backup.CrewSummary{{ID: "crew-x", Slug: "x", Name: "X"}},
		},
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer f.Close()
	if err := backup.WriteBundle(f, m, bytes.NewReader([]byte("payload")), backup.WriteBundleOptions{NoEncrypt: true}); err != nil {
		t.Fatalf("WriteBundle: %v", err)
	}
	return path
}

func TestAllowRestore_AnchorlessBundleDeniedOnPopulatedInstance(t *testing.T) {
	h, userID, wsID, dir := restoreAuthzRig(t)
	path := writeAnchorlessBundle(t, dir)

	allowed, reason, err := allowRestore(context.Background(), h.db, path, wsID, false)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if allowed {
		t.Fatal("anchorless bundle allowed for a caller who is not an instance admin")
	}
	if !strings.Contains(reason, "instance administrator") {
		t.Errorf("deny reason should say who may restore it; got %q", reason)
	}

	// Same for a files-only resume: the anchor check comes first.
	if allowed, _, err := allowRestore(context.Background(), h.db, path, wsID, true); err != nil || allowed {
		t.Fatalf("files-only anchorless restore: allowed=%v err=%v, want deny", allowed, err)
	}

	adminCtx := context.WithValue(context.Background(), ctxInstanceAdmin, true)
	if allowed, reason, err := allowRestore(adminCtx, h.db, path, wsID, false); err != nil || !allowed {
		t.Fatalf("instance admin: allowed=%v reason=%q err=%v, want allow", allowed, reason, err)
	}

	// Through the handler: a workspace OWNER is refused with 403.
	rr := covRestorePost(t, h, userID, wsID, "OWNER", `{"path":"`+path+`","dry_run":true}`)
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "names no workspace") {
		t.Fatalf("OWNER anchorless restore: status=%d body=%s, want 403 naming the missing anchor", rr.Code, rr.Body.String())
	}
	// An instance admin who is also a member arrives without the router's
	// mark; the handler must still recognise them from the users row.
	if _, err := h.db.Exec(`UPDATE users SET instance_role = 'ADMIN' WHERE id = ?`, userID); err != nil {
		t.Fatalf("promote: %v", err)
	}
	rr = covRestorePost(t, h, userID, wsID, "OWNER", `{"path":"`+path+`","dry_run":true}`)
	if strings.Contains(rr.Body.String(), "names no workspace") {
		t.Fatalf("instance admin anchorless restore refused by the anchor rule; status=%d body=%s", rr.Code, rr.Body.String())
	}
}
