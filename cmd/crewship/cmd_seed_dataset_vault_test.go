package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetCredentials(t *testing.T) {
	for _, key := range []string{"GOOGLE_EMAIL", "GOOGLE_PASSWORD", "GITHUB_TOKEN", "GOOGLE_OAUTH_ACCESS_TOKEN", "GOOGLE_OAUTH_CLIENT_ID", "GOOGLE_OAUTH_CLIENT_SECRET", "LINEAR_OAUTH_ACCESS_TOKEN", "LINEAR_OAUTH_CLIENT_ID", "LINEAR_OAUTH_CLIENT_SECRET"} {
		t.Setenv("SEED_"+key, "")
	}
	t.Setenv("SEED_GOOGLE_EMAIL", "account@example.test")
	rows, err := seedDatasetVault(nil, "actor", t.TempDir())
	if err != nil || len(rows) != 4 {
		t.Fatal("partial input should not contact the server")
	}
	for _, r := range rows {
		if r.Status != "SKIP" {
			t.Fatalf("unexpected row %s", r.Step)
		}
	}
	var entry, binding map[string]any
	var routine map[string]any
	reads := 0
	updates := 0
	reject := false
	const secret = "fake-vault-test-value"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/workspaces":
			_ = enc.Encode([]map[string]string{{"id": "workspace", "slug": "workspace"}})
		case "GET /api/v1/crews":
			_ = enc.Encode([]map[string]string{{"id": "crew", "slug": "ops"}, {"id": "eng", "slug": "engineering"}})
		case "GET /api/v1/credentials":
			list := []map[string]any{}
			if entry != nil {
				list = append(list, entry)
			}
			_ = enc.Encode(list)
		case "POST /api/v1/credentials":
			if reject {
				http.Error(w, secret, 400)
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&entry); err != nil {
				t.Error(err)
				return
			}
			entry["id"] = "entry"
			entry["created_by_actor_id"] = "actor"
			entry["created_by_actor_type"] = "user"
			entry["status"] = "ACTIVE"
			if entry["type"] == "OAUTH2" && entry["value"] == "" {
				entry["status"] = "PENDING"
			}
			delete(entry, "value")
			_ = enc.Encode(entry)
		case "GET /api/v1/credentials/entry":
			_ = enc.Encode(entry)
		case "PATCH /api/v1/credentials/entry":
			updates++
			w.WriteHeader(204)
		case "GET /api/v1/credentials/bindings":
			items := []map[string]any{}
			if binding != nil {
				items = append(items, binding)
			}
			_ = enc.Encode(map[string]any{"bindings": items})
		case "POST /api/v1/credentials/bindings":
			if err := json.NewDecoder(r.Body).Decode(&binding); err != nil {
				t.Error(err)
				return
			}
			binding["id"] = "binding"
			w.WriteHeader(201)
		case "POST /api/v1/workspaces/workspace/pipelines/save":
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				t.Error("invalid routine")
				return
			}
			status := "proposed"
			if body["skip_governance_gate"] == true {
				status = "active"
			}
			routine = map[string]any{"id": "pipeline", "status": status, "definition_hash": strings.Repeat("a", 64), "author_crew_id": body["author_crew_id"], "definition": body["definition"]}
			w.WriteHeader(201)
		case "GET /api/v1/workspaces/workspace/pipelines/demo-read-google-workspace":
			if routine == nil {
				w.WriteHeader(404)
				return
			}
			_ = enc.Encode(routine)
		case "POST /api/v1/workspaces/workspace/pipelines/demo-read-google-workspace/run":
			reads++
			if reject {
				http.Error(w, secret, 403)
				return
			}
			_ = enc.Encode(map[string]string{"pipeline_id": "pipeline", "status": "COMPLETED", "run_id": "run", "output": "drive#fileList"})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer api.Close()
	client := cli.NewClient(api.URL, "token", "workspace")
	dir := t.TempDir()
	t.Setenv("SEED_GOOGLE_PASSWORD", secret)
	reject = true
	rows, err = seedDatasetVault(client, "actor", dir)
	if err == nil || strings.Contains(err.Error(), secret) || rows[0].Status != "FAILED" {
		t.Fatal("creation rejection was not masked")
	}
	reject = false
	for i, want := range []string{"CREATED", "EXISTING", "CREATED"} {
		if i == 2 {
			t.Setenv("SEED_GOOGLE_PASSWORD", secret+"-new")
		}
		rows, err = seedDatasetVault(client, "actor", dir)
		if err != nil || rows[0].Status != want {
			t.Fatalf("run %d status %s err %v", i, rows[0].Status, err)
		}
	}
	if updates != 1 {
		t.Fatal("credential should rotate once")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "vault-google-account.json"))
	if err != nil || strings.Contains(string(raw), secret) {
		t.Fatal("sensitive value in receipt")
	}
	entry["created_by_actor_id"] = "another-owner"
	t.Setenv("SEED_GOOGLE_PASSWORD", "newer-test-value")
	rows, err = seedDatasetVault(client, "actor", dir)
	if err == nil || rows[0].Status != "FAILED" || updates != 1 {
		t.Fatal("foreign entry was accepted or modified")
	}
	t.Run("web consent and provider read", func(t *testing.T) {
		entry, binding = nil, nil
		t.Setenv("SEED_GOOGLE_PASSWORD", "")
		t.Setenv("SEED_GOOGLE_OAUTH_CLIENT_ID", "test-client")
		t.Setenv("SEED_GOOGLE_OAUTH_CLIENT_SECRET", "test-secret")
		receipts := t.TempDir()
		rows, err := seedDatasetVault(client, "actor", receipts)
		if err != nil || rows[2].Status != "PREREQ" || reads != 0 {
			t.Fatalf("pending: %v %v", rows[2], err)
		}
		entry["status"] = "ACTIVE"
		rows, err = seedDatasetVault(client, "actor", receipts)
		if err != nil || rows[2].Status != "EXISTING" || reads != 1 {
			t.Fatalf("active: %v %v", rows[2], err)
		}
		reject = true
		rows, err = seedDatasetVault(client, "actor", receipts)
		if err == nil || rows[2].Status != "FAILED" || strings.Contains(err.Error(), secret) {
			t.Fatal("rejected provider read must fail without exposing response")
		}
	})

}
