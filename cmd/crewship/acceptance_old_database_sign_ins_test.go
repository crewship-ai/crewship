//go:build !clionly

package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/backupplan"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// bundledDatabase writes the database of an instance bundle as it was backed up,
// before a recovery migrates it.
func bundledDatabase(t *testing.T, bundle string, identities []age.Identity, to string) {
	t.Helper()
	file, err := os.Open(bundle)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	_, sealed, err := backup.ReadBundle(file)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := backup.DecryptStream(sealed, identities...)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := backup.NewTarZstReader(plain)
	if err != nil {
		t.Fatal(err)
	}
	defer payload.Close()
	for {
		entry, err := payload.Next()
		if err != nil {
			t.Fatalf("the bundle has no database: %v", err)
		}
		if entry.Name != "instance/db.sqlite" {
			continue
		}
		raw, err := io.ReadAll(payload)
		if err != nil {
			t.Fatal(err)
		}
		putDatabase(t, raw, to)
		return
	}
}

// putDatabase puts a database file in place by hand, as a copy of a backup would.
func putDatabase(t *testing.T, raw []byte, path string) {
	t.Helper()
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Log counts only. Neither server logs nor CLI responses are safe to dump
// from a test that signs in and handles a recovery bundle.
func logRC5BackupActivity(t *testing.T, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(1000)")
	if err != nil {
		t.Log("backup diagnostics unavailable")
		return
	}
	defer db.Close()
	var running, queued, deferred, copying, done int
	err = db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM pipeline_runs WHERE status='running'),
		count(*) FILTER (WHERE phase='queued'),
		count(*) FILTER (WHERE phase='busy_wait'),
		count(*) FILTER (WHERE phase='copy'),
		count(*) FILTER (WHERE status='done') FROM backup_runs`).Scan(&running, &queued, &deferred, &copying, &done)
	if err != nil {
		t.Log("backup diagnostics unavailable")
		return
	}
	t.Logf("running routines=%d backups: queued=%d deferred=%d copying=%d done=%d", running, queued, deferred, copying, done)
}

// The rc.5 database contains parked routines and the backup that captured
// them. Boot resumes the routines asynchronously. Even an idle reading can
// precede their first step, and dispatching then can park a backup for 15 min.
func waitForRC5BackupSlot(t *testing.T, path string, boot time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check := backupplan.DBBusy{DB: db}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		// A resumed run either ends or parks again with a fresh updated_at.
		// A deferred backup owns no slot and must not delay the manual one.
		var recovering, copying, deferred int
		err := db.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM pipeline_runs WHERE status IN ('queued','running')
			 OR (status='waiting' AND updated_at < ?)),
			(SELECT count(*) FROM backup_runs WHERE status='running' AND phase <> 'busy_wait'),
			(SELECT count(*) FROM backup_runs WHERE status='running' AND phase = 'busy_wait')`,
			tsformat.Format(boot)).Scan(&recovering, &copying, &deferred)
		if err != nil {
			t.Fatalf("read recovery counts: %v", err)
		}
		busy, _, err := check.Busy(ctx, nil)
		if err != nil {
			t.Fatalf("check backup activity: %v", err)
		}
		if recovering == 0 && copying == 0 && !busy {
			t.Logf("routine recovery settled, deferred backups=%d", deferred)
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("recovery timeout: routines=%d active backups=%d deferred backups=%d busy=%t", recovering, copying, deferred, busy)
		case <-tick.C:
		}
	}
}

