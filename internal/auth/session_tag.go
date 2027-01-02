package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
)

// Session tags let a page say which session it was opened under.
//
// All tabs of a browser share one set of cookies, so a page can still show one
// session while its requests already carry another. The page sends the tag it
// got with the session, and the server refuses a request whose tag does not
// match the session the cookie names.
//
// A tag is not a credential: it grants nothing, it can only make a request
// refused. It names the session, not the account, so two sign-ins of one
// account differ, and a refresh of the same session keeps its tag. It does not
// reveal the session id. The key comes from NEXTAUTH_SECRET alone, so every
// replica gives the same tag, also after a restart.

// saltSessionTag is the HKDF salt for the session tag key. A change of the tag
// format needs a new version here.
const saltSessionTag = "crewship.session-tag.v1"

// SessionTag returns the tag of session sid, or "" when there is no session.
func (v *JWTValidator) SessionTag(sid string) string {
	if v == nil || len(v.sessionTagKey) == 0 || sid == "" {
		return ""
	}
	m := hmac.New(sha256.New, v.sessionTagKey)
	m.Write([]byte(sid))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// IsSessionTag reports, in constant time, whether tag names session sid.
func (v *JWTValidator) IsSessionTag(tag, sid string) bool {
	want := v.SessionTag(sid)
	return want != "" && hmac.Equal([]byte(tag), []byte(want))
}
