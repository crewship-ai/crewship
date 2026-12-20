//go:build linux || darwin

package main

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	bolt "go.etcd.io/bbolt"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// Test-only model. All paths originate under t.TempDir. The fixture archive
// models a cold snapshot and is deliberately unrelated to the product bundle.
type rehearsal struct {
	source      string
	files       []string
	archive     []byte
	recipient   *age.HybridIdentity
	keys        map[string][]byte
	fingerprint string
}

const binding = "workspace-1/crew-1/volume-1"
const tlsFile = "managed-ipc/identity.pem"

func newRehearsal(t *testing.T, enrolled bool) *rehearsal {
	t.Helper()
	root, fp := sourceFixture(t, "bootstrap", enrolled)
	key, err := age.GenerateHybridIdentity()
	must(t, err)
	r := &rehearsal{source: root, recipient: key, fingerprint: fp, keys: map[string][]byte{}, files: []string{
		"data/crewship.db", "data/state.db", "bootstrap/audit-keyring.json", "bootstrap/secrets.env",
		"bootstrap/installations/" + testNonce, "bootstrap/installations/" + testNonce + ".db",
		"storage/payload", "logs/record",
	}}
	if enrolled {
		r.files = append(r.files, "bootstrap/"+tlsFile)
	}
	must(t, os.WriteFile(filepath.Join(root, "storage/payload"), []byte(binding), 0600))
	must(t, os.WriteFile(filepath.Join(root, "logs/record"), []byte("synthetic event"), 0600))
	db, err := sql.Open("sqlite", filepath.Join(root, "data/crewship.db"))
	must(t, err)
	_, err = db.Exec("CREATE TABLE protected_values(version TEXT PRIMARY KEY, envelope TEXT)")
	must(t, err)
	for _, v := range []string{"v1", "v2"} {
		k := make([]byte, 32)
		_, err = rand.Read(k)
		must(t, err)
		r.keys[v] = k
		envelope, err := encryption.EncryptWithKey(v, k, "synthetic/"+v)
		must(t, err)
		_, err = db.Exec("INSERT INTO protected_values VALUES(?,?)", v, envelope)
		must(t, err)
	}
	must(t, db.Close())
	state, err := bolt.Open(filepath.Join(root, "data/state.db"), 0600, nil)
	must(t, err)
	must(t, state.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucket([]byte("bindings"))
		if err != nil {
			return err
		}
		return b.Put([]byte(testInstance), []byte(binding))
	}))
	must(t, state.Close())

	contents := map[string][]byte{}
	for _, name := range r.files {
		contents[name], err = os.ReadFile(filepath.Join(root, name))
		must(t, err)
	}
	var buf bytes.Buffer
	writer, err := age.Encrypt(&buf, key.Recipient())
	must(t, err)
	must(t, json.NewEncoder(writer).Encode(contents))
	must(t, writer.Close())
	r.archive = buf.Bytes()
	return r
}

func (r *rehearsal) unpack(t *testing.T, targetLayout bool, interruptAfter string) string {
	t.Helper()
	reader, err := age.Decrypt(bytes.NewReader(r.archive), r.recipient)
	must(t, err)
	raw, err := io.ReadAll(reader)
	must(t, err)
	var contents map[string][]byte
	must(t, json.Unmarshal(raw, &contents))
	root := t.TempDir()
	must(t, os.Mkdir(filepath.Join(root, "data"), 0700))
	must(t, os.WriteFile(filepath.Join(root, "data/recovery-incomplete"), []byte("fixture"), 0600))
	// Never use a path supplied by the archive. A collision stops the copy.
	for _, name := range r.files {
		dst := name
		if targetLayout && strings.HasPrefix(name, "bootstrap/") {
			dst = "data/" + name[len("bootstrap/"):]
		}
		path := filepath.Join(root, dst)
		must(t, os.MkdirAll(filepath.Dir(path), 0700))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		must(t, err)
		_, err = f.Write(contents[name])
		must(t, err)
		must(t, f.Close())
		if name == interruptAfter {
			return root
		}
	}
	return root
}

