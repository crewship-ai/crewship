package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
)

func TestPhase2VaultCredentialBoot(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	store := auxStoreFor(t)
	db := openTestDB(t)
	vault := &credLookup{key: "fixture-key"}
	build := func() phase2Evaluators {
		return buildPhase2Evaluators(store.Resolved(), nil, "", "", store, nil, vault.lookup, nil, db, slog.Default())
	}
	if ev := build(); ev.behavior != nil || ev.skillReview != nil {
		t.Fatal("evaluators without any provider should remain unavailable")
	}
	for _, slot := range []string{"behavior", "curator"} {
		setAuxCredential(t, store, slot, "anthropic", "claude-haiku-4-5", "fixture-credential")
	}
	keys := make(chan string, 2)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys <- r.Header.Get("x-api-key")
		io.WriteString(w, `{"content":[{"type":"text","text":"{\"decision\":\"ALLOW\",\"reason\":\"fixture\",\"risk_score\":1}"}]}`)
	}))
	defer fake.Close()
	// The hosted provider fixes its URL. Route its test connection directly
	// to the in-process fixture, preserving the provider's request headers.
	old := http.DefaultTransport
	tr := old.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialTLSContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", fake.Listener.Addr().String())
	}
	http.DefaultTransport = tr
	t.Cleanup(func() { http.DefaultTransport = old })
	ev := build()
	if ev.behavior == nil || ev.skillReview == nil || vault.callCount() != 0 {
		t.Fatal("named vault slots must boot without reading their keys")
	}
	for _, key := range []string{"fixture-key", "rotated-fixture-key"} {
		vault.key = key
		_, err := ev.behavior.Evaluate(context.Background(), gatekeeper.BehaviorReviewRequest{
			WorkspaceID: "ws", CrewID: "crew", AgentName: "agent", ToolName: "fixture",
		})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-keys:
			if got != key {
				t.Fatal("provider received the wrong fixture key")
			}
		default:
			t.Fatal("evaluation did not reach the provider")
		}
	}
}
