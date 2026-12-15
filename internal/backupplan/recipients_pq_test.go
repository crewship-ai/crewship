package backupplan

import (
	"context"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"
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

// A plan cannot mix post-quantum and classic keys: age refuses to seal one
// bundle to both, so the mix is refused when the plan is resolved (on save
// and at run start), with a message that names the fix.
func TestRecipients_RefuseMixedPostQuantumAndClassic(t *testing.T) {
	pq, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	classic, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = DBRecipients{}.Resolve(context.Background(), []string{classic.Recipient().String(), pq.Recipient().String()})
	if err == nil || !strings.Contains(err.Error(), "-pq=false") {
		t.Fatalf("mixed plan recipients: err = %v; want a refusal naming age-keygen -pq=false", err)
	}
	other, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := (DBRecipients{}).Resolve(context.Background(), []string{classic.Recipient().String(), other.Recipient().String()}); err != nil {
		t.Fatalf("two classic keys: %v", err)
	}
}
