package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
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

func TestMooringSavedHorizonWaiting(t *testing.T) {
	for _, mode := range []string{"renew", "rotate", "revoked", "checkpoint", "disconnect", "pump", "document", "request", "short-again"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, chain := savedHorizonFixture(t)
				ctx, stopPump := context.WithCancel(t.Context())
				defer stopPump()
				doc, stopDoc := context.WithCancel(t.Context())
				defer stopDoc()
				c.document.ctx = doc
				request, stopRequest := context.WithCancel(t.Context())
				defer stopRequest()
				c.request = c.request.WithContext(request)
				c.lastDeliveryNonce = "first"
				checks, attempts, writes := 0, 0, 0
				start := time.Now()
				ensure := func(context.Context, bool) error {
					checks++
					if checks == 2 && mode == "revoked" {
						return errCollaborationRecipientDenied
					}
					return nil
				}
				send := func(_ *http.Request, _ []byte) error {
					attempts++
					if attempts == 1 || mode == "short-again" {
						_, err := collaborationSendGateTime(0, int64(249*time.Millisecond))
						return err
					}
					writes++
					return nil
				}
				done := make(chan error, 1)
				go func() { done <- c.sendSavedChainWith(ctx, chain, ensure, send) }()
				synctest.Wait()
				if !c.deliveryMu.TryLock() {
					t.Fatal("delivery lock held during wait")
				}
				if !c.mu.TryLock() {
					t.Fatal("recipient lock held during wait")
				}
				if !c.document.originals.mu.TryLock() {
					t.Fatal("cursor lock held during wait")
				}
				if len(c.document.originals.sources[c].observed) != 1 || attempts != 1 || writes != 0 || c.savedWake.Load() == nil {
					t.Fatal("frame did not wait before write and observe")
				}
				c.document.originals.mu.Unlock()
				c.deliveryRenewedLocked("first")
				c.mu.Unlock()
				c.deliveryMu.Unlock()
				synctest.Wait()
				if checks != 1 {
					t.Fatal("duplicate renewal woke delivery")
				}
				wantChecks, wantAttempts, wantWrites, wantObserved := 1, 1, 0, 1
				var wantErr error
				switch mode {
				case "pump":
					stopPump()
					wantErr = context.Canceled
				case "document":
					stopDoc()
					wantErr = context.Canceled
				case "request":
					stopRequest()
					wantErr = context.Canceled
				case "disconnect":
					c.beginSocketTeardown()
				default:
					c.mu.Lock()
					wantChecks = 2
					switch mode {
					case "renew":
						wantAttempts, wantWrites, wantObserved = 2, 1, 2
					case "short-again":
						wantAttempts = 2
						wantErr = errCollaborationHTTP
					case "checkpoint":
						if err := c.document.originals.observe(c, chain[0].observed); err != nil {
							t.Fatal(err)
						}
						wantObserved = 2
					case "rotate":
						c.transition = &collaborationGateTransition{ready: make(chan struct{})}
						wantChecks = 1
					}
					if mode != "rotate" {
						c.deliveryRenewedLocked("second")
					}
					c.mu.Unlock()
				}
				err := <-done
				if !errors.Is(err, wantErr) || checks != wantChecks || attempts != wantAttempts || writes != wantWrites || len(c.document.originals.sources[c].observed) != wantObserved {
					t.Fatalf("checks=%d attempts=%d writes=%d error=%v", checks, attempts, writes, err)
				}
				elapsed := time.Since(start)
				if mode == "rotate" {
					if elapsed != 249*time.Millisecond {
						t.Fatalf("rotation wait %v", elapsed)
					}
					// Joined owns the remaining catch-up. A repeated trigger must not duplicate it.
					c.transition = nil
					for range 2 {
						if err := c.sendSavedChainWith(ctx, chain, ensure, send); err != nil {
							t.Fatal(err)
						}
					}
					if writes != 1 {
						t.Fatalf("writes after Joined=%d", writes)
					}
				} else if elapsed != 0 {
					t.Fatalf("missed early wake, elapsed %v", elapsed)
				}
			})
		})
	}
}

