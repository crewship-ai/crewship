//go:build linux || darwin

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"
	_ "modernc.org/sqlite"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

func hexID(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Only the stopped, checkpointed copy is eligible for immutable mode.
// Opening through the server's database layer would apply migrations.
func installationNonce(path string) (string, error) {
	bad := errors.New("cannot verify the SQLite snapshot and installation nonce")
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1&_pragma=trusted_schema(0)&_pragma=query_only(1)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return "", bad
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// Do not accept a view, virtual table, or an arbitrary first row.
	if !installationTable(ctx, db) {
		return "", bad
	}
	// Ask SQLite to resolve the same conflict target as startup. EXPLAIN
	// returns bytecode without executing it, even on an immutable connection.
	const plan = "EXPLAIN INSERT INTO resource_cleanup_installation(id,db_nonce) VALUES(1,?) ON CONFLICT(id) DO NOTHING"
	rows, err := db.QueryContext(ctx, plan, "")
	if err != nil {
		return "", bad
	}
	ok := rows.Next()
	if rows.Close() != nil || rows.Err() != nil || !ok {
		return "", bad
	}
	const singleton = `SELECT db_nonce FROM main.resource_cleanup_installation
		WHERE id=1 AND typeof(id)='integer' AND typeof(db_nonce)='text'
		AND (SELECT count(*) FROM main.resource_cleanup_installation)=1`
	var nonce, check string
	if db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&check) != nil || check != "ok" ||
		db.QueryRowContext(ctx, singleton).Scan(&nonce) != nil || !hexID(nonce) {
		return "", bad
	}
	return nonce, nil
}

// Use the direct pragma because an ordinary table can shadow pragma_table_list.
func installationTable(ctx context.Context, db *sql.DB) bool {
	rows, err := db.QueryContext(ctx, "PRAGMA main.table_list")
	if err != nil {
		return false
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var schema, name, kind string
		var columns, withoutRowID, strict int
		if rows.Scan(&schema, &name, &kind, &columns, &withoutRowID, &strict) != nil {
			return false
		}
		if schema == "main" && name == "resource_cleanup_installation" {
			if found || kind != "table" {
				return false
			}
			found = true
		}
	}
	return found && rows.Err() == nil
}

// Avoid Load and the startup secret helpers: both may initialize missing state.
func checkTLS(path, expected string) error {
	bad := errors.New("restore and verify the original managed IPC identity; first enrollment requires separate review")
	info, err := os.Lstat(path)
	if err != nil || info.Mode() != 0600 || info.Size() > 8192 || !hexID(expected) {
		return bad
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return bad
	}
	pair, err := tls.X509KeyPair(data, data)
	if err != nil || len(pair.Certificate) != 1 {
		return bad
	}
	if _, ok := pair.PrivateKey.(ed25519.PrivateKey); !ok {
		return bad
	}
	if _, err := managedipc.ParseRoot(pair.Certificate[0], time.Now()); err != nil || managedipc.Fingerprint(pair.Certificate[0]) != expected {
		return bad
	}
	return nil
}

func inspect(root, instance, fingerprint string, uid, gid uint32, sameMount func(string) bool) error {
	// A separate bootstrap directory represents the legacy container home.
	// When the source explicitly used /data, its records are already in data.
	home := "data"
	if _, err := os.Lstat(filepath.Join(root, "bootstrap")); err == nil {
		home = "bootstrap"
	} else if !errors.Is(err, fs.ErrNotExist) {
		return errors.New("cannot identify bootstrap directory")
	}
	if err := checkTree(root, home, uid, gid, sameMount); err != nil {
		return err
	}
	if err := checkFiles(root, home); err != nil {
		return err
	}
	state, err := bolt.Open(filepath.Join(root, "data/state.db"), 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return errors.New("cannot open the bbolt snapshot read-only")
	}
	if state.Close() != nil {
		return errors.New("cannot close the bbolt snapshot")
	}
	nonce, err := installationNonce(filepath.Join(root, "data/crewship.db"))
	if err != nil {
		return err
	}
	if err := checkInstallation(filepath.Join(root, home, "installations"), nonce, instance); err != nil {
		return err
	}
	ipc := filepath.Join(root, home, "managed-ipc")
	if info, err := os.Lstat(ipc); err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("missing or unsafe managed IPC directory; restore original trust or stop for first enrollment review")
	}
	return checkTLS(filepath.Join(ipc, "identity.pem"), fingerprint)
}

