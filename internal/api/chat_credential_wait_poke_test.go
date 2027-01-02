package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCredentialWaitPokeOnlyOnSuccess(t *testing.T) {
	r := &Router{}
	pokes := 0
	r.SetCredentialWaitPoker(func() { pokes++ })
	ok := r.pokeCredentialWaitsAfter(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) })
	implicit := r.pokeCredentialWaitsAfter(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) })
	failed := r.pokeCredentialWaitsAfter(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusBadRequest)
	})
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	ok(httptest.NewRecorder(), req)
	implicit(httptest.NewRecorder(), req)
	failed(httptest.NewRecorder(), req)
	if pokes != 2 {
		t.Fatalf("%d pokes, want 2 (only the successful mutations)", pokes)
	}
	// A handler that writes nothing answers 200 too.
	silent := r.pokeCredentialWaitsAfter(func(http.ResponseWriter, *http.Request) {})
	silent(httptest.NewRecorder(), req)
	if pokes != 3 {
		t.Fatalf("%d pokes after a silent 200, want 3", pokes)
	}
	// The body reaches the client unchanged through the recorder.
	rr := httptest.NewRecorder()
	implicit(rr, req)
	if rr.Body.String() != "{}" || rr.Code != http.StatusOK {
		t.Fatalf("body %q code %d", rr.Body.String(), rr.Code)
	}
	pokes = 2
	r.SetCredentialWaitPoker(nil)
	ok(httptest.NewRecorder(), req)
	if pokes != 2 {
		t.Fatal("poked after the poker was removed")
	}
}

func TestCredentialMutationRoute(t *testing.T) {
	for pattern, want := range map[string]bool{
		"/api/v1/crews/{crewId}/credentials":                  true,
		"/api/v1/agents/{agentId}/credentials":                true,
		"/api/v1/agents/{agentId}/credentials/{assignmentId}": true,
		"/api/v1/credentials/{id}":                            true,
		"/api/v1/provider-logins/{provider}/complete":         true,
		"/api/v1/oauth/{provider}/start":                      true,
		"/api/v1/chats/{chatId}/steer":                        false,
		"/api/v1/agents/{agentId}/skills":                     false,
	} {
		if got := credentialMutationRoute(pattern); got != want {
			t.Errorf("%s: %v, want %v", pattern, got, want)
		}
	}
}
