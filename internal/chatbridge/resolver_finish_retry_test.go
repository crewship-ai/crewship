package chatbridge

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// The outcome of a chat turn is sent again after a passing failure, because the
// chat is blocked without it. Nothing else is, and neither is a refusal.
func TestFinishOfAChatTurnIsRetried(t *testing.T) {
	old := finishRetryDelays
	finishRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { finishRetryDelays = old })
	for _, tc := range []struct {
		name, phase string
		fail        int32
		code        int
		calls       int32
		ok          bool
	}{
		{"passing failure", "finish", 2, 503, 3, true},
		{"lasting failure", "finish", 9, 500, 3, false},
		{"refusal", "finish", 9, 409, 1, false},
		{"heartbeat", "heartbeat", 9, 503, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) <= tc.fail {
					w.WriteHeader(tc.code)
				}
			}))
			defer server.Close()
			ctx := context.WithValue(t.Context(), hostChatProofKey{}, &hostChatProof{Phase: tc.phase})
			err := NewIPCResolver(server.URL, "synthetic", slog.Default()).UpdateRun(ctx, "run", "COMPLETED", nil, nil, nil)
			if (err == nil) != tc.ok || calls.Load() != tc.calls {
				t.Fatalf("err=%v calls=%d, want ok=%v calls=%d", err, calls.Load(), tc.ok, tc.calls)
			}
		})
	}
}
