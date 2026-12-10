package backupplan

import (
	"context"
	"testing"

	"filippo.io/age"
)

// age-keygen from age v1.4 on writes post-quantum hybrid keys (age1pq1…) by
// default; a backup key made that way must be accepted and resolved.
func TestRecipients_AcceptPostQuantumKey(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	key := id.Recipient().String()
	r := Recipient{Name: "pq ops", PublicKey: " " + key + "\n"}
	if err := NormalizeRecipient(&r); err != nil {
		t.Fatalf("post-quantum public key refused: %v", err)
	}
	if r.PublicKey != key {
		t.Fatalf("public key not trimmed: %q", r.PublicKey)
	}
	pqPrivate := Recipient{Name: "oops", PublicKey: id.String()}
	if err := NormalizeRecipient(&pqPrivate); err == nil {
		t.Fatal("a post-quantum PRIVATE key was accepted as a backup key")
	}
	recs, _, err := DBRecipients{}.Resolve(context.Background(), []string{key})
	if err != nil {
		t.Fatalf("resolve post-quantum key: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("resolved %d recipients, want 1", len(recs))
	}
	if _, ok := recs[0].(*age.HybridRecipient); !ok {
		t.Fatalf("resolved %T, want *age.HybridRecipient", recs[0])
	}
}
