package api

import (
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
)

// Login-device cookie plumbing for the lockout (lockout.go rule 1). The
// value format and signature live in auth/device.go.

const (
	loginDeviceCookie       = "crewship-device"
	loginDeviceCookieSecure = "__Host-crewship-device"
)

// setLoginDeviceCookie hands the browser that just proved the password of
// userID a device cookie: HttpOnly, SameSite=Lax, Secure (with the
// __Host- prefix) over HTTPS, Path=/ so password change sees it too. The
// cookie is bound to hashedPassword, the account's stored hash, so it
// stops counting once the password changes; sign-in, password change and
// reset therefore each issue a fresh one. A failure only means the
// browser is treated as unknown next time, so callers log it.
func setLoginDeviceCookie(w http.ResponseWriter, r *http.Request, v *auth.JWTValidator, userID, hashedPassword string, now time.Time) error {
	return setVerifiedLoginDeviceCookie(w, r, v, userID, credentialTag(hashedPassword), now)
}

func setVerifiedLoginDeviceCookie(w http.ResponseWriter, r *http.Request, v *auth.JWTValidator, userID, credential string, now time.Time) error {
	value, err := v.IssueLoginDevice(userID, credential, now)
	if err != nil {
		return err
	}
	name := loginDeviceCookie
	secure := isHTTPS(r)
	if secure {
		name = loginDeviceCookieSecure
	}
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(auth.LoginDeviceTTL.Seconds()),
	})
	return nil
}

// signinOriginFor describes r for the lockout: its client address and, when
// v is set, a lookup of the device cookie it carries for an account.
func signinOriginFor(r *http.Request, v *auth.JWTValidator, now time.Time) signinOrigin {
	src := signinOrigin{IP: extractIP(r)}
	if v == nil {
		return src
	}
	src.Device = func(userID, credential string) string {
		for _, name := range []string{loginDeviceCookieSecure, loginDeviceCookie} {
			if c, err := r.Cookie(name); err == nil {
				if id := v.LoginDeviceID(c.Value, userID, credential, now); id != "" {
					return id
				}
			}
		}
		return ""
	}
	return src
}
