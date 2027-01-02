//go:build !clionly

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/database"
)

// The way back from the upgrade stays open after the new version really started
// and ran for a while: nothing it does by itself may count as changed access.
// Once a person removes a member, the same snapshot is refused.
//
// The server names the first instance administrators once, the first time it is
// asked for one. A database that rc.5 never asked gets them from the new version,
// one that was asked before the upgrade has them already.
func TestAcceptance_SnapshotRestoresAfterTheNewVersionRan(t *testing.T) {
	binary := buildCrewshipBinary(t)
	t.Run("rc.5 never named an instance admin", func(t *testing.T) { snapshotAfterRun(t, binary, false) })
	t.Run("rc.5 named the instance admin", func(t *testing.T) { snapshotAfterRun(t, binary, true) })
}

func snapshotAfterRun(t *testing.T, binary string, named bool) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	dbPath := filepath.Join(data, "crewship.db")
	fixtures, err := filepath.Abs(filepath.Join("..", "..", "internal", "backup", "testdata"))
	if err != nil {
		t.Fatal(err)
	}
	bundle, keyPath := filepath.Join(fixtures, "rc5", "instance.tar.zst"), filepath.Join(fixtures, "compat", "TEST-ONLY-age-identity.txt")
	key, err := os.Open(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	identities, err := age.ParseIdentities(key)
	_ = key.Close()
	if err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + root, "NO_COLOR=1"}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(name, "CREWSHIP_") && name != "DATABASE_URL" && name != "NEXTAUTH_SECRET" && !strings.HasPrefix(name, "ENCRYPTION_KEY") && name != "HOME" && name != "NO_COLOR" {
			env = append(env, entry)
		}
	}
	run := func(extra string, args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), binary, args...)
		cmd.Env = append(append([]string{}, env...), extra)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// The files and secrets of the server, then the database exactly as rc.5 left it.
	if out, err := run("", "recover", "--bundle", bundle, "--identity", keyPath, "--data-dir", data); err != nil && !strings.Contains(out, "partial") {
		t.Fatalf("recover: %v\n%s", err, out)
	}
	bundledDatabase(t, bundle, identities, dbPath)
	// How many instance admins a database names, and whether the server is done
	// naming the first ones. It reads a copy, so the file stays as it is.
	admins := func(path string) (n, done int) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		probe := filepath.Join(t.TempDir(), "probe.db")
		putDatabase(t, raw, probe)
		db, err := database.Open("file:" + probe)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM users WHERE instance_role='ADMIN'),(SELECT COUNT(*) FROM app_settings WHERE key='instance.admin_bootstrapped')`).Scan(&n, &done); err != nil {
			t.Fatal(err)
		}
		return n, done
	}
	if n, done := admins(dbPath); n != 0 || done != 0 {
		t.Fatalf("the rc.5 database already names %d instance admins (done %d)", n, done)
	}
	if named {
		db, err := database.Open("file:" + dbPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{`UPDATE users SET instance_role='ADMIN' WHERE email='demo@crewship.ai'`,
			`INSERT INTO app_settings(key,value,updated_at) VALUES('instance.admin_bootstrapped','oldest workspace owners','2026-12-01T00:00:00Z')`} {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	serve := func(use func(owner *upgradePerson, workspace string)) {
		t.Helper()
		var log bytes.Buffer
		server := exec.CommandContext(t.Context(), binary, "start", "--no-docker", "--data-dir", data)
		server.Dir, server.Stdout, server.Stderr = root, &log, &log
		server.Env = append(append([]string{}, env...), "CREWSHIP_HOME="+data, "CREWSHIP_HOST=127.0.0.1", fmt.Sprintf("CREWSHIP_PORT=%d", port), "CREWSHIP_ENV=dev", "CREWSHIP_SKIP_SIDECAR=1")
		if err := server.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = server.Process.Signal(os.Interrupt)
			kill := time.AfterFunc(60*time.Second, func() { _ = server.Process.Kill() })
			_ = server.Wait()
			if !kill.Stop() {
				t.Error("the server did not stop")
			}
			if t.Failed() {
				t.Logf("server log:\n%s", log.Bytes()[max(0, log.Len()-4000):])
			}
		}()
		for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			if resp, err := http.Get(base + "/healthz"); err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("the server did not start")
			}
		}
		jar, _ := cookiejar.New(nil)
		owner := &upgradePerson{t: t, name: "owner", base: base, client: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
		owner.signIn("demo@crewship.ai", "password123")
		_, raw := owner.do(http.MethodGet, "/api/v1/workspaces", nil)
		var workspaces []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(raw), &workspaces); err != nil || len(workspaces) == 0 {
			t.Fatalf("workspaces: %v %s", err, raw)
		}
		use(owner, workspaces[0].ID)
	}
	members := func() (n int) {
		t.Helper()
		db, err := database.Open("file:" + dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_members`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	restore := func(snapshot string) (string, error) {
		return run("DATABASE_URL=file:"+dbPath, "db", "restore-snapshot", snapshot, "--yes", "--composio-key-revoked", "--local")
	}

	serve(func(owner *upgradePerson, workspace string) {
		for _, path := range []string{"/api/v1/journal?limit=50&workspace_id=" + workspace, "/api/v1/inbox?limit=50&workspace_id=" + workspace, "/api/v1/workspaces/" + workspace + "/members",
			"/api/v1/admin/instance/audit"} { // the last one asks for an instance admin
			if status, body := owner.do(http.MethodGet, path, nil); status != http.StatusOK {
				t.Fatalf("GET %s: %d %s", path, status, body)
			}
		}
		// The jobs that run by themselves get their turn.
		time.Sleep(30 * time.Second)
	})
	snapshots, _ := filepath.Glob(dbPath + ".pre-migrate-*.bak")
	if len(snapshots) != 1 {
		t.Fatalf("snapshots of the upgrade: %v", snapshots)
	}
	inSnapshot, _ := admins(snapshots[0])
	if want := map[bool]int{false: 0, true: 1}[named]; inSnapshot != want {
		t.Fatalf("the snapshot names %d instance admins, want %d", inSnapshot, want)
	}
	if n, done := admins(dbPath); n == 0 || done != 1 {
		t.Fatalf("the new version ran without naming an instance admin (%d, done %d), so this test proves nothing", n, done)
	}
	before := members()
	upgraded, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	out, err := restore(snapshots[0])
	t.Logf("restore after an ordinary run:\n%s", out)
	if err != nil {
		t.Errorf("nobody changed any access, but the snapshot is refused: %v", err)
	}
	if n, _ := admins(dbPath); n != inSnapshot {
		t.Errorf("%d instance admins after the restore, the snapshot has %d", n, inSnapshot)
	}

	// The upgraded database again. This time a person removes a member.
	putDatabase(t, upgraded, dbPath)
	const removed = "viewer-baseline@crewship.local"
	serve(func(owner *upgradePerson, workspace string) {
		_, raw := owner.do(http.MethodGet, "/api/v1/workspaces/"+workspace+"/members", nil)
		var list []map[string]any
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			t.Fatalf("members: %v %.300s", err, raw)
		}
		for _, member := range list {
			if one, _ := json.Marshal(member); strings.Contains(string(one), removed) {
				if status, body := owner.do(http.MethodDelete, fmt.Sprintf("/api/v1/workspaces/%s/members/%v", workspace, member["id"]), nil); status >= 300 {
					t.Fatalf("remove: %d %s", status, body)
				}
				return
			}
		}
		t.Fatalf("%s is not a member: %.300s", removed, raw)
	})
	if n := members(); n != before-1 {
		t.Fatalf("%d members after removing one of %d", n, before)
	}
	out, err = restore(snapshots[0])
	t.Logf("restore after removing a member:\n%s", out)
	if err == nil || !strings.Contains(out, "restore stopped") || !strings.Contains(out, removed) {
		t.Errorf("the removed member would be back: %v", err)
	}
	if n := members(); n != before-1 {
		t.Errorf("the refused restore changed the database: %d members, want %d", n, before-1)
	}
}
