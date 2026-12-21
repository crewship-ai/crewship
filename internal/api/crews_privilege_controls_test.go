package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// crews_privilege_controls_test.go covers server-side enforcement of the
// structured container-privilege controls (#1380). The Security-tab UI writes
// top-level devcontainer.json keys — privileged / capAdd / mounts — that the
// save path MUST validate rather than store-and-discard:
//
//   - privileged:true is refused unless the workspace opted in via
//     allow_privileged_credentials (403).
//   - capAdd entries outside the feature-path allowlist (NET_BIND_SERVICE) are
//     rejected (400).
//   - mount sources outside internal/devcontainer/mount_validate.go's allowlist
//     are rejected (400).
//
// These are the red-first tests: on the pre-fix head the save path validated
// only size + JSON syntax, so every privileged/cap/mount body was accepted (201).

func enablePrivilegedWorkspace(t *testing.T, h *CrewHandler, wsID string) {
	t.Helper()
	if _, err := h.db.Exec(
		`UPDATE workspaces SET allow_privileged_credentials = 1 WHERE id = ?`, wsID); err != nil {
		t.Fatalf("enable allow_privileged_credentials: %v", err)
	}
}

func TestCreateCrew_PrivilegedWithoutFlag_Forbidden(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	rr := covCCPost(h, userID, wsID, map[string]any{
		"name": "Priv Crew", "slug": "priv-noflag",
		"devcontainer_config": `{"image":"debian:bookworm-slim","privileged":true}`,
	})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
	}
}