func checkTree(root, home string, uid, gid uint32, sameMount func(string) bool) error {
	dirs := map[string]bool{"data": true, "storage": true, "logs": true, home: true}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !sameMount(path) {
			return errors.New("unreadable snapshot or nested mount")
		}
		info, err := d.Info()
		if err != nil {
			return errors.New("cannot inspect snapshot metadata")
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (!info.IsDir() && (!info.Mode().IsRegular() || st.Nlink != 1)) || info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
			return errors.New("snapshot contains a link, special file or privileged mode")
		}
		if path == root {
			if !info.IsDir() {
				return errors.New("expected a snapshot directory")
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return errors.New("cannot classify snapshot path")
		}
		top, _, nested := strings.Cut(rel, "/")
		if !nested {
			if !dirs[top] || !info.IsDir() {
				return errors.New("unexpected snapshot root entry")
			}
			delete(dirs, top)
		}
		// Crew payloads can have different owners. They must never be treated
		// as server files merely because an agent also used UID 1001.
		if nested && top == "storage" {
			return nil
		}
		if st.Uid != uid || st.Gid != gid || info.Mode().Perm()&0022 != 0 {
			return errors.New("unexpected server ownership or writable permissions")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(dirs) != 0 {
		return errors.New("missing data, storage or logs directory")
	}
	return nil
}

func checkFiles(root, home string) error {
	for _, p := range []string{"data/crewship.db-wal", "data/crewship.db-shm", "data/crewship.db-journal", home + "/recovery-incomplete", home + "/run/reset-in-progress"} {
		if _, err := os.Lstat(filepath.Join(root, p)); !errors.Is(err, fs.ErrNotExist) {
			return errors.New("incomplete recovery or SQLite sidecar present; prepare a consistent offline copy")
		}
	}
	if home != "data" {
		for _, p := range []string{"data/installations", "data/secrets.env", "data/audit-keyring.json", "data/managed-ipc", "bootstrap/crewship.db",
			"bootstrap/crewship.db-wal", "bootstrap/crewship.db-shm", "bootstrap/crewship.db-journal",
			"bootstrap/state.db", "data/recovery-incomplete", "data/run/reset-in-progress"} {
			if _, err := os.Lstat(filepath.Join(root, p)); !errors.Is(err, fs.ErrNotExist) {
				return errors.New("conflicting bootstrap and data records")
			}
		}
	}
	for _, p := range []string{"data/crewship.db", "data/state.db", home + "/secrets.env", home + "/audit-keyring.json"} {
		info, err := os.Lstat(filepath.Join(root, p))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("missing or empty %s", p)
		}
		if (p == home+"/secrets.env" || p == home+"/audit-keyring.json") && info.Mode() != 0600 {
			return errors.New("expected private secrets and audit keyring (0600)")
		}
	}
	return nil
}

func checkInstallation(dir, nonce, instance string) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("missing or unsafe installations directory")
	}
	if !hexID(instance) {
		return errors.New("supply the expected installation ID")
	}
	// LoadIdentity opens this optional lock read/write on the next boot.
	lock, err := os.Lstat(filepath.Join(dir, nonce+".lock"))
	if !errors.Is(err, fs.ErrNotExist) && (err != nil || lock.Mode() != 0600) {
		return errors.New("unsafe installation lock")
	}
	for suffix, want := range map[string]string{"": instance, ".db": fmt.Sprintf("%x", sha256.Sum256([]byte("file:/data/crewship.db")))} {
		p := filepath.Join(dir, nonce+suffix)
		info, err := os.Lstat(p)
		if err != nil || info.Mode() != 0600 || info.Size() > 128 {
			return errors.New("missing or unsafe installation records")
		}
		b, err := os.ReadFile(p)
		if err != nil || strings.TrimSpace(string(b)) != want {
			return errors.New("installation ID or database location mismatch")
		}
	}
	return nil
}