// Read the restored bytes through the real envelope and bbolt readers.
// A successful open alone would not demonstrate that historical keys work.
func verifyCopy(root, home string, keys map[string][]byte) error {
	path := func(name string) string { return filepath.Join(root, name) }
	nonce, err := installationNonce(path("data/crewship.db"))
	if err != nil {
		return err
	}
	if err = checkInstallation(path(home+"/installations"), nonce, testInstance); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+path("data/crewship.db")+"?mode=ro&immutable=1")
	if err != nil {
		return err
	}
	defer db.Close()
	for _, v := range []string{"v1", "v2"} {
		var envelope string
		if err := db.QueryRow("SELECT envelope FROM protected_values WHERE version=?", v).Scan(&envelope); err != nil {
			return err
		}
		value, err := encryption.DecryptWithKeys(envelope, keys)
		if err != nil || value != "synthetic/"+v {
			return errDecryption
		}
	}
	payload, err := os.ReadFile(path("storage/payload"))
	if err != nil || string(payload) != binding {
		return errPayload
	}
	state, err := bolt.Open(path("data/state.db"), 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return err
	}
	defer state.Close()
	return state.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("bindings"))
		if b == nil || !bytes.Equal(b.Get([]byte(testInstance)), payload) {
			return errState
		}
		return nil
	})
}

var errPayload = errors.New("storage binding mismatch")
var errState = errors.New("state binding mismatch")
var errDecryption = errors.New("restored credential failed verification")

func inspectFixture(root, fp string) error {
	return inspect(root, testInstance, fp, uint32(os.Geteuid()), uint32(os.Getegid()), func(string) bool { return true })
}

func (r *rehearsal) finishLegacy(t *testing.T, rollback string) {
	t.Helper()
	must(t, verifyCopy(rollback, "bootstrap", r.keys))
	must(t, probeStartup(t, rollback))
	if r.fingerprint != "" {
		must(t, checkTLS(filepath.Join(rollback, "bootstrap", tlsFile), r.fingerprint))
	}
	for _, name := range r.files {
		original, err := os.ReadFile(filepath.Join(r.source, name))
		must(t, err)
		restored, err := os.ReadFile(filepath.Join(rollback, name))
		must(t, err)
		if !bytes.Equal(original, restored) {
			t.Fatalf("rollback mismatch for %s", name)
		}
	}

	must(t, os.Remove(filepath.Join(rollback, "data/recovery-incomplete")))
	must(t, checkFiles(rollback, "bootstrap"))
}

func TestComposeRestoreAndRollback(t *testing.T) {
	for _, stop := range []string{"data/crewship.db", "bootstrap/" + tlsFile, "before-release", "complete"} {
		t.Run(stop, func(t *testing.T) {
			r := newRehearsal(t, true)
			before := snapshot(t, r.source)
			candidate := r.unpack(t, true, stop)
			marker := filepath.Join(candidate, "data/recovery-incomplete")
			if _, err := os.Stat(marker); err != nil || inspectFixture(candidate, r.fingerprint) == nil {
				t.Fatal("interrupted copy accepted")
			}
			if stop == "complete" || stop == "before-release" {
				must(t, verifyCopy(candidate, "data", r.keys))
				must(t, probeStartup(t, candidate))
				must(t, checkTLS(filepath.Join(candidate, "data", tlsFile), r.fingerprint))
			}
			if stop == "complete" {
				must(t, os.Remove(marker))
				must(t, inspectFixture(candidate, r.fingerprint))
			}
			// Quarantine the candidate. Reopen a new restoration of the original
			// layout, independent of the files that just passed or failed.
			rollback := r.unpack(t, false, "")
			r.finishLegacy(t, rollback)
			must(t, inspectFixture(rollback, r.fingerprint))
			if !reflect.DeepEqual(before, snapshot(t, r.source)) {
				t.Fatal("source changed")
			}
		})
	}
}

