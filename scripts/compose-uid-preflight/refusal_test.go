//go:build linux || darwin

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

func checkFixture(t *testing.T, root, fp, want string) {
	t.Helper()
	before := snapshot(t, root)
	err := inspect(root, testInstance, fp, uint32(os.Geteuid()), uint32(os.Getegid()), func(string) bool { return true })
	if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
	if !reflect.DeepEqual(before, snapshot(t, root)) {
		t.Fatal("snapshot changed")
	}
}

func TestComposeOrphanSidecar(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run(suffix, func(t *testing.T) {
			root, fp := fixture(t, "bootstrap")
			must(t, os.WriteFile(filepath.Join(root, "bootstrap/crewship.db"+suffix), nil, 0600))
			checkFixture(t, root, fp, "conflicting")
		})
	}
}

func TestComposeInstallationTable(t *testing.T) {
	t.Run("migration schema", func(t *testing.T) {
		root, fp := fixture(t, "bootstrap")
		checkFixture(t, root, fp, "")
	})
	for _, tc := range []struct{ name, sql string }{
		{"shadowed metadata", `CREATE TABLE pragma_table_list AS SELECT 'main' AS schema, 'resource_cleanup_installation' AS name, 'table' AS type;
            CREATE VIEW resource_cleanup_installation AS SELECT * FROM old`},
		{"no conflict target", "CREATE TABLE resource_cleanup_installation AS SELECT * FROM old"},
		{"view", "CREATE VIEW resource_cleanup_installation AS SELECT * FROM old"},
		{"duplicate", "CREATE TABLE resource_cleanup_installation AS SELECT * FROM old UNION ALL SELECT * FROM old"},
		{"extra id", "CREATE TABLE resource_cleanup_installation AS SELECT * FROM old UNION ALL SELECT 2,db_nonce FROM old"},
		{"wrong id", "CREATE TABLE resource_cleanup_installation AS SELECT 2 AS id,db_nonce FROM old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, fp := fixture(t, "bootstrap")
			db, err := sql.Open("sqlite", filepath.Join(root, "data/crewship.db"))
			must(t, err)
			_, err = db.Exec("ALTER TABLE resource_cleanup_installation RENAME TO old")
			must(t, err)
			_, err = db.Exec(tc.sql)
			must(t, err)
			must(t, db.Close())
			checkFixture(t, root, fp, "SQLite")
		})
	}
}

func TestComposeInstallationLock(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
		want string
	}{
		{"directory", os.ModeDir | 0700, "unsafe installation lock"},
		{"read only", 0400, "unsafe installation lock"},
		{"private", 0600, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, fp := fixture(t, "data")
			p := filepath.Join(root, "data/installations", testNonce+".lock")
			if tc.mode.IsDir() {
				must(t, os.Mkdir(p, 0700))
			} else {
				must(t, os.WriteFile(p, nil, tc.mode))
			}
			checkFixture(t, root, fp, tc.want)
		})
	}
}

func TestComposeRejectsInvalidTrust(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "mismatched key"
		if expired {
			name = "expired CA"
		}
		t.Run(name, func(t *testing.T) {
			root, _ := fixture(t, "data")
			pub, key, err := ed25519.GenerateKey(rand.Reader)
			must(t, err)
			now := time.Now()
			ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-2 * time.Hour), NotAfter: now.Add(time.Hour)}
			if expired {
				ca.NotAfter = now.Add(-time.Hour)
			}
			der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
			must(t, err)
			if !expired {
				_, key, err = ed25519.GenerateKey(rand.Reader)
				must(t, err)
			}
			secret, err := x509.MarshalPKCS8PrivateKey(key)
			must(t, err)
			pair := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: secret})...)
			must(t, os.WriteFile(filepath.Join(root, "data/managed-ipc/identity.pem"), pair, 0600))
			checkFixture(t, root, managedipc.Fingerprint(der), "managed IPC identity")
		})
	}
}
