package convert

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
)

// writeSealedListing writes a v1 bundle whose payload is sealed to sealTo
// while its (unauthenticated) manifest lists `listed` — what someone able
// to edit a stored bundle can produce without any key.
func writeSealedListing(t *testing.T, path string, sealTo []age.Recipient, listed []string) {
	t.Helper()
	var sealed bytes.Buffer
	sum, _, err := backup.SealPayload(&sealed, bytes.NewReader(v1Payload(t)), backup.WriteBundleOptions{Recipients: sealTo})
	if err != nil {
		t.Fatal(err)
	}
	m := manifestAt(1)
	m.Encryption = backup.Encryption{Enabled: true, Algorithm: backup.EncryptionAlgorithm, Recipients: listed}
	m.Checksums.PayloadSHA256 = sum
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := backup.WriteBundleStream(f, m, &sealed, int64(sealed.Len())); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestConvert_RefusesManifestRecipientsNotMatchingOpener(t *testing.T) {
	ctx := context.Background()
	operator := newIdentity(t)
	attacker := newIdentity(t)

	for name, listed := range map[string][]string{
		"forged extra recipient":       {operator.Recipient().String(), attacker.Recipient().String()},
		"forged replacement recipient": {attacker.Recipient().String()},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.tar.zst")
			writeSealedListing(t, src, []age.Recipient{operator.Recipient()}, listed)
			out := filepath.Join(dir, "out.tar.zst")
			_, err := Convert(ctx, Options{BundlePath: src, OutPath: out, Identities: []age.Identity{operator}})
			if !errors.Is(err, ErrUnconfirmedRecipients) || !errors.Is(err, ErrNoOutputKey) {
				t.Fatalf("err = %v; want ErrUnconfirmedRecipients and ErrNoOutputKey", err)
			}
			if !strings.Contains(err.Error(), "--recipient") {
				t.Errorf("the refusal must name the fix: %v", err)
			}
			if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
				t.Fatal("a refused conversion wrote the output")
			}
		})
	}

	t.Run("listing that matches the opener reseals to the opener only", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.tar.zst")
		writeSealedListing(t, src, []age.Recipient{operator.Recipient()}, []string{operator.Recipient().String(), operator.Recipient().String()})
		out := filepath.Join(dir, "out.tar.zst")
		rep, err := Convert(ctx, Options{BundlePath: src, OutPath: out, Identities: []age.Identity{operator}})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rep.Encryption, operator.Recipient().String()) || !strings.Contains(rep.Encryption, "opened the source") {
			t.Errorf("report encryption = %q", rep.Encryption)
		}
		m, _ := readConverted(t, out, operator)
		if !slices.Equal(m.Encryption.Recipients, []string{operator.Recipient().String()}) {
			t.Errorf("converted manifest recipients = %v", m.Encryption.Recipients)
		}
	})

	t.Run("explicit recipient overrides a forged listing", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.tar.zst")
		writeSealedListing(t, src, []age.Recipient{operator.Recipient()}, []string{attacker.Recipient().String()})
		out := filepath.Join(dir, "out.tar.zst")
		if _, err := Convert(ctx, Options{BundlePath: src, OutPath: out, Identities: []age.Identity{operator}, Recipients: []age.Recipient{operator.Recipient()}}); err != nil {
			t.Fatal(err)
		}
		s, err := openBundle(out)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := decryptPayload(s.payload, s.manifest, Options{Identities: []age.Identity{attacker}}); !errors.Is(err, backup.ErrDecryption) {
			t.Fatalf("the key only the forged manifest named opens the converted bundle: %v", err)
		}
	})
}

func TestConvert_RefusesPlaintextSourceUnlessAllowed(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "plain.tar.zst")
	writeBundle(t, src, manifestAt(1), v1Payload(t), backup.WriteBundleOptions{NoEncrypt: true})
	id := newIdentity(t)
	out := filepath.Join(dir, "out.tar.zst")
	if _, err := Convert(context.Background(), Options{BundlePath: src, OutPath: out, Recipients: []age.Recipient{id.Recipient()}}); !errors.Is(err, ErrPlaintextSource) || !strings.Contains(err.Error(), "--allow-plaintext-source") {
		t.Fatalf("err = %v; want ErrPlaintextSource naming the flag", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("a refused plaintext source wrote the output")
	}
	if _, err := Convert(context.Background(), Options{BundlePath: src, OutPath: out, Recipients: []age.Recipient{id.Recipient()}, AllowPlaintextSource: true}); err != nil {
		t.Fatalf("an explicitly allowed legacy plaintext source: %v", err)
	}
	if m, _ := readConverted(t, out, id); !m.Encryption.Enabled {
		t.Fatal("the converted bundle must be encrypted")
	}
}

// age-keygen from age v1.4 on writes post-quantum hybrid keys by default.
func TestConvert_PostQuantumIdentityOpensAndReseals(t *testing.T) {
	pq, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "pq.key")
	if err := os.WriteFile(keyFile, []byte("# created: test\n"+pq.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ids, err := ParseIdentityFile(keyFile)
	if err != nil {
		t.Fatalf("post-quantum identity file: %v", err)
	}
	rs, err := ParseRecipients([]string{" " + pq.Recipient().String() + " "})
	if err != nil {
		t.Fatalf("post-quantum recipient: %v", err)
	}
	src := filepath.Join(dir, "src.tar.zst")
	writeSealedListing(t, src, rs, []string{pq.Recipient().String()})
	out := filepath.Join(dir, "out.tar.zst")
	if _, err := Convert(context.Background(), Options{BundlePath: src, OutPath: out, Identities: ids}); err != nil {
		t.Fatalf("convert a post-quantum bundle: %v", err)
	}
	m, _ := readConverted(t, out, pq)
	if !slices.Equal(m.Encryption.Recipients, []string{pq.Recipient().String()}) {
		t.Errorf("converted manifest recipients = %v", m.Encryption.Recipients)
	}
}
