package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// A crew's devcontainer mounts may name only the crew's own volume
// ("<name>-${devcontainerId}") and only at a target the runtime does not
// manage. A bare volume name would attach whichever Docker volume has that
// name: another workspace's, or a Compose install's database. Same rule on
// create and update.
func TestCrewMounts_OnlyCrewVolumesAccepted(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	refused := []string{
		`{"source":"docker_crewship-db","target":"/x","type":"volume"}`,
		`{"source":"docker_crewship-data","target":"/x","type":"volume"}`,
		`{"source":"sec2-shared","target":"/mnt/sec2","type":"volume"}`,
		`{"source":"data-${devcontainerId}","target":"/secrets","type":"volume"}`,
		`{"source":"data-${devcontainerId}","target":"/usr/local/bin","type":"volume"}`,
		`{"source":"data-${devcontainerId}","target":"/workspace","type":"volume"}`,
	}
	for i, m := range refused {
		rr := covCCPost(h, userID, wsID, map[string]any{
			"name": "Mount Crew", "slug": "mount-refused-" + string(rune('a'+i)),
			"devcontainer_config": `{"image":"debian:bookworm-slim","mounts":[` + m + `]}`,
		})
		if rr.Code != http.StatusBadRequest || !strings.Contains(strings.ToLower(rr.Body.String()), "mount") {
			t.Fatalf("create with %s: %d %s, want 400 with a mount error", m, rr.Code, rr.Body.String())
		}
	}

	rr := covCCPost(h, userID, wsID, map[string]any{
		"name": "Mount Crew", "slug": "mount-own",
		"devcontainer_config": `{"image":"debian:bookworm-slim","mounts":[{"source":"data-${devcontainerId}","target":"/mnt/data","type":"volume"}]}`,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create with the crew's own volume: %d %s", rr.Code, rr.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}

	for _, m := range refused[:3] {
		body, _ := json.Marshal(map[string]string{"devcontainer_config": `{"image":"debian:bookworm-slim","mounts":[` + m + `]}`})
		req := httptest.NewRequest("PATCH", "/api/v1/crews/"+created.ID, bytes.NewReader(body))
		req.SetPathValue("crewId", created.ID)
		req = withWorkspaceUser(req, userID, wsID, "OWNER")
		pr := httptest.NewRecorder()
		h.Update(pr, req)
		if pr.Code != http.StatusBadRequest {
			t.Fatalf("update with %s: %d %s, want 400", m, pr.Code, pr.Body.String())
		}
	}
}

// Routine script steps and `crew start` build the container from
// buildCrewRuntimeConfig, not from the chat resolver. The mounts and privilege
// controls in devcontainer_config must reach that config too, expanded for
// the crew, so every start path creates the same container and the provider
// checks the same mounts.
func TestBuildCrewRuntimeConfig_IncludesConfigMounts(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	crewID := seedCrewRow(t, db, "crew-mounts", wsID, "Mounts", "mounts")
	cfgJSON := `{"image":"debian:bookworm-slim","capAdd":["NET_BIND_SERVICE"],"mounts":[{"source":"data-${devcontainerId}","target":"/mnt/data","type":"volume"},{"source":"legacy-shared","target":"/mnt/legacy","type":"volume"}]}`
	if _, err := db.Exec(`UPDATE crews SET devcontainer_config = ? WHERE id = ?`, cfgJSON, crewID); err != nil {
		t.Fatalf("set devcontainer_config: %v", err)
	}

	cfg, err := buildCrewRuntimeConfig(context.Background(), db, crewID, wsID)
	if err != nil {
		t.Fatalf("buildCrewRuntimeConfig: %v", err)
	}
	got := map[string]string{}
	for _, m := range cfg.ExtraMounts {
		got[m.Target] = m.Source
	}
	if want := devcontainer.ExpandVars("data-${devcontainerId}", crewID); got["/mnt/data"] != want {
		t.Errorf("crew volume = %q, want %q (all mounts: %v)", got["/mnt/data"], want, cfg.ExtraMounts)
	}
	// A bare volume stored before the rule is carried to the provider, which
	// refuses it with a reason, rather than dropped here without one.
	if got["/mnt/legacy"] != "legacy-shared" {
		t.Errorf("legacy mount = %q, want it carried for the runtime check", got["/mnt/legacy"])
	}
	if len(cfg.CapAdd) != 1 || cfg.CapAdd[0] != "NET_BIND_SERVICE" {
		t.Errorf("capAdd = %v, want [NET_BIND_SERVICE]", cfg.CapAdd)
	}
}

// Read-only is carried from the request through the stored config into the
// container config every start path uses. A type that contradicts the source
// and a target over /tmp are refused at save.
func TestCrewMounts_ReadOnlyEndToEndAndTypeAndTmp(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	for i, m := range []string{
		`{"source":"data-${devcontainerId}","target":"/mnt/data","type":"bind"}`,
		`{"source":"data-${devcontainerId}","target":"/tmp","type":"volume"}`,
	} {
		rr := covCCPost(h, userID, wsID, map[string]any{
			"name": "Mount Crew", "slug": "mount-review-" + string(rune('a'+i)),
			"devcontainer_config": `{"image":"debian:bookworm-slim","mounts":[` + m + `]}`,
		})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("create with %s: %d %s, want 400", m, rr.Code, rr.Body.String())
		}
	}

	rr := covCCPost(h, userID, wsID, map[string]any{
		"name": "Mount Crew", "slug": "mount-ro",
		"devcontainer_config": `{"image":"debian:bookworm-slim","mounts":[{"source":"data-${devcontainerId}","target":"/mnt/data","type":"volume","readonly":true}]}`,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := h.db.QueryRow(`SELECT devcontainer_config FROM crews WHERE id = ?`, created.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, `"readonly":true`) {
		t.Fatalf("stored config lost readonly: %s", stored)
	}
	cfg, err := buildCrewRuntimeConfig(context.Background(), h.db, created.ID, wsID)
	if err != nil {
		t.Fatalf("buildCrewRuntimeConfig: %v", err)
	}
	if len(cfg.ExtraMounts) != 1 || !cfg.ExtraMounts[0].ReadOnly || !cfg.ExtraMounts[0].Configured || cfg.MountsUnknown {
		t.Fatalf("runtime mounts = %+v unknown=%v, want one read-only configured mount", cfg.ExtraMounts, cfg.MountsUnknown)
	}
}
