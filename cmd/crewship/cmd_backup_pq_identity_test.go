package main

import (
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"
)

// age-keygen from age v1.4 on writes post-quantum identities
// (AGE-SECRET-KEY-PQ-1…) by default; `backup restore --identity` must send
// such a key to the server like a classic one.
func TestReadRestoreIdentity_AcceptsPostQuantumKey(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "pq.key")
	if err := os.WriteFile(keyFile, []byte("# public key: "+id.Recipient().String()+"\n"+id.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readRestoreIdentity(keyFile, "", false)
	if err != nil {
		t.Fatalf("post-quantum identity refused: %v", err)
	}
	if got != id.String() {
		t.Fatal("the identity sent is not the key from the file")
	}
}