func TestMooringSavedHorizonOnlyBeforeWrite(t *testing.T) {
	for _, mode := range []string{"expired", "crossed", "owner", "credential", "transport", "generic"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, chain := savedHorizonFixture(t)
				start := time.Now()
				checks, attempts, writes := 0, 0, 0
				ensure := func(context.Context, bool) error { checks++; return nil }
				failure := errCollaborationHTTP
				if mode == "transport" {
					failure = errors.New("uncertain write")
				}
				if mode == "credential" {
					failure = errCollaborationAdmissionHorizon
				}
				send := func(_ *http.Request, _ []byte) error {
					attempts++
					if attempts == 1 {
						switch mode {
						case "expired", "crossed":
							now := time.Second
							if mode == "crossed" {
								now += time.Nanosecond
							}
							check, err := collaborationSendGateTime(now, int64(time.Second))
							if check != "send_gate_expired" {
								t.Fatal(check)
							}
							return err
						case "transport":
							writes++
						}
						return failure
					}
					writes++
					return nil
				}
				err := c.sendSavedChainWith(t.Context(), chain, ensure, send)
				if mode == "expired" || mode == "crossed" {
					if err != nil || checks != 2 || attempts != 2 || writes != 1 || time.Since(start) != 0 {
						t.Fatalf("missing immediate requalification: %d %d %d %v", checks, attempts, writes, err)
					}
				} else if err != failure || checks != 1 || attempts != 1 || len(c.document.originals.sources[c].observed) != 1 {
					t.Fatalf("retried or observed failed send: %d %d %v", checks, attempts, err)
				}
			})
		})
	}
}

// Exercise cursor ownership across two recipients and repeated DATA triggers.
// The tagged test checks the actual private receipts and native replay.
func TestMooringSavedHorizonOrderedRecipients(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, chain := savedHorizonFixture(t)
		peer := &collaborationHTTPConnection{document: c.document, request: c.request, ref: "peer"}
		l := c.document.originals
		if err := l.observe(peer, l.sources[c].observed["0"]); err != nil {
			t.Fatal(err)
		}
		second := chain[0]
		second.update.RequestID = "actor-update:2"
		second.update.FromRevision = "1"
		second.update.ToRevision = "2"
		second.observed.revision = "2"
		chain = append(chain, second)
		var writes []string
		first := true
		for _, recipient := range []*collaborationHTTPConnection{c, peer, c, peer} {
			err := recipient.sendSavedChainWith(t.Context(), chain, func(context.Context, bool) error { return nil }, func(_ *http.Request, raw []byte) error {
				if first {
					first = false
					_, err := collaborationSendGateTime(0, int64(time.Millisecond))
					return err
				}
				var frame struct {
					Revision string `json:"to_revision"`
				}
				if err := json.Unmarshal(raw, &frame); err != nil {
					return err
				}
				writes = append(writes, recipient.ref+":"+frame.Revision)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(writes, []string{"connection:1", "connection:2", "peer:1", "peer:2"}) {
			t.Fatal(writes)
		}
	})
}

func TestMooringSavedHorizonTeardownWithoutLocks(t *testing.T) {
	c, _ := savedHorizonFixture(t)
	c.deliveryMu.Lock()
	defer c.deliveryMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	wake := make(chan struct{})
	c.savedWake.Store(&wake)
	go c.beginSocketTeardown()
	select {
	case <-wake:
	case <-time.After(2 * time.Second):
		t.Fatal("teardown waited for writer")
	}
	c.beginSocketTeardown()
	c.deliveryRenewedLocked("new")
}

func TestMooringSavedHorizonBlockedWrite(t *testing.T) {
	c, chain := savedHorizonFixture(t)
	c.document.ctx, c.document.cancel = context.WithCancel(t.Context())
	defer c.document.cancel()
	writer, peer := net.Pipe()
	defer writer.Close()
	defer peer.Close()
	entered := make(chan struct{})
	result := make(chan error, 1)
	attempts := 0
	go func() {
		result <- c.sendSavedChainWith(t.Context(), chain, func(context.Context, bool) error { return nil }, func(_ *http.Request, raw []byte) error {
			attempts++
			if attempts == 1 {
				close(entered)
			}
			if err := writer.SetWriteDeadline(time.Now().Add(collaborationHTTPSendDeadline)); err != nil {
				return err
			}
			_, err := writer.Write(raw)
			return err
		})
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatal("write skipped", err)
	case <-time.After(2 * time.Second):
		t.Fatal("write never started")
	}
	done := make(chan struct{}, 2)
	go func() { c.close(); done <- struct{}{} }()
	go func() { c.document.cancel(); c.close(); done <- struct{}{} }()
	timeout := time.After(3 * time.Second)
	select {
	case err := <-result:
		if !errors.Is(err, os.ErrDeadlineExceeded) || attempts != 1 {
			t.Fatal(err, attempts)
		}
	case <-timeout:
		t.Fatal("writer stuck")
	}
	for range 2 {
		select {
		case <-done:
		case <-timeout:
			t.Fatal("close stuck")
		}
	}
	if !c.closed || len(c.document.originals.sources[c].observed) != 1 {
		t.Fatal("failed write advanced cursor or close incomplete")
	}
}