func TestCreateCrew_PrivilegedWithFlag_Allowed(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	enablePrivilegedWorkspace(t, h, wsID)
	rr := covCCPost(h, userID, wsID, map[string]any{
		"name": "Priv Crew", "slug": "priv-flag",
		"devcontainer_config": `{"image":"debian:bookworm-slim","privileged":true}`,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
}

func TestCreateCrew_DisallowedCap_Rejected(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	rr := covCCPost(h, userID, wsID, map[string]any{
		"name": "Cap Crew", "slug": "cap-bad",
		"devcontainer_config": `{"image":"debian:bookworm-slim","capAdd":["SYS_ADMIN"]}`,
	})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(strings.ToLower(rr.Body.String()), "capab") {
		t.Errorf("body = %s, want capability error", rr.Body.String())
	}
}

func TestCreateCrew_AllowedCap_Accepted(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	rr := covCCPost(h, userID, wsID, map[string]any{
		"name": "Cap Crew", "slug": "cap-ok",
		"devcontainer_config": `{"image":"debian:bookworm-slim","capAdd":["NET_BIND_SERVICE"]}`,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
}

func TestCreateCrew_DisallowedMount_Rejected(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	rr := covCCPost(h, userID, wsID, map[string]any{
		"name": "Mount Crew", "slug": "mount-bad",
		"devcontainer_config": `{"image":"debian:bookworm-slim","mounts":[{"source":"/var/run/docker.sock","target":"/var/run/docker.sock","type":"bind"}]}`,
	})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(strings.ToLower(rr.Body.String()), "mount") {
		t.Errorf("body = %s, want mount error", rr.Body.String())
	}
}

func TestUpdateCrew_PrivilegedWithoutFlag_Forbidden(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	// Seed a plain crew first.
	rr := covCCPost(h, userID, wsID, map[string]any{"name": "Upd Crew", "slug": "upd-priv"})
	if rr.Code != http.StatusCreated {
		t.Fatalf("seed create status = %d; body=%s", rr.Code, rr.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}

	req := httptest.NewRequest("PATCH", "/api/v1/crews/"+created.ID,
		bytes.NewBufferString(`{"devcontainer_config":"{\"image\":\"debian:bookworm-slim\",\"privileged\":true}"}`))
	req.SetPathValue("crewId", created.ID)
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	pr := httptest.NewRecorder()
	h.Update(pr, req)
	if pr.Code != http.StatusForbidden {
		t.Fatalf("update status = %d, want 403; body=%s", pr.Code, pr.Body.String())
	}
}

// Security review 5, finding 5 / review 6, finding 6: a crew's containerEnv
// may not set a loader variable glibc acts on by its presence: in the env(1)
// wrapping every privileged exec it would stop the command from running, and
// no exec Env can unset it. Every other loader variable (LD_PRELOAD,
// LD_LIBRARY_PATH, LD_AUDIT, GCONV_PATH, RES_OPTIONS, …) is neutralised for
// privileged steps and stays allowed. Same rule on create and update.
func TestCrewContainerEnv_LoaderVariablesRefused(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	for _, name := range []string{"LD_TRACE_LOADED_OBJECTS", "LD_SHOW_AUXV", "LD_DYNAMIC_WEAK", "LD_TRACE_PRELINKING"} {
		cfg := `{"image":"debian:bookworm-slim","containerEnv":{"APP_MODE":"x","` + name + `":"/workspace/x"}}`
		rr := covCCPost(h, userID, wsID, map[string]any{"name": "Env Crew", "slug": "env-" + strings.ToLower(strings.ReplaceAll(name, "_", "-")), "devcontainer_config": cfg})
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), name) {
			t.Fatalf("create with %s: %d %s, want 400 naming it", name, rr.Code, rr.Body.String())
		}
	}
	rr := covCCPost(h, userID, wsID, map[string]any{"name": "Env Crew", "slug": "env-ok",
		"devcontainer_config": `{"image":"debian:bookworm-slim","containerEnv":{"APP_MODE":"x","LANGUAGE":"en","LD_LIBRARY_PATH":"/opt/oracle/instantclient","LD_PRELOAD":"/usr/lib/libjemalloc.so.2","RES_OPTIONS":"ndots:2","LOCALDOMAIN":"corp","MALLOC_ARENA_MAX":"2"}}`})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create with a plain containerEnv: %d %s", rr.Code, rr.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"devcontainer_config": `{"image":"debian:bookworm-slim","containerEnv":{"LD_AUDIT":"/workspace/a.so","LD_SHOW_AUXV":"1"}}`})
	req := httptest.NewRequest("PATCH", "/api/v1/crews/"+created.ID, bytes.NewReader(body))
	req.SetPathValue("crewId", created.ID)
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	pr := httptest.NewRecorder()
	h.Update(pr, req)
	if pr.Code != http.StatusBadRequest || !strings.Contains(pr.Body.String(), "LD_SHOW_AUXV") || strings.Contains(pr.Body.String(), "LD_AUDIT") {
		t.Fatalf("update with LD_SHOW_AUXV: %d %s, want 400 naming it and not LD_AUDIT", pr.Code, pr.Body.String())
	}
}

// The server setting (CREWSHIP_ALLOW_PRIVILEGED_CREWS) is a ceiling above the
// workspace flag: with it off, privileged is refused even in a workspace an
// instance administrator allowed, and the answer names the setting.
func TestCreateCrew_PrivilegedServerSettingOff_Forbidden(t *testing.T) {
	devcontainer.SetPrivilegedCrewsAllowed(false)
	t.Cleanup(func() { devcontainer.SetPrivilegedCrewsAllowed(true) })
	h, userID, wsID := covCCHandler(t)
	enablePrivilegedWorkspace(t, h, wsID)
	rr := covCCPost(h, userID, wsID, map[string]any{
		"name": "Priv Crew", "slug": "priv-server-off",
		"devcontainer_config": `{"image":"debian:bookworm-slim","privileged":true}`,
	})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), devcontainer.PrivilegedCrewsEnv) {
		t.Errorf("body must name the server setting: %s", rr.Body.String())
	}
}

func escalationCreate(h *CrewHandler, userID, wsID, role, slug, cfg string) *httptest.ResponseRecorder {
	body := map[string]any{"name": "Esc " + slug, "slug": slug}
	if cfg != "" {
		body["devcontainer_config"] = cfg
	}
	req := withWorkspaceUser(httptest.NewRequest("POST", "/api/v1/crews", jsonBody(body)), userID, wsID, role)
	rr := httptest.NewRecorder()
	h.Create(rr, req)
	return rr
}

func escalationPatch(h *CrewHandler, userID, wsID, role, crewID, cfg string) *httptest.ResponseRecorder {
	encoded, _ := json.Marshal(map[string]string{"devcontainer_config": cfg})
	req := httptest.NewRequest("PATCH", "/api/v1/crews/"+crewID, bytes.NewBuffer(encoded))
	req.SetPathValue("crewId", crewID)
	req = withWorkspaceUser(req, userID, wsID, role)
	rr := httptest.NewRecorder()
	h.Update(rr, req)
	return rr
}

// Privileged mode, added capabilities and mounts reach beyond the crew, so
// adding or changing them is reserved to the workspace OWNER (and instance
// administrators). An ADMIN, or a member with a crew Manage grant, can keep
// them unchanged or remove them.
func TestCrewEscalation_OnlyOwnerAddsOrChanges(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	enablePrivilegedWorkspace(t, h, wsID)
	// The seeded owner is the instance administrator; the workspace ADMIN is
	// a second user without instance authority.
	if _, err := h.db.Exec(`UPDATE users SET instance_role = 'ADMIN' WHERE id = ?`, userID); err != nil {
		t.Fatalf("mark instance admin: %v", err)
	}
	adminID := seedSecondUser(t, h.db, "ws-admin", wsID)
	if _, err := h.db.Exec(`UPDATE workspace_members SET role = 'ADMIN' WHERE user_id = ? AND workspace_id = ?`, adminID, wsID); err != nil {
		t.Fatalf("promote workspace admin: %v", err)
	}
	const withCap = `{"image":"debian:bookworm-slim","capAdd":["NET_BIND_SERVICE"]}`
	const withCapAndEnv = `{"image":"debian:bookworm-slim","capAdd":["NET_BIND_SERVICE"],"containerEnv":{"APP_MODE":"x"}}`
	const withMount = `{"image":"debian:bookworm-slim","capAdd":["NET_BIND_SERVICE"],"mounts":[{"source":"/dev/fuse","target":"/dev/fuse"}]}`
	const privileged = `{"image":"debian:bookworm-slim","privileged":true}`
	const plain = `{"image":"debian:bookworm-slim"}`

	for _, cfg := range []string{withCap, privileged, `{"image":"debian:bookworm-slim","mounts":[{"source":"/dev/fuse","target":"/dev/fuse"}]}`} {
		if rr := escalationCreate(h, adminID, wsID, "ADMIN", "esc-admin-refused", cfg); rr.Code != http.StatusForbidden {
			t.Fatalf("ADMIN create with %s: status = %d, want 403; body=%s", cfg, rr.Code, rr.Body.String())
		}
	}
	if rr := escalationCreate(h, adminID, wsID, "ADMIN", "esc-admin-plain", plain); rr.Code != http.StatusCreated {
		t.Fatalf("ADMIN create without escalation: status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}

	rr := escalationCreate(h, userID, wsID, "OWNER", "esc-owner", withCap)
	if rr.Code != http.StatusCreated {
		t.Fatalf("OWNER create with capAdd: status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	if pr := escalationPatch(h, adminID, wsID, "ADMIN", created.ID, withCapAndEnv); pr.Code != http.StatusOK {
		t.Fatalf("ADMIN edit keeping capAdd unchanged: status = %d, want 200; body=%s", pr.Code, pr.Body.String())
	}
	if pr := escalationPatch(h, adminID, wsID, "ADMIN", created.ID, withMount); pr.Code != http.StatusForbidden {
		t.Fatalf("ADMIN adding a mount: status = %d, want 403; body=%s", pr.Code, pr.Body.String())
	}
	if pr := escalationPatch(h, adminID, wsID, "ADMIN", created.ID, privileged); pr.Code != http.StatusForbidden {
		t.Fatalf("ADMIN making the crew privileged: status = %d, want 403; body=%s", pr.Code, pr.Body.String())
	}
	if pr := escalationPatch(h, adminID, wsID, "ADMIN", created.ID, plain); pr.Code != http.StatusOK {
		t.Fatalf("ADMIN removing capAdd: status = %d, want 200; body=%s", pr.Code, pr.Body.String())
	}
	if pr := escalationPatch(h, userID, wsID, "OWNER", created.ID, privileged); pr.Code != http.StatusOK {
		t.Fatalf("OWNER making the crew privileged: status = %d, want 200; body=%s", pr.Code, pr.Body.String())
	}
}

// "Unchanged" is judged on the normalized facts: a different capability
// spelling or mount order is not an escalation.
func TestCrewEscalation_EquivalentFormsAreUnchanged(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	if _, err := h.db.Exec(`UPDATE users SET instance_role = 'ADMIN' WHERE id = ?`, userID); err != nil {
		t.Fatalf("mark instance admin: %v", err)
	}
	adminID := seedSecondUser(t, h.db, "ws-admin", wsID)
	if _, err := h.db.Exec(`UPDATE workspace_members SET role = 'ADMIN' WHERE user_id = ? AND workspace_id = ?`, adminID, wsID); err != nil {
		t.Fatalf("promote workspace admin: %v", err)
	}
	const original = `{"image":"debian:bookworm-slim","capAdd":["NET_BIND_SERVICE"],"mounts":[{"source":"/dev/fuse","target":"/dev/fuse"},{"source":"cache-${devcontainerId}","target":"/mnt/cache","type":"volume"}]}`
	const reordered = `{"image":"debian:bookworm-slim","capAdd":["cap_net_bind_service"],"mounts":[{"source":"cache-${devcontainerId}","target":"/mnt/cache","type":"volume"},{"source":"/dev/fuse","target":"/dev/fuse"}]}`
	rr := escalationCreate(h, userID, wsID, "OWNER", "esc-equiv", original)
	if rr.Code != http.StatusCreated {
		t.Fatalf("OWNER create: status = %d; body=%s", rr.Code, rr.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if pr := escalationPatch(h, adminID, wsID, "ADMIN", created.ID, reordered); pr.Code != http.StatusOK {
		t.Fatalf("ADMIN saving an equivalent form: status = %d, want 200; body=%s", pr.Code, pr.Body.String())
	}
}
