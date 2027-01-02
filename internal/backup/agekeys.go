package backup

import (
	"errors"
	"fmt"
	"strings"

	"filippo.io/age"
)

// Prefixes of the two native age key types. age-keygen from age v1.4 on
// writes post-quantum hybrid keys (ML-KEM-768 + X25519) by default; older
// releases, and `age-keygen -pq=false`, write classic X25519 keys.
const (
	ageRecipientPrefix       = "age1"
	ageHybridRecipientPrefix = "age1pq1"
	ageIdentityPrefix        = "AGE-SECRET-KEY-1"
	ageHybridIdentityPrefix  = "AGE-SECRET-KEY-PQ-1"
)

// ParseRecipient parses one age public key: a classic X25519 key (age1…)
// or a post-quantum hybrid key (age1pq1…). Surrounding whitespace is
// ignored. A private key pasted by mistake is refused without echoing it.
func ParseRecipient(s string) (age.Recipient, error) {
	s = strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(strings.ToUpper(s), "AGE-SECRET-KEY-"):
		return nil, errors.New("that is a PRIVATE age key; give the public key (age1… or age1pq1…)")
	case strings.HasPrefix(s, ageHybridRecipientPrefix):
		r, err := age.ParseHybridRecipient(s)
		if err != nil {
			return nil, fmt.Errorf("not a valid post-quantum age public key (age1pq1…): %w", err)
		}
		return r, nil
	case strings.HasPrefix(s, ageRecipientPrefix):
		// Classic keys stay accepted: existing recipients and plans use them,
		// and age 1.4 has no non-deprecated parser for them.
		r, err := age.ParseX25519Recipient(s) //nolint:staticcheck // SA1019: classic age1… keys must keep working
		if err != nil {
			return nil, fmt.Errorf("not a valid age public key (age1…): %w", err)
		}
		return r, nil
	default:
		return nil, errors.New("not an age public key (age1… or age1pq1…)")
	}
}

// ParseIdentity parses one age secret key: a classic X25519 identity
// (AGE-SECRET-KEY-1…) or a post-quantum hybrid identity
// (AGE-SECRET-KEY-PQ-1…). The key text is never echoed in errors.
func ParseIdentity(s string) (age.Identity, error) {
	s = strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(s, ageHybridIdentityPrefix):
		id, err := age.ParseHybridIdentity(s)
		if err != nil {
			return nil, errors.New("not a valid post-quantum age secret key (AGE-SECRET-KEY-PQ-1…)")
		}
		return id, nil
	case strings.HasPrefix(s, ageIdentityPrefix):
		id, err := age.ParseX25519Identity(s)
		if err != nil {
			return nil, errors.New("not a valid age secret key (AGE-SECRET-KEY-1…)")
		}
		return id, nil
	default:
		return nil, errors.New("not an age secret key (AGE-SECRET-KEY-1… or AGE-SECRET-KEY-PQ-1…)")
	}
}

// IdentityRecipient returns the public key that belongs to a native age
// identity (X25519 or post-quantum hybrid), or false for any other kind
// (a passphrase, a plugin).
func IdentityRecipient(id age.Identity) (age.Recipient, bool) {
	switch v := id.(type) {
	case *age.X25519Identity:
		return v.Recipient(), true
	case *age.HybridIdentity:
		return v.Recipient(), true
	default:
		return nil, false
	}
}

// IdentityString returns the secret-key encoding of a native age identity,
// or false for any other kind.
func IdentityString(id age.Identity) (string, bool) {
	switch v := id.(type) {
	case *age.X25519Identity:
		return v.String(), true
	case *age.HybridIdentity:
		return v.String(), true
	default:
		return "", false
	}
}

// CheckRecipientMix refuses post-quantum and classic recipients in one
// bundle. age refuses the mix itself (a classic recipient would undo the
// post-quantum protection), but with an opaque error from deep inside
// Encrypt; this names the fix. Plan validation calls it too, so a plan that
// mixes the two kinds is refused when it is saved, not at every run.
func CheckRecipientMix(recipients []age.Recipient) error {
	var hybrid, classic bool
	for _, r := range recipients {
		if _, ok := r.(*age.HybridRecipient); ok {
			hybrid = true
		} else {
			classic = true
		}
	}
	if hybrid && classic {
		return errors.New("backup: post-quantum (age1pq1…) and classic (age1…) recipients cannot seal the same bundle; use keys of one kind (generate a classic key with `age-keygen -pq=false`, or post-quantum keys for every recipient)")
	}
	return nil
}