func TestComposeRestoreRefusals(t *testing.T) {
	r := newRehearsal(t, true)
	root := r.unpack(t, true, "")
	for _, keys := range []map[string][]byte{{"v2": r.keys["v2"]}, {"v1": r.keys["v1"], "v2": r.keys["v1"]}} {
		if !errors.Is(verifyCopy(root, "data", keys), errDecryption) {
			t.Fatal("bad key set accepted")
		}
	}
	must(t, verifyCopy(root, "data", r.keys))
	if err := inspectFixture(root, r.fingerprint); err == nil || !strings.Contains(err.Error(), "incomplete recovery") {
		t.Fatalf("marker refusal: %v", err)
	}
	must(t, os.Remove(filepath.Join(root, "data/recovery-incomplete")))
	must(t, inspectFixture(root, r.fingerprint))
	payload := filepath.Join(root, "storage/payload")
	must(t, os.WriteFile(payload, []byte("other crew"), 0600))
	if !errors.Is(verifyCopy(root, "data", r.keys), errPayload) {
		t.Fatal("wrong payload accepted")
	}
	must(t, os.WriteFile(payload, []byte(binding), 0600))
	must(t, verifyCopy(root, "data", r.keys))
	state, err := bolt.Open(filepath.Join(root, "data/state.db"), 0600, nil)
	must(t, err)
	must(t, state.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("bindings")).Put([]byte(testInstance), []byte("other crew"))
	}))
	must(t, state.Close())
	must(t, inspectFixture(root, r.fingerprint))
	if !errors.Is(verifyCopy(root, "data", r.keys), errState) {
		t.Fatal("wrong bbolt binding accepted")
	}
}

// Exercise only synthetic bytes in a disposable database. EXPLAIN checks the
// conflict target but cannot detect a BEFORE INSERT trigger aborting startup
// or modifying an unrelated row even when the insert itself does nothing.
func probeStartup(t *testing.T, root string) error {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "data/crewship.db"))
	must(t, err)
	path := filepath.Join(t.TempDir(), "probe.db")
	must(t, os.WriteFile(path, raw, 0600))
	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer db.Close()
	tx, err := db.Begin()
	must(t, err)
	defer tx.Rollback()
	var fresh [32]byte
	_, err = rand.Read(fresh[:])
	must(t, err)
	if _, err := tx.Exec("INSERT INTO resource_cleanup_installation(id,db_nonce) VALUES(1,?) ON CONFLICT(id) DO NOTHING", hex.EncodeToString(fresh[:])); err != nil {
		return err
	}
	var nonce string
	var changes int
	must(t, tx.QueryRow("SELECT db_nonce, total_changes() FROM resource_cleanup_installation WHERE id=1").Scan(&nonce, &changes))
	if nonce != testNonce || changes != 0 {
		return errors.New("startup changed restored state")
	}
	return nil
}

func TestComposeStartupTriggers(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"original schema", "", ""},
		{"abort", "SELECT RAISE(ABORT,'startup blocked')", "startup blocked"},
		{"side effect", "DELETE FROM protected_values", "startup changed restored state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRehearsal(t, true)
			root := r.unpack(t, true, "")
			if tc.body != "" {
				db, err := sql.Open("sqlite", filepath.Join(root, "data/crewship.db"))
				must(t, err)
				_, err = db.Exec("CREATE TRIGGER startup BEFORE INSERT ON resource_cleanup_installation BEGIN " + tc.body + "; END")
				must(t, err)
				must(t, db.Close())
			}
			before := snapshot(t, root)
			must(t, verifyCopy(root, "data", r.keys))
			err := probeStartup(t, root)
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if !reflect.DeepEqual(before, snapshot(t, root)) {
				t.Fatal("probe modified staged copy")
			}
		})
	}
}

// Keep a valid conflict target so EXPLAIN cannot mask the singleton check.
// Exact duplicate integer IDs cannot coexist under this unique constraint.
func TestComposeRestoreExtraID(t *testing.T) {
	root, fp := fixture(t, "bootstrap")
	db, err := sql.Open("sqlite", filepath.Join(root, "data/crewship.db"))
	must(t, err)
	_, err = db.Exec(`ALTER TABLE resource_cleanup_installation RENAME TO old;
		CREATE TABLE resource_cleanup_installation(id INTEGER UNIQUE, db_nonce TEXT NOT NULL);
		INSERT INTO resource_cleanup_installation SELECT * FROM old;`)
	must(t, err)
	must(t, db.Close())
	checkFixture(t, root, fp, "")
	db, err = sql.Open("sqlite", filepath.Join(root, "data/crewship.db"))
	must(t, err)
	_, err = db.Exec("INSERT INTO resource_cleanup_installation VALUES(2,?)", testNonce)
	must(t, err)
	must(t, db.Close())
	checkFixture(t, root, fp, "SQLite")
}
