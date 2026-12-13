package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/memory"
)

// T-F07 through the HTTP mutation endpoint and the real authorizeRun: the
// permission check sees a healthy lease, and the clock then moves before the
// publication fence (the second authorizeRun call, made once the tempfile is
// durable). A fence with more than the publication margin left publishes and
// records the revision; one inside the margin, or past expiry, is refused
// with 403, publishes nothing and settles the intent.
func TestMemoryMutation_TF07_FenceOnTheLeaseClock(t *testing.T) {
	expires := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	margin := memory.DefaultPublicationLeaseMargin
	for _, c := range []struct {
		name    string
		atFence time.Time
		publish bool
	}{
		{"just outside the margin", expires.Add(-margin - time.Nanosecond), true},
		{"at the margin", expires.Add(-margin), false},
		{"inside the margin, lease not yet expired", expires.Add(-time.Millisecond), false},
		{"after expiry", expires.Add(time.Second), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMemMutFixture(t)
			execOrFatal(t, f.db, `UPDATE work_attempts SET lease_expires_at = ? WHERE run_id = ?`,
				expires.Format(time.RFC3339Nano), memMutRun)

			h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
			healthy := expires.Add(-time.Minute)
			fence := false
			reads := 0
			h.now = func() time.Time {
				reads++
				if fence && reads%2 == 0 {
					return c.atFence
				}
				return healthy
			}
			ih := NewInternalHandler(f.db, memMutMaster, newTestLogger())
			mux := http.NewServeMux()
			mux.Handle("POST /api/v1/internal/memory/mutation", ih.requireInternal(http.HandlerFunc(h.Mutate)))
			f.srv.Close()
			f.srv = httptest.NewServer(mux)
			t.Cleanup(f.srv.Close)

			seeded := f.mustPost(memMutBody(nil))
			if f.onDisk("AGENT.md") != "one\n" {
				t.Fatalf("seed = %q", f.onDisk("AGENT.md"))
			}
			fence, reads = true, 0

			status, out, raw := f.post(f.crewToken(), memMutSlug, memMutBody(map[string]any{
				"operation_id": "op-edge", "content": "two\n",
			}))
			if reads != 2 {
				t.Fatalf("lease read %d times, want 2 (permission check and fence)", reads)
			}
			var state string
			if err := f.db.QueryRow(`SELECT state FROM memory_mutations WHERE operation_id = 'op-edge'`).Scan(&state); err != nil {
				t.Fatalf("intent: %v", err)
			}
			if c.publish {
				if status != http.StatusOK {
					t.Fatalf("status = %d, want 200: %s", status, raw)
				}
				if num(t, out, "revision") != num(t, seeded, "revision")+1 {
					t.Fatalf("revision = %v, want one past the seed's %v", out["revision"], seeded["revision"])
				}
				if f.onDisk("AGENT.md") != "one\ntwo\n" || state != "confirmed" {
					t.Fatalf("file %q, intent %q", f.onDisk("AGENT.md"), state)
				}
				return
			}
			if status != http.StatusForbidden || !strings.Contains(raw, "publication margin") {
				t.Fatalf("status = %d, want 403 for the lease: %s", status, raw)
			}
			if f.onDisk("AGENT.md") != "one\n" || state != "conflicted" {
				t.Fatalf("file %q, intent %q: a refused fence published or left the intent pending", f.onDisk("AGENT.md"), state)
			}
		})
	}
}