// No ended sign-in and no revoked CLI token comes back with an old database: not from the snapshot
// the upgrade from rc.5 takes, not from a backup made after the upgrade. The
// cookies are real and the server keeps its secrets, so only the stored sign-in
// decides. The same snapshot copied by hand shows that they would work.
// A token nobody revoked outlives a restored snapshot, but not a recovery.
func TestAcceptance_NothingRevokedReturnsWithAnOldDatabase(t *testing.T) {
	binary := buildCrewshipBinary(t)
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
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(name, "CREWSHIP_") && name != "DATABASE_URL" && name != "NEXTAUTH_SECRET" && !strings.HasPrefix(name, "ENCRYPTION_KEY") && name != "HOME" {
			env = append(env, entry)
		}
	}
	env = append(env, "HOME="+root, "NO_COLOR=1", "CREWSHIP_BACKUP_MIN_FREE_PERCENT=0")
	run := func(extra []string, args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), binary, args...)
		cmd.Env = append(append([]string{}, env...), extra...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	recoverInto := func(from, to string) {
		t.Helper()
		// Exit code 2 is a usable restore with listed gaps.
		if out, err := run(nil, "recover", "--bundle", from, "--identity", keyPath, "--data-dir", to); err != nil && !strings.Contains(out, "partial") {
			t.Fatalf("recover: %v\n%s", err, out)
		}
	}

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	// serve runs the server on what is in place and stops it again.
	serve := func(what string, use func()) {
		t.Helper()
		server := exec.CommandContext(t.Context(), binary, "start", "--no-docker", "--data-dir", data)
		server.Dir = root
		server.Env = append(append([]string{}, env...), "CREWSHIP_HOME="+data, "CREWSHIP_HOST=127.0.0.1", fmt.Sprintf("CREWSHIP_PORT=%d", port), "CREWSHIP_ENV=dev", "CREWSHIP_SKIP_SIDECAR=1")
		if err := server.Start(); err != nil {
			t.Fatal(err)
		}
		ended := make(chan error, 1)
		go func() { ended <- server.Wait() }()
		defer func() {
			if t.Failed() {
				logRC5BackupActivity(t, dbPath)
			}
			_ = server.Process.Signal(os.Interrupt)
			select {
			case <-ended:
			case <-time.After(60 * time.Second):
				_ = server.Process.Kill()
				<-ended
				t.Errorf("%s: the server did not stop", what)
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
				t.Fatalf("%s: the server did not start", what)
			}
		}
		use()
	}

	const email, password = "demo@crewship.ai", "password123"
	person := func() *upgradePerson {
		jar, _ := cookiejar.New(nil)
		return &upgradePerson{t: t, name: "owner", base: base, client: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
	}
	secret := func() string {
		raw := make([]byte, 32)
		_, _ = rand.Read(raw)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	// browser signs in the way the page does, with a slot.
	browser := func() *upgradePerson {
		t.Helper()
		p := person()
		_, raw := p.do(http.MethodGet, "/api/auth/csrf", nil)
		var csrf struct {
			Token string `json:"csrfToken"`
		}
		_ = json.Unmarshal([]byte(raw), &csrf)
		if status, body := p.do(http.MethodPost, "/api/auth/callback/credentials", map[string]any{"email": email, "password": password, "csrfToken": csrf.Token,
			"sign_in": map[string]any{"slot": secret(), "n": 0, "attempt": secret()}}); status != http.StatusOK {
			t.Fatalf("sign-in: %d %s", status, body)
		}
		return p
	}
	// cookies is what somebody who copied them keeps after the person signs out.
	cookies := func(p *upgradePerson) string {
		kept := map[string]string{}
		for _, path := range []string{"/", "/api/auth/session", "/api/v1/workspaces"} {
			at, _ := url.Parse(base + path)
			for _, c := range p.client.Jar.Cookies(at) {
				kept[c.Name] = c.Value
			}
		}
		var out []string
		for name, value := range kept {
			out = append(out, name+"="+value)
		}
		return strings.Join(out, "; ")
	}
	signedIn := func(cookie string) bool {
		t.Helper()
		answer := func(path string) (int, string) {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
			req.Header.Set("Cookie", cookie)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(raw)
		}
		status, _ := answer("/api/v1/workspaces")
		_, session := answer("/api/auth/session")
		t.Logf("cookies: workspaces %d, session names the person %v", status, strings.Contains(session, email))
		return status == http.StatusOK || strings.Contains(session, email)
	}
	// token makes a CLI token the way Settings does and returns it with its id.
	token := func(p *upgradePerson, name string) (value, id string) {
		t.Helper()
		status, body := p.do(http.MethodPost, "/api/v1/auth/cli-token", map[string]any{"name": name})
		var made struct {
			Token string `json:"token"`
		}
		if _ = json.Unmarshal([]byte(body), &made); made.Token == "" {
			t.Fatalf("token: %d %s", status, body)
		}
		_, body = p.do(http.MethodGet, "/api/v1/auth/cli-tokens", nil)
		var list struct {
			Data []struct{ ID, Name string } `json:"data"`
		}
		_ = json.Unmarshal([]byte(body), &list)
		for _, one := range list.Data {
			if one.Name == name {
				return made.Token, one.ID
			}
		}
		t.Fatalf("token %s is not listed: %s", name, body)
		return "", ""
	}
	accepted := func(value string) bool {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/auth/cli-token/validate", nil)
		req.Header.Set("Authorization", "Bearer "+value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("token check: %d", resp.StatusCode)
		}
		return resp.StatusCode == http.StatusOK
	}
	stored := func(path string) (sessions, numbers int) {
		t.Helper()
		db, err := database.Open("file:" + path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for table, n := range map[string]*int{"user_sessions": &sessions, "browser_sign_ins": &numbers} {
			var present bool
			if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`, table).Scan(&present); err != nil {
				t.Fatal(err)
			}
			if present {
				if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(n); err != nil {
					t.Fatal(err)
				}
			}
		}
		return sessions, numbers
	}

	// A sign-in that rc.5 stored: made here, then written into its database.
	recoverInto(bundle, data)
	var old, oldToken, oldTokenID, keptToken, keptTokenID string
	serve("first start", func() {
		p := browser()
		old = cookies(p)
		oldToken, oldTokenID = token(p, "from rc.5")
		keptToken, keptTokenID = token(p, "never revoked")
	})
	oldRC5 := filepath.Join(root, "rc5.db")
	bundledDatabase(t, bundle, identities, oldRC5)
	func() {
		db, err := database.Open("file:" + oldRC5)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var upgraded bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='browser_sign_ins')`).Scan(&upgraded); err != nil || upgraded {
			t.Fatalf("this is not the database of rc.5: %v %v", upgraded, err)
		}
		// Keep the demo schedules enabled but put their next tick outside
		// this test. Only this disposable copy changes. Existing runs still
		// go through the real boot recovery path.
		if _, err := db.ExecContext(t.Context(), `UPDATE pipeline_schedules SET next_run_at=? WHERE enabled=1`, tsformat.Format(time.Now().Add(24*time.Hour))); err != nil {
			t.Fatal(err)
		}
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var columns, tokenColumns string
		if err := conn.QueryRowContext(t.Context(), `SELECT (SELECT group_concat(name) FROM pragma_table_info('user_sessions')), (SELECT group_concat(name) FROM pragma_table_info('cli_tokens'))`).Scan(&columns, &tokenColumns); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{`DELETE FROM user_sessions`, `ATTACH DATABASE '` + dbPath + `' AS now`,
			`INSERT INTO main.user_sessions(` + columns + `) SELECT ` + columns + ` FROM now.user_sessions ORDER BY created_at DESC LIMIT 1`,
			`INSERT INTO main.cli_tokens(` + tokenColumns + `) SELECT ` + tokenColumns + ` FROM now.cli_tokens WHERE id IN ('` + oldTokenID + `','` + keptTokenID + `')`, `DETACH DATABASE now`} {
			if _, err := conn.ExecContext(t.Context(), q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}()
	raw, err := os.ReadFile(oldRC5)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := stored(oldRC5); n != 1 {
		t.Fatalf("rc.5 stores %d sign-ins, want 1", n)
	}
	putDatabase(t, raw, dbPath)

	var bundleAfter, late, lateToken string
	boot := time.Now()
	serve("upgrade", func() {
		waitForRC5BackupSlot(t, dbPath, boot)
		if !signedIn(old) || !accepted(oldToken) || !accepted(keptToken) {
			t.Fatal("the sign-in or the token does not outlive the upgrade, so this test proves nothing")
		}
		p := browser()
		late = cookies(p)
		var lateTokenID string
		lateToken, lateTokenID = token(p, "after the upgrade")
		recipient := identities[0].(*age.X25519Identity).Recipient().String()
		out, err := run([]string{"CREWSHIP_TOKEN=" + lateToken}, "--server", base, "admin", "instance", "backups", "run", "--scope", "instance", "--recipient", recipient, "--wait", "--timeout", "90s", "--format", "json")
		var exit *exec.ExitError
		if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 10) {
			t.Fatalf("instance backup did not complete: %v", err)
		}
		_, after, _ := strings.Cut(out, `"bundle_path": "`)
		bundleAfter, _, _ = strings.Cut(after, `"`)
		if bundleAfter == "" {
			t.Fatal("backup wrote no bundle")
		}
		// All of them end now. What was stored before still names them as open.
		for value, id := range map[string]string{oldToken: oldTokenID, lateToken: lateTokenID} {
			if status, body := p.do(http.MethodDelete, "/api/v1/auth/cli-tokens/"+id, nil); status >= 300 || accepted(value) {
				t.Fatalf("revoking a token: %d %s", status, body)
			}
		}
		for _, cookie := range []string{old, late} {
			if !signedIn(cookie) {
				t.Fatal("signed out too early")
			}
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/auth/signout", nil)
			req.Header.Set("Cookie", cookie)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if signedIn(cookie) {
				t.Fatalf("still signed in after signing out: %d", resp.StatusCode)
			}
		}
	})

	snapshots, _ := filepath.Glob(dbPath + ".pre-migrate-*.bak")
	if len(snapshots) != 1 {
		t.Fatalf("snapshots of the upgrade: %v", snapshots)
	}
	snapshot, err := os.ReadFile(snapshots[0])
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	putDatabase(t, snapshot, dbPath)
	serve("snapshot copied by hand", func() {
		if !signedIn(old) || !accepted(oldToken) {
			t.Error("the snapshot copied by hand does not bring the sign-in and the token back, so the check below proves nothing")
		}
	})

	putDatabase(t, upgraded, dbPath)
	if out, err := run([]string{"DATABASE_URL=file:" + dbPath}, "db", "restore-snapshot", snapshots[0], "--yes", "--composio-key-revoked", "--local"); err != nil {
		t.Fatalf("restore-snapshot: %v\n%s", err, out)
	}
	if sessions, numbers := stored(dbPath); sessions != 0 || numbers != 0 {
		t.Errorf("the restored snapshot holds %d sign-ins and %d numbers", sessions, numbers)
	}
	serve("restored snapshot", func() {
		for name, cookie := range map[string]string{"rc.5": old, "after the upgrade": late} {
			if signedIn(cookie) {
				t.Errorf("a sign-in from %s is back after restoring the snapshot", name)
			}
		}
		for name, value := range map[string]string{"rc.5": oldToken, "after the upgrade": lateToken} {
			if accepted(value) {
				t.Errorf("a revoked CLI token from %s works again after restoring the snapshot", name)
			}
		}
		if !accepted(keptToken) {
			t.Error("a CLI token nobody revoked stopped working after restoring the snapshot")
		}
		browser()
	})

	inBundle := filepath.Join(root, "bundle.db")
	bundledDatabase(t, bundleAfter, identities, inBundle)
	sessions, numbers := stored(inBundle)
	t.Logf("the backup made after the upgrade holds %d sign-ins and %d numbers", sessions, numbers)
	recovered := filepath.Join(root, "recovered")
	recoverInto(bundleAfter, recovered)
	if sessions, numbers := stored(filepath.Join(recovered, "crewship.db")); sessions != 0 || numbers != 0 {
		t.Errorf("the recovered backup holds %d sign-ins and %d numbers", sessions, numbers)
	}
	// On the server's own secrets, so the cookies could still be valid.
	raw, err = os.ReadFile(filepath.Join(recovered, "crewship.db"))
	if err != nil {
		t.Fatal(err)
	}
	putDatabase(t, raw, dbPath)
	serve("recovered backup", func() {
		for name, cookie := range map[string]string{"rc.5": old, "after the upgrade": late} {
			if signedIn(cookie) {
				t.Errorf("a sign-in from %s is back after recovering the backup", name)
			}
		}
		for name, value := range map[string]string{"rc.5": oldToken, "after the upgrade": lateToken} {
			if accepted(value) {
				t.Errorf("a revoked CLI token from %s works again after recovering the backup", name)
			}
		}
		if accepted(keptToken) {
			t.Error("a CLI token of the source works after recovering the backup")
		}
		browser()
	})
}
