package backup

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"
)

// futureManifestJSON is a manifest a later format could legitimately write:
// a version above this reader, an unknown scope, a field this reader
// requires dropped and another retyped.
func futureManifestJSON(t *testing.T, crewshipVersion string) []byte {
	t.Helper()
	data, err := json.Marshal(newValidManifest())
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	m["format_version"] = FormatVersion + 1
	m["scope"] = "fleet"
	delete(m, "compatible_targets")
	m["created_at"] = 1767225600
	m["crewship_version_at_backup"] = crewshipVersion
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReadManifest_FutureVersionWithUnknownScopeReportsTooNew(t *testing.T) {
	m, err := ReadManifest(futureManifestJSON(t, "9.1.0"))
	if m != nil {
		t.Fatalf("an undecodable future manifest was returned: %+v", m)
	}
	if !errors.Is(err, ErrFormatTooNew) {
		t.Fatalf("err = %v; want ErrFormatTooNew", err)
	}
	if errors.Is(err, ErrInvalidManifest) || errors.Is(err, ErrInvalidScope) {
		t.Fatalf("a newer bundle was reported as invalid: %v", err)
	}
	var tooNew *FormatTooNewError
	if !errors.As(err, &tooNew) || tooNew.Written != FormatVersion+1 {
		t.Fatalf("err = %#v; want *FormatTooNewError for v%d", err, FormatVersion+1)
	}
	for _, want := range []string{
		fmt.Sprintf("v%d", FormatVersion+1),
		fmt.Sprintf("v%d–v%d", MinSupportedFormatVersion, FormatVersion),
		"Crewship 9.1.0",
		"Upgrade Crewship",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	// The same through the bundle reader an operator's restore/inspect uses.
	raw := buildOuterTarZst(t, []struct {
		name string
		body []byte
	}{{manifestFileName, futureManifestJSON(t, "9.1.0")}, {payloadFileName, []byte("p")}})
	if _, _, _, err := ReadBundleStream(bytes.NewReader(raw)); !errors.Is(err, ErrFormatTooNew) || errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("ReadBundleStream: err = %v; want ErrFormatTooNew", err)
	}
}

func TestReadManifest_TooNewDoesNotEchoArbitraryVersionText(t *testing.T) {
	_, err := ReadManifest(futureManifestJSON(t, "1.0\x1b[2J; rm -rf /"))
	if !errors.Is(err, ErrFormatTooNew) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "rm -rf") || !strings.Contains(err.Error(), "a newer Crewship") {
		t.Fatalf("untrusted version text reached the message: %q", err)
	}
}

func TestReadManifest_CurrentVersionStillValidated(t *testing.T) {
	m := newValidManifest()
	m.Scope = "fleet"
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(data); !errors.Is(err, ErrInvalidScope) || errors.Is(err, ErrFormatTooNew) {
		t.Fatalf("err = %v; a current-version manifest with an unknown scope is invalid, not too new", err)
	}
	if _, err := ReadManifest([]byte(`{"format_version":"5"}`)); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("err = %v; a non-numeric format_version is invalid", err)
	}
}

func TestCompatibilityReason_TooNewNamesVersions(t *testing.T) {
	err := CompatibilityReason(FormatVersion + 2)
	var tooNew *FormatTooNewError
	if !errors.As(err, &tooNew) || !errors.Is(err, ErrFormatTooNew) {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("v%d", FormatVersion+2)) || !strings.Contains(err.Error(), fmt.Sprintf("v%d–v%d", MinSupportedFormatVersion, FormatVersion)) {
		t.Fatalf("message does not name both versions: %q", err)
	}
}

func TestUploadFutureFormatReportsTooNew(t *testing.T) {
	source := encryptedUploadFixture(t)
	for _, kind := range []string{"future", "future-unknown-scope"} {
		t.Run(kind, func(t *testing.T) {
			db := openMigratedDBCov(t)
			_, err := ImportUploadedBundle(t.Context(), db, bytes.NewReader(mutateUploadArchive(t, source, kind)), uploadTestOptions(t))
			if !errors.Is(err, ErrUploadInvalid) || !errors.Is(err, ErrFormatTooNew) {
				t.Fatalf("err = %v; want ErrUploadInvalid and ErrFormatTooNew", err)
			}
			if !strings.Contains(err.Error(), "Upgrade Crewship") {
				t.Fatalf("the upload error does not say what to do: %v", err)
			}
		})
	}
}

