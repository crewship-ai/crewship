package main

// `crewship admin attachments migrate-chat` through the built binary against
// the real router: the dry run is the default, --apply asks for a real run,
// and the route is the administrators'.

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// startAttachmentMigrateServer: one workspace with an OWNER and a MEMBER, each
// with a CLI token, on the real router with an attachment storage root.
func startAttachmentMigrateServer(t *testing.T) (ownerCfg, memberCfg string) {
	t.Helper()
	const ws = "cattmigws0000000000001a"
	db := testutil.MigratedDB(t).DB
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, slug) VALUES ('` + ws + `', 'Attachments', 'attmig-ws')`,
		`INSERT INTO users (id, email, full_name) VALUES ('am-owner', 'owner@am-ex.com', 'Owner'), ('am-member', 'member@am-ex.com', 'Member')`,
		`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('amm-owner', '` + ws + `', 'am-owner', 'OWNER'), ('amm-member', '` + ws + `', 'am-member', 'MEMBER')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	const ownerToken = "crewship_cli_amowner000000000000000000000"
	const memberToken = "crewship_cli_ammember00000000000000000000"
	for id, tok := range map[string]string{"am-owner": ownerToken, "am-member": memberToken} {
		if _, err := db.Exec(`INSERT INTO cli_tokens (id, user_id, name, token_hash, created_at) VALUES (?, ?, 't', ?, datetime('now'))`,
			"clt-"+id, id, sha256HexToken(tok)); err != nil {
			t.Fatalf("seed token: %v", err)
		}
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	router, err := api.NewRouter(db, "this-is-a-32-char-test-secret-pad", logger, api.WithStoragePath(t.TempDir()))
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	cfg := func(name, token string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte("server: "+srv.URL+"\nworkspace: "+ws+"\ntoken: "+token+"\nformat: table\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return cfg("owner.yaml", ownerToken), cfg("member.yaml", memberToken)
}

func TestAcceptance_AdminAttachmentsMigrateChat(t *testing.T) {
	ownerCfg, memberCfg := startAttachmentMigrateServer(t)

	out, err := runMemorySyncCLI(t, ownerCfg, "admin", "attachments", "migrate-chat", "-f", "json")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	var res chatBlobMigrationResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("json output is not the server report: %v\n%s", err, out)
	}
	if !res.DryRun || res.Examined != 0 || res.Remaining != 0 {
		t.Fatalf("default run must be a dry run over nothing: %+v", res)
	}

	out, err = runMemorySyncCLI(t, ownerCfg, "admin", "attachments", "migrate-chat", "--apply", "--limit", "5", "-f", "json")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	res = chatBlobMigrationResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.DryRun {
		t.Fatalf("--apply must be a real run: %+v %v\n%s", res, err, out)
	}

	out, err = runMemorySyncCLI(t, ownerCfg, "admin", "attachments", "migrate-chat")
	if err != nil || !strings.Contains(out, "Dry run") {
		t.Fatalf("table: %v\n%s", err, out)
	}

	if out, err = runMemorySyncCLI(t, memberCfg, "admin", "attachments", "migrate-chat"); err == nil {
		t.Fatalf("a MEMBER ran the migration:\n%s", out)
	}
	if _, err = runMemorySyncCLI(t, ownerCfg, "admin", "attachments", "migrate-chat", "--limit", "0"); err == nil {
		t.Fatalf("limit 0 accepted")
	}
}
