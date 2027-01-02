package api

import (
	"net/http/httptest"
	"testing"
)

// TestCallerUserIDFromRequest_PrefersContext: when AuthMiddleware
// has put a user on the context, that wins over any incoming
// X-Caller-User-Id header. Prevents a malicious client from spoofing
// another user's id on a JWT-authed call by also setting the header.
func TestCallerUserIDFromRequest_PrefersContext(t *testing.T) {
	r := httptest.NewRequest("POST", "/x", nil)
	r.Header.Set("X-Caller-User-Id", "spoofed-user-id")
	r = r.WithContext(withUser(r.Context(), &AuthUser{ID: "real-user-id"}))

	if got := CallerUserIDFromRequest(r, "ws-1"); got != "real-user-id" {
		t.Errorf("got %q, want context to win over header", got)
	}
}

// TestCallerUserIDFromRequest_HeaderNeedsASignature: on an internal request the
// header names a person only when it is signed for this workspace and this id.
func TestCallerUserIDFromRequest_HeaderNeedsASignature(t *testing.T) {
	r := httptest.NewRequest("POST", "/x", nil)
	stampSignedCaller(r, forgedTestMaster, "ws-1", "ludmila-id")
	if got := CallerUserIDFromRequest(r, "ws-1"); got != "ludmila-id" {
		t.Errorf("signed: got %q, want ludmila-id", got)
	}
	if got := CallerUserIDFromRequest(r, "ws-2"); got != "" {
		t.Errorf("signed for another workspace: got %q", got)
	}
	r.Header.Set("X-Caller-User-Id", "somebody-else")
	if got := CallerUserIDFromRequest(r, "ws-1"); got != "" {
		t.Errorf("signature of another id: got %q", got)
	}
	r.Header.Del("X-Caller-Signature")
	if got := CallerUserIDFromRequest(r, "ws-1"); got != "" {
		t.Errorf("unsigned: got %q", got)
	}
}

// TestCallerUserIDFromRequest_EmptyWhenAutonomous: no context user,
// no header. The handler reads empty and routes to the autonomy
// check path. Asserting this explicitly because a future helper
// regression could silently break the dual-path semantics.
func TestCallerUserIDFromRequest_EmptyWhenAutonomous(t *testing.T) {
	r := httptest.NewRequest("POST", "/x", nil)
	if got := CallerUserIDFromRequest(r, "ws-1"); got != "" {
		t.Errorf("got %q, want empty for autonomous-agent call", got)
	}
}

// TestCallerUserIDFromRequest_EmptyContextUserFallsToHeader: a
// context with an *AuthUser whose ID is empty (e.g. partially
// initialized state) shouldn't override a signed header. The
// header is the lower-priority but explicit signal; defense against
// the AuthUser-but-no-id edge.
func TestCallerUserIDFromRequest_EmptyContextUserFallsToHeader(t *testing.T) {
	r := httptest.NewRequest("POST", "/x", nil)
	stampSignedCaller(r, forgedTestMaster, "ws-1", "header-id")
	r = r.WithContext(withUser(r.Context(), &AuthUser{ID: ""}))

	if got := CallerUserIDFromRequest(r, "ws-1"); got != "header-id" {
		t.Errorf("got %q, want header to win when context user has empty ID", got)
	}
}

// TestCallerSourceFromRequest_PassthroughString: header value is
// returned verbatim. No validation against a closed enum — the
// field is intentionally open so a new surface can land without
// coordinated rollout.
func TestCallerSourceFromRequest_PassthroughString(t *testing.T) {
	cases := []string{
		CallerSourceChatUI,
		CallerSourceCLIRepl,
		"mobile-app", // future surface
		"",           // empty for autonomous / direct JWT
	}
	for _, want := range cases {
		t.Run(want, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/x", nil)
			if want != "" {
				r.Header.Set("X-Caller-Source", want)
			}
			if got := CallerSourceFromRequest(r); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}
