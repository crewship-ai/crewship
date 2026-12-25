package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/crewship-ai/crewship/internal/mooring"
	protocolschema "github.com/crewship-ai/crewship/mooring/protocol"
)

// Keep the production Saved cursor, schema and gate-time decision. The callbacks
// stand in for native activation and the authorized socket, neither available
// without the tagged Rust fixture.
func savedHorizonFixture(t *testing.T) (*collaborationHTTPConnection, []collaborationSavedFrame) {
	t.Helper()
	c, _ := savedCatchupFixture(t)
	schema, err := mooring.NewWireSchema(protocolschema.JSON())
	if err != nil {
		t.Fatal(err)
	}
	c.document.manager = &collaborationHTTPManager{schema: schema}
	c.document.ctx = t.Context()
	c.request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ws", nil)
	chain, err := c.savedCatchupPlanLocked()
	if err != nil || len(chain) != 1 {
		t.Fatal("missing saved frame", err)
	}
	chain[0].update.SessionID = "document-session"
	return c, chain
}

func TestMooringSavedHorizon(t *testing.T) {
	for _, remaining := range []time.Duration{250 * time.Millisecond, 250*time.Millisecond - time.Nanosecond, 249 * time.Millisecond, time.Millisecond} {
		t.Run(remaining.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, chain := savedHorizonFixture(t)
				start := time.Now()
				checks, writes, attempts := 0, 0, 0
				ensure := func(context.Context, bool) error {
					checks++
					if !c.mu.TryLock() {
						t.Fatal("gate check under recipient lock")
					}
					defer c.mu.Unlock()
					if checks > 1 {
						if time.Since(start) != remaining {
							t.Fatalf("rotation at %v, expiry %v", time.Since(start), remaining)
						}
						if len(c.document.originals.sources[c].observed) != 1 {
							t.Fatal("observed before delivery")
						}
					}
					return nil
				}
				send := func(_ *http.Request, _ []byte) error {
					attempts++
					if attempts == 1 {
						if _, err := collaborationSendGateTime(time.Since(start), int64(remaining)); err != nil {
							return err
						}
					}
					writes++
					return nil
				}
				if err := c.sendSavedChainWith(t.Context(), chain, ensure, send); err != nil {
					t.Fatalf("Saved rejected with %v remaining before socket write: %v", remaining, err)
				}
				want := 2
				if remaining == 250*time.Millisecond {
					want = 1
				}
				if checks != want || attempts != want || writes != 1 || len(c.document.originals.sources[c].observed) != 2 {
					t.Fatalf("checks=%d attempts=%d writes=%d", checks, attempts, writes)
				}
			})
		})
	}
}
