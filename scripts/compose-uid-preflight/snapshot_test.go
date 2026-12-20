//go:build linux || darwin

package main

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

var testNonce = strings.Repeat("a", 64)
var testInstance = strings.Repeat("b", 64)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, home string) (string, string) {
	t.Helper()
	return sourceFixture(t, home, true)
}

func sourceFixture(t *testing.T, home string, enrolled bool) (string, string) {
	t.Helper()
	root := t.TempDir()
	for _, p := range []string{"data", "logs", "storage", home + "/installations"} {
		must(t, os.MkdirAll(filepath.Join(root, p), 0700))
	}
	// Create synthetic TLS material only in this test's empty directory.
	var fingerprint string
	if enrolled {
		id, err := managedipc.Load(filepath.Join(root, home))
		must(t, err)
		fingerprint = managedipc.Fingerprint(id.Trust())
	}
	for name, body := range map[string]string{
		"secrets.env":                        "synthetic-secret",
		"audit-keyring.json":                 "synthetic-keyring",
		"installations/" + testNonce:         testInstance,
		"installations/" + testNonce + ".db": fmt.Sprintf("%x", sha256.Sum256([]byte("file:/data/crewship.db"))),
	} {
		must(t, os.WriteFile(filepath.Join(root, home, name), []byte(body), 0600))
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "data/crewship.db"))
	must(t, err)
	_, err = db.Exec("CREATE TABLE resource_cleanup_installation(id INTEGER PRIMARY KEY CHECK (id = 1), db_nonce TEXT NOT NULL)")
	must(t, err)
	_, err = db.Exec("INSERT INTO resource_cleanup_installation VALUES(1,?)", testNonce)
	must(t, err)
	must(t, db.Close())
	state, err := bolt.Open(filepath.Join(root, "data/state.db"), 0600, nil)
	must(t, err)
	must(t, state.Close())
	return root, fingerprint
}

func snapshot(t *testing.T, root string) map[string]string {
	result := map[string]string{}
	must(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var data []byte
		if info.Mode().IsRegular() {
			data, err = os.ReadFile(p)
			if err != nil {
				return err
			}
		}
		result[p] = fmt.Sprintf("%v %v %x", info.Mode(), info.ModTime(), sha256.Sum256(data))
		return nil
	}))
	return result
}

func TestComposeSnapshot(t *testing.T) {
	for _, tc := range []struct{ name, change, want string }{
		{"container home", "", ""},
		{"explicit data root", "co-located", ""},
		{"missing bootstrap", "bootstrap", "missing"},
		{"active journal", "data/crewship.db-wal", "sidecar"},
		{"shared memory", "data/crewship.db-shm", "sidecar"},
		{"rollback journal", "data/crewship.db-journal", "sidecar"},
		{"mixed roots", "data/secrets.env", "conflicting"},
		{"partial recovery", "bootstrap/recovery-incomplete", "incomplete"},
		{"partial reset", "bootstrap/run/reset-in-progress", "incomplete"},
		{"unsafe installation directory", "public", "unsafe installations"},
		{"missing location", "bootstrap/installations/" + testNonce + ".db", "records"},
		{"missing logs", "logs", "missing"},
		{"missing secrets", "bootstrap/secrets.env", "missing"},
		{"wrong mode", "mode", "private"},
		{"wrong uid", "owner", "ownership"},
		{"wrong gid", "group", "ownership"},
		{"missing keyring", "bootstrap/audit-keyring.json", "missing"},
		{"wrong instance", "id", "mismatch"},
		{"relocated database", "location", "mismatch"},
		{"wrong CA", "fingerprint", "identity"},
		{"missing CA", "bootstrap/managed-ipc", "managed IPC"},
		{"missing PEM", "bootstrap/managed-ipc/identity.pem", "identity"},
		{"broken PEM", "pem", "identity"},
		{"broken database", "sqlite", "SQLite"},
		{"missing bolt", "data/state.db", "missing"},
		{"link", "link", "link"},
		{"hard link", "hardlink", "link"},
		{"nested mount", "mount", "mount"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := "bootstrap"
			if tc.change == "co-located" {
				home = "data"
			}
			root, fp := fixture(t, home)
			path := func(name string) string { return filepath.Join(root, name) }
			uid, gid := uint32(os.Geteuid()), uint32(os.Getegid())
			instance := testInstance
			switch tc.change {
			case "", "co-located", "mount":
			case "public":
				must(t, os.Chmod(path("bootstrap/installations"), 0755))
			case "group":
				gid++
			case "owner":
				uid++
			case "id":
				instance = testNonce
			case "fingerprint":
				fp = testNonce
			case "location":
				must(t, os.WriteFile(path("bootstrap/installations/"+testNonce+".db"), []byte(testNonce), 0600))
			case "pem":
				must(t, os.WriteFile(path("bootstrap/managed-ipc/identity.pem"), []byte("synthetic-secret"), 0600))
			case "sqlite":
				must(t, os.WriteFile(path("data/crewship.db"), []byte("synthetic-secret"), 0600))
			case "mode":
				must(t, os.Chmod(path("bootstrap/secrets.env"), 0644))
			case "link":
				must(t, os.Symlink(root, path("storage/loop")))
			case "hardlink":
				must(t, os.Link(path("bootstrap/secrets.env"), path("storage/alias")))
			case "data/crewship.db-wal", "data/crewship.db-shm", "data/crewship.db-journal", "data/secrets.env", "bootstrap/recovery-incomplete", "bootstrap/run/reset-in-progress":
				must(t, os.MkdirAll(filepath.Dir(path(tc.change)), 0700))
				must(t, os.WriteFile(path(tc.change), nil, 0600))
			default:
				must(t, os.RemoveAll(path(tc.change)))
			}
			before := snapshot(t, root)
			err := inspect(root, instance, fp, uid, gid, func(p string) bool { return tc.change != "mount" || p != path("storage") })
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if err != nil && (strings.Contains(err.Error(), "synthetic-secret") || strings.Contains(err.Error(), testNonce) || strings.Contains(err.Error(), root)) {
				t.Fatal("sensitive diagnostic")
			}
			if !reflect.DeepEqual(before, snapshot(t, root)) {
				t.Fatal("snapshot changed")
			}
		})
	}
}
