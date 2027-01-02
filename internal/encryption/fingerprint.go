package encryption

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
)

// Fingerprint identifies value under the key of version without revealing it.
// Only a holder of that key can test a guess. The same value has unrelated
// fingerprints in two domains.
func Fingerprint(version, domain, value string) (string, error) {
	key, err := ResolveKey(version)
	if err != nil {
		return "", err
	}
	derive := hmac.New(sha256.New, key.Key)
	derive.Write([]byte("crewship fingerprint v1\x00" + domain))
	mac := hmac.New(sha256.New, derive.Sum(nil))
	mac.Write([]byte(value))
	return base64.RawStdEncoding.EncodeToString(mac.Sum(nil)), nil
}
