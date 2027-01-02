package backup

import (
	"fmt"
	"io"
	"strings"

	"filippo.io/age"
)

// EncryptionAlgorithm is the string recorded in Manifest.Encryption.Algorithm
// when native encryption is applied. Other values are reserved for future
// schemes; decryptors must refuse anything they do not recognise.
const EncryptionAlgorithm = "age-v1"

// Keep the AGE default in production. TestMain selects a cheaper factor once,
// before any tests or goroutines run; this is never configurable by operators.
var passphraseWorkFactor = 18

// maxPassphraseWorkFactor caps the scrypt work factor a passphrase bundle may
// demand on decrypt. Every Crewship release writes 18; age's own default cap
// (22) lets a hostile bundle make the server allocate about 4 GiB and spend
// seconds of CPU before the passphrase is even checked. 20 leaves headroom
// for one future increase. It is a constant, not passphraseWorkFactor+2,
// because tests lower the write factor but still read production bundles.
const maxPassphraseWorkFactor = 20

// passphraseWorkFactorProduction is the factor releases write, for messages.
const passphraseWorkFactorProduction = 18

func newPassphraseRecipient(passphrase string) (*age.ScryptRecipient, error) {
	r, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return nil, err
	}
	r.SetWorkFactor(passphraseWorkFactor)
	return r, nil
}

// EncryptStream wraps out with an AGE encryptor. The returned WriteCloser
// MUST be closed by the caller to flush the final AGE chunk; failing to
// do so produces a truncated bundle that the decryptor will reject.
//
// At least one recipient must be supplied. Passphrase mode is exposed
// via EncryptStreamPassphrase below.
func EncryptStream(out io.Writer, recipients ...age.Recipient) (io.WriteCloser, error) {
	if len(recipients) == 0 {
		return nil, fmt.Errorf("backup: EncryptStream requires at least one recipient")
	}
	// age requires that ScryptRecipient (passphrase-based) be the sole
	// recipient. Mixing it with X25519 or multiple scrypts is rejected
	// by the library with an opaque error deep inside Wrap; catch that
	// here so callers get a clear message before streaming begins.
	for _, r := range recipients {
		if _, isScrypt := r.(*age.ScryptRecipient); isScrypt && len(recipients) != 1 {
			return nil, fmt.Errorf("backup: passphrase (scrypt) recipient must be the only recipient")
		}
	}
	if err := CheckRecipientMix(recipients); err != nil {
		return nil, err
	}
	w, err := age.Encrypt(out, recipients...)
	if err != nil {
		return nil, fmt.Errorf("backup: init age encryptor: %w", err)
	}
	return w, nil
}

// EncryptStreamPassphrase is a convenience wrapper for the passphrase
// path. Internally it constructs a ScryptRecipient from passphrase and
// calls EncryptStream. The returned WriteCloser MUST be closed.
//
// Passphrase strength is the caller's responsibility — AGE enforces no
// minimum. The CLI layer prompts twice for confirmation and rejects
// blank passphrases before reaching this function.
func EncryptStreamPassphrase(out io.Writer, passphrase string) (io.WriteCloser, error) {
	if passphrase == "" {
		return nil, fmt.Errorf("backup: passphrase must not be empty")
	}
	r, err := newPassphraseRecipient(passphrase)
	if err != nil {
		return nil, fmt.Errorf("backup: init scrypt recipient: %w", err)
	}
	return EncryptStream(out, r)
}

// DecryptStream returns a Reader that streams plaintext from in. At
// least one identity must be supplied and match one of the AGE
// recipients the bundle was encrypted to. Wrong/missing identity
// surfaces ErrDecryption.
func DecryptStream(in io.Reader, identities ...age.Identity) (io.Reader, error) {
	if len(identities) == 0 {
		return nil, fmt.Errorf("backup: DecryptStream requires at least one identity")
	}
	r, err := age.Decrypt(in, identities...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecryption, err)
	}
	return r, nil
}

// DecryptStreamPassphrase is the passphrase counterpart to
// EncryptStreamPassphrase.
func DecryptStreamPassphrase(in io.Reader, passphrase string) (io.Reader, error) {
	if passphrase == "" {
		return nil, fmt.Errorf("backup: passphrase must not be empty")
	}
	id, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return nil, fmt.Errorf("backup: init scrypt identity: %w", err)
	}
	id.SetMaxWorkFactor(maxPassphraseWorkFactor)
	r, err := DecryptStream(in, id)
	if err != nil && strings.Contains(err.Error(), "work factor too large") {
		return nil, fmt.Errorf("%w (Crewship writes passphrase bundles with scrypt work factor %d and opens them up to %d; this bundle demands more and was not written by Crewship)",
			err, passphraseWorkFactorProduction, maxPassphraseWorkFactor)
	}
	return r, err
}
