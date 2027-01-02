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

// Second review, #7: nothing carrying the credential reaches the upstream
// before the intent is durable — not even the session's initialize. With the
// spool unwritable the call is refused and the upstream saw no request at all.
func TestMCPGatewayV1_NoUpstreamConnectBeforeIntent(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraLegacy, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	h.s.mcpV1.audit.maxPending = 0 // no room: Intent fails after its wait
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"})
	if !isErr || !strings.Contains(text, "audit") {
		t.Fatalf("call without a durable intent: %q (isError=%v), want refusal", text, isErr)
	}
	if reqs := up.allRequests(); len(reqs) != 0 {
		t.Fatalf("upstream received %d request(s) (first %q) before any intent was recorded", len(reqs), reqs[0].RPCMethod)
	}
}

// Second review, #7: tools/list must not open an upstream session with the
// credential on a cached snapshot. After the grant is revoked, a new run's
// tools/list within the snapshot's lifetime asks crewshipd again, lists
// nothing and sends nothing upstream. (A listing a live session already
// holds is still served from cache: TestMCPGatewayV1_SnapshotRefreshEvery60s.)
func TestMCPGatewayV1_ToolsListConnectNeedsFreshAuthorization(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs1 := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	if names := toolNames(t, cs1); !contains(names, "echo") {
		t.Fatalf("tools/list with a live grant = %v", names)
	}
	sent := len(up.allRequests())
	fetches := h.authority.fetchCount()

	h.authority.set("agent-a") // revoked; the cached snapshot is still fresh
	cs2 := h.mustDial("srv-1", h.token("agent-a", "run-2"), "")
	if names := toolNames(t, cs2); len(names) != 0 {
		t.Fatalf("tools/list for a new run after revocation = %v, want nothing", names)
	}
	if n := len(up.allRequests()); n != sent {
		t.Fatalf("a revoked credential went upstream on a cached snapshot (%d new upstream requests)", n-sent)
	}
	if n := h.authority.fetchCount(); n != fetches+1 {
		t.Fatalf("authority fetches = %d, want %d (one fresh authorization before connecting)", n, fetches+1)
	}

	// The fresh answer also refreshed the cached snapshot, so run-1's open
	// session stops listing the server too, without upstream traffic.
	if names := toolNames(t, cs1); len(names) != 0 {
		t.Fatalf("run-1 still lists a revoked server: %v", names)
	}
	if n := len(up.allRequests()); n != sent {
		t.Fatalf("listing reached the upstream after revocation (%d new requests)", n-sent)
	}
}
