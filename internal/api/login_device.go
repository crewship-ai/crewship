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

// setLoginDeviceCookie hands the browser that just signed in as userID a
// device cookie: HttpOnly, SameSite=Lax, Secure (with the __Host- prefix)
// over HTTPS, Path=/ so password change sees it too. A failure only means
// the browser is treated as unknown next time, so it is logged, not
// returned.
func setLoginDeviceCookie(w http.ResponseWriter, r *http.Request, v *auth.JWTValidator, userID string, now time.Time) error {
	value, err := v.IssueLoginDevice(userID, now)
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
	src.Device = func(userID string) string {
		for _, name := range []string{loginDeviceCookieSecure, loginDeviceCookie} {
			if c, err := r.Cookie(name); err == nil {
				if id := v.LoginDeviceID(c.Value, userID, now); id != "" {
					return id
				}
			}
		}
		return ""
	}
	return src
}
