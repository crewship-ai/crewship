package encryption

import (
	"strings"
	"testing"
)

func TestObserveDecryptsForTesting(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("ab", 32))
	env, err := Encrypt("observed")
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	restore := ObserveDecryptsForTesting(func(e string) { seen = append(seen, e) })
	if _, err := Decrypt(env); err != nil {
		t.Fatal(err)
	}
	if _, err := DecryptIfEncrypted(env); err != nil {
		t.Fatal(err)
	}
	if _, err := DecryptIfEncrypted("plain"); err != nil {
		t.Fatal(err)
	}
	if _, err := DecryptWithKeys(env, map[string][]byte{"v1": make([]byte, 32)}); err == nil {
		t.Fatal("wrong key opened the envelope")
	}
	restore()
	restore() // idempotent
	if _, err := Decrypt(env); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 || seen[0] != env || seen[1] != env || seen[2] != env {
		t.Fatalf("seen = %q, want the envelope three times (Decrypt, DecryptIfEncrypted, DecryptWithKeys; not plaintext, not after restore)", seen)
	}
}