// setScryptWorkFactor rewrites the work factor in an age scrypt stanza
// ("-> scrypt <salt> <logN>"). The header MAC no longer matches, but age
// checks the factor before deriving anything, which is what is under test.
func setScryptWorkFactor(t *testing.T, ciphertext []byte, logN int) []byte {
	t.Helper()
	var out bytes.Buffer
	sc := bufio.NewReader(bytes.NewReader(ciphertext))
	done := false
	for !done {
		line, err := sc.ReadString('\n')
		if err != nil {
			t.Fatalf("no scrypt stanza: %v", err)
		}
		if f := strings.Fields(line); len(f) == 4 && f[0] == "->" && f[1] == "scrypt" {
			line = fmt.Sprintf("-> scrypt %s %d\n", f[2], logN)
			done = true
		}
		out.WriteString(line)
	}
	rest, _ := io.ReadAll(sc)
	out.Write(rest)
	return out.Bytes()
}

func TestDecryptStreamPassphraseRejectsExcessiveWorkFactor(t *testing.T) {
	if maxPassphraseWorkFactor < passphraseWorkFactorProduction || maxPassphraseWorkFactor >= 22 {
		t.Fatalf("cap %d must admit the production factor %d and stay below age's default 22", maxPassphraseWorkFactor, passphraseWorkFactorProduction)
	}
	var sealed bytes.Buffer
	w, err := EncryptStreamPassphrase(&sealed, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "payload"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	hostile := setScryptWorkFactor(t, sealed.Bytes(), maxPassphraseWorkFactor+1)
	_, err = DecryptStreamPassphrase(bytes.NewReader(hostile), "correct horse")
	if !errors.Is(err, ErrDecryption) || !strings.Contains(err.Error(), "work factor") || !strings.Contains(err.Error(), fmt.Sprint(maxPassphraseWorkFactor)) {
		t.Fatalf("err = %v; want a decryption error naming the work factor cap", err)
	}
	// The untouched bundle still opens.
	r, err := DecryptStreamPassphrase(bytes.NewReader(sealed.Bytes()), "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(r); string(b) != "payload" {
		t.Fatalf("plaintext = %q", b)
	}
}

func TestAgeKeys_PostQuantumAndClassic(t *testing.T) {
	pq, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	classic, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		identity, recipient string
	}{
		{pq.String(), pq.Recipient().String()},
		{classic.String(), classic.Recipient().String()},
	} {
		r, err := ParseRecipient("  " + tc.recipient + "\n")
		if err != nil {
			t.Fatalf("ParseRecipient(%.12s…): %v", tc.recipient, err)
		}
		id, err := ParseIdentity(tc.identity + "\n")
		if err != nil {
			t.Fatalf("ParseIdentity: %v", err)
		}
		back, ok := IdentityRecipient(id)
		if !ok || back.(fmt.Stringer).String() != tc.recipient {
			t.Fatalf("IdentityRecipient does not match the public key")
		}
		if s, ok := IdentityString(id); !ok || s != tc.identity {
			t.Fatal("IdentityString does not round-trip")
		}
		var sealed bytes.Buffer
		w, err := EncryptStream(&sealed, r)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, "secret")
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		plain, err := DecryptStream(&sealed, id)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := io.ReadAll(plain); string(b) != "secret" {
			t.Fatalf("plaintext = %q", b)
		}
	}

	if _, err := ParseRecipient(pq.String()); err == nil || strings.Contains(err.Error(), pq.String()) || !strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("a private key given as recipient: %v", err)
	}
	if _, err := ParseRecipient("age1pq1nope"); err == nil || !strings.Contains(err.Error(), "post-quantum") {
		t.Fatalf("malformed post-quantum key: %v", err)
	}
	if _, err := ParseIdentity("AGE-SECRET-KEY-PQ-1NOPE"); err == nil || strings.Contains(err.Error(), "NOPE") {
		t.Fatalf("malformed identity echoed or accepted: %v", err)
	}
	if _, err := ParseIdentity("ssh-ed25519 AAAA"); err == nil {
		t.Fatal("a non-age identity was accepted")
	}

	_, err = EncryptStream(io.Discard, pq.Recipient(), classic.Recipient())
	if err == nil || !strings.Contains(err.Error(), "post-quantum") || !strings.Contains(err.Error(), "-pq=false") {
		t.Fatalf("mixing post-quantum and classic recipients: %v", err)
	}
}
