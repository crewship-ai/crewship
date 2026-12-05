package sidecar

import (
	"strings"
	"testing"
	"time"
)

// G-03: every tools/call is authorized against crewshipd's current answer.
// None of these tests advances the clock past the snapshot refresh interval:
// a cached snapshot is fresh throughout, so only a per-call fetch refuses.

// gwCallOK makes one successful call so that a fresh snapshot is cached.
func gwCallOK(t *testing.T, h *gwHarness, serverID string) func(msg string) (string, bool) {
	t.Helper()
	cs := h.mustDial(serverID, h.token("agent-a", "run-1"), eraLegacy)
	call := func(msg string) (string, bool) {
		return callText(t, cs, "echo", map[string]any{"msg": msg})
	}
	if text, isErr := call("warm"); isErr {
		t.Fatalf("first call: %s", text)
	}
	return call
}

// Revoking the grant refuses the very next call.
func TestMCPGatewayV1_RevokedGrantRefusesNextCall(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	call := gwCallOK(t, h, "srv-1")

	h.authority.set("agent-a")
	text, isErr := call("after")
	if !isErr || !strings.Contains(text, "not granted") {
		t.Fatalf("revoked grant: %q (isError=%v)", text, isErr)
	}
	if up.calls("echo") != 1 {
		t.Fatalf("revoked call reached the upstream (echo calls %d)", up.calls("echo"))
	}
	recs := h.authority.waitAudit(t, 3) // intent+result of the first call, then the denial
	last := recs[len(recs)-1]
	if last.Status != "denied" || last.ErrorCode != "not_authorized" {
		t.Fatalf("denial audit = %+v", last)
	}
}

// Deleting the binding or disabling the server drops it from crewshipd's
// answer (only enabled servers with a binding are returned); the next call is
// refused while another granted server keeps working.
func TestMCPGatewayV1_RemovedBindingOrDisabledServerRefusesNextCall(t *testing.T) {
	for _, tc := range []string{"binding deleted", "server disabled"} {
		t.Run(tc, func(t *testing.T) {
			h := newGatewayHarness(t)
			up := newFakeMCPUpstream(t, eraModern, true)
			other := bearerSpec("srv-2", up)
			h.authority.set("agent-a", bearerSpec("srv-1", up), other)
			call := gwCallOK(t, h, "srv-1")

			h.authority.set("agent-a", other)
			if text, isErr := call("after"); !isErr || !strings.Contains(text, "not granted") {
				t.Fatalf("%s: %q (isError=%v)", tc, text, isErr)
			}
			if up.calls("echo") != 1 {
				t.Fatalf("%s: call reached the upstream (echo calls %d)", tc, up.calls("echo"))
			}
			cs2 := h.mustDial("srv-2", h.token("agent-a", "run-1"), "")
			if text, isErr := callText(t, cs2, "echo", map[string]any{"msg": "still"}); isErr {
				t.Fatalf("other server: %s", text)
			}
		})
	}
}

// A lease that crewshipd now reports as expired refuses the next call, even
// though the cached snapshot carried a lease still in the future.
func TestMCPGatewayV1_ExpiredLeaseInFreshAnswerRefusesNextCall(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	spec := bearerSpec("srv-1", up)
	spec.LeaseExpiresAt = h.clock.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	h.authority.set("agent-a", spec)
	call := gwCallOK(t, h, "srv-1")

	spec.LeaseExpiresAt = h.clock.Now().Add(-time.Second).UTC().Format(time.RFC3339)
	h.authority.set("agent-a", spec)
	if text, isErr := call("after"); !isErr || !strings.Contains(text, "lease") {
		t.Fatalf("expired lease: %q (isError=%v)", text, isErr)
	}
	if up.calls("echo") != 1 {
		t.Fatalf("expired lease reached the upstream (echo calls %d)", up.calls("echo"))
	}
}

// crewshipd failing on tools/call refuses the call (fail-closed) even though a
// snapshot fetched a moment ago is cached; recovery works on the next call.
func TestMCPGatewayV1_AuthorityFailureRefusesCallDespiteFreshCache(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	call := gwCallOK(t, h, "srv-1")

	h.authority.setFetchFail(true)
	text, isErr := call("down")
	if !isErr || !strings.Contains(text, "authorization") {
		t.Fatalf("crewshipd down: %q (isError=%v), want fail-closed", text, isErr)
	}
	if up.calls("echo") != 1 {
		t.Fatalf("call reached the upstream with crewshipd down (echo calls %d)", up.calls("echo"))
	}
	recs := h.authority.waitAudit(t, 3)
	if last := recs[len(recs)-1]; last.Status != "denied" || last.ErrorCode != "authority_unavailable" {
		t.Fatalf("denial audit = %+v", last)
	}

	h.authority.setFetchFail(false)
	if text, isErr := call("up"); isErr {
		t.Fatalf("after recovery: %s", text)
	}
}

// A valid grant keeps working and each tools/call costs exactly one fetch.
func TestMCPGatewayV1_ValidGrantOneFetchPerCall(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	call := gwCallOK(t, h, "srv-1")
	before := h.authority.fetchCount()
	const n = 5
	for i := 0; i < n; i++ {
		if text, isErr := call("ok"); isErr {
			t.Fatalf("call %d: %s", i, text)
		}
	}
	if got := h.authority.fetchCount() - before; got != n {
		t.Fatalf("fetches for %d calls = %d, want %d", n, got, n)
	}
	if up.calls("echo") != n+1 {
		t.Fatalf("upstream echo calls = %d, want %d", up.calls("echo"), n+1)
	}
}
