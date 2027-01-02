package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Login-device cookies (OWASP "device cookies" against targeted lockout).
//
// After a successful sign-in the browser receives a cookie that names a
// random device id and is bound, by HMAC, to the account that signed in.
// A later sign-in attempt for that account that carries a valid cookie
// comes from a browser that has proven the password before, so the
// account-wide brute-force throttle does not apply to it; only that
// device's own failure count does. Someone guessing passwords has no such
// cookie for the account, so they cannot lock its owner out of devices
// the owner already used.
//
// The cookie is not a credential: it never authenticates anything on its
// own, and the password is still checked on every attempt. It is also
// bound to the password the account had when it was issued (an opaque
// credential version the caller supplies), so changing or resetting the
// password retires every device cookie of the account at once.

// saltLoginDevice is the HKDF salt for the device cookie key.
const saltLoginDevice = "crewship.login-device"

// LoginDeviceTTL is how long a device cookie is honoured after the
// sign-in that issued it.
const LoginDeviceTTL = 90 * 24 * time.Hour

// IssueLoginDevice returns a fresh device cookie value for userID at
// credential version credential, valid until now+LoginDeviceTTL.
func (v *JWTValidator) IssueLoginDevice(userID, credential string, now time.Time) (string, error) {
	if userID == "" || credential == "" {
		return "", errors.New("login device requires a user and credential version")
	}
	if v == nil || len(v.deviceKey) == 0 {
		return "", errors.New("login device key not configured")
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	exp := strconv.FormatInt(now.Add(LoginDeviceTTL).Unix(), 10)
	return id + "." + exp + "." + v.loginDeviceMAC(userID, credential, id, exp), nil
}

// LoginDeviceID returns the device id of value when it is a well-formed,
// unexpired device cookie issued for userID at credential version
// credential, and "" otherwise.
func (v *JWTValidator) LoginDeviceID(value, userID, credential string, now time.Time) string {
	if v == nil || len(v.deviceKey) == 0 || value == "" || userID == "" || credential == "" {
		return ""
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 || parts[0] == "" {
		return ""
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || !now.Before(time.Unix(exp, 0)) {
		return ""
	}
	want := v.loginDeviceMAC(userID, credential, parts[0], parts[1])
	if !hmac.Equal([]byte(want), []byte(parts[2])) {
		return ""
	}
	return parts[0]
}

func (v *JWTValidator) loginDeviceMAC(userID, credential, id, exp string) string {
	m := hmac.New(sha256.New, v.deviceKey)
	m.Write([]byte("v2\x00" + userID + "\x00" + credential + "\x00" + id + "\x00" + exp))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}
