package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const proposalMetadata = `{"name":"REDIS_URL","type":"SECRET","security_level":3,"value":"redis-secret"}`

// resolveState is everything a decision on a credential proposal moves.
type resolveState struct {
	escalation, credential, inbox string
	deleted                       bool
	approvedBy                    string
	decisionEvents                int
}

func (f supplyFixture) resolveState(t *testing.T, escID, credID string) resolveState {
	t.Helper()
	var s resolveState
	if err := f.h.db.QueryRow(`SELECT status FROM escalations WHERE id = ?`, escID).Scan(&s.escalation); err != nil {
		t.Fatalf("escalation: %v", err)
	}
	if err := f.h.db.QueryRow(`SELECT status, deleted_at IS NOT NULL, COALESCE(approved_by_user_id, '') FROM credentials WHERE id = ?`, credID).
		Scan(&s.credential, &s.deleted, &s.approvedBy); err != nil {
		t.Fatalf("credential: %v", err)
	}
	if err := f.h.db.QueryRow(`SELECT state FROM inbox_items WHERE kind = 'escalation' AND source_id = ?`, escID).Scan(&s.inbox); err != nil {
		t.Fatalf("inbox: %v", err)
	}
	if err := f.h.db.QueryRow(`SELECT COUNT(*) FROM credential_audit WHERE credential_id = ? AND event_type IN (?, ?)`,
		credID, string(AuditEventApproved), string(AuditEventRejected)).Scan(&s.decisionEvents); err != nil {
		t.Fatalf("audit: %v", err)
	}
	return s
}

// A decision whose credential half fails leaves the question open, tells
// nobody it was answered, and can be made again.
func TestResolveCredentialEscalation_FailureRollsBackAndCanBeRetried(t *testing.T) {
	blockers := map[string]string{
		"credential write": `CREATE TRIGGER block_resolve BEFORE UPDATE ON credentials BEGIN SELECT RAISE(ABORT, 'blocked'); END`,
		"audit write":      `CREATE TRIGGER block_resolve BEFORE INSERT ON credential_audit BEGIN SELECT RAISE(ABORT, 'blocked'); END`,
	}
	for _, action := range []string{"approve", "reject"} {
		for name, blocker := range blockers {
			t.Run(action+"/"+name, func(t *testing.T) {
				f := newSupplyFixture(t)
				escID, credID := f.ask(t, proposalMetadata)
				before := f.resolveState(t, escID, credID)
				waiter := f.h.registerEscalationWaiter(escID)
				journaled := len(f.journal.entries)

				execOrFatal(t, f.h.db, blocker)
				if rr := f.resolve(t, escID, map[string]any{"action": action}); rr.Code != http.StatusInternalServerError {
					t.Fatalf("status = %d, want 500; body=%s", rr.Code, rr.Body.String())
				}
				if got := f.resolveState(t, escID, credID); got != before {
					t.Errorf("state after a failed decision = %+v, want unchanged %+v", got, before)
				}
				select {
				case res := <-waiter:
					t.Errorf("agent was told %+v for a decision that did not commit", res)
				default:
				}
				if len(f.journal.entries) != journaled {
					t.Error("journal records a decision that did not commit")
				}

				execOrFatal(t, f.h.db, `DROP TRIGGER block_resolve`)
				if rr := f.resolve(t, escID, map[string]any{"action": action}); rr.Code != http.StatusOK {
					t.Fatalf("retry status = %d, want 200; body=%s", rr.Code, rr.Body.String())
				}
				want := resolveState{escalation: "RESOLVED", credential: "ACTIVE", inbox: "resolved", approvedBy: f.userID, decisionEvents: 1}
				if action == "reject" {
					want = resolveState{escalation: "RESOLVED", credential: "REJECTED", inbox: "resolved", deleted: true, decisionEvents: 1}
				}
				if got := f.resolveState(t, escID, credID); got != want {
					t.Errorf("state after retry = %+v, want %+v", got, want)
				}
				select {
				case res := <-waiter:
					if res.Action != action {
						t.Errorf("agent was told %q, want %q", res.Action, action)
					}
				default:
					t.Error("agent was not told about the committed decision")
				}
			})
		}
	}
}

// When the proposal is no longer waiting for approval, approving must not
// report success, and rejecting closes the question without touching a
// credential somebody else has since decided about.
func TestResolveCredentialEscalation_CredentialNoLongerPending(t *testing.T) {
	for name, tc := range map[string]struct {
		change   string
		wantNote bool
	}{
		"deleted": {`UPDATE credentials SET deleted_at = '2026-01-01T00:00:00Z' WHERE id = ?`, false},
		"active":  {`UPDATE credentials SET status = 'ACTIVE' WHERE id = ?`, true},
		"revoked": {`UPDATE credentials SET status = 'REVOKED' WHERE id = ?`, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSupplyFixture(t)
			enableAutoLease(t, f.h.db, f.wsID, 900)
			escID, credID := f.ask(t, proposalMetadata)
			execOrFatal(t, f.h.db, tc.change, credID)
			before := f.resolveState(t, escID, credID)

			if rr := f.resolve(t, escID, map[string]any{"action": "approve"}); rr.Code != http.StatusConflict {
				t.Fatalf("approve status = %d, want 409; body=%s", rr.Code, rr.Body.String())
			}
			if got := f.resolveState(t, escID, credID); got != before {
				t.Errorf("state after refused approve = %+v, want unchanged %+v", got, before)
			}

			rr := f.resolve(t, escID, map[string]any{"action": "reject"})
			if rr.Code != http.StatusOK {
				t.Fatalf("reject status = %d, want 200; body=%s", rr.Code, rr.Body.String())
			}
			if got := strings.Contains(rr.Body.String(), `"note"`); got != tc.wantNote {
				t.Errorf("reject response has note = %v, want %v; body=%s", got, tc.wantNote, rr.Body.String())
			}
			want := before
			want.escalation, want.inbox = "RESOLVED", "resolved"
			if got := f.resolveState(t, escID, credID); got != want {
				t.Errorf("state after reject = %+v, want %+v", got, want)
			}
			var grants int
			if err := f.h.db.QueryRow(`SELECT COUNT(*) FROM agent_credentials WHERE credential_id = ?`, credID).Scan(&grants); err != nil || grants != 0 {
				t.Errorf("grants = %d (err=%v), want 0", grants, err)
			}
		})
	}
}

// The decision holds the only connection for its transaction: anything inside
// it that reached back into the pool would wait for itself.
func TestResolveCredentialEscalation_WorksOnASingleConnection(t *testing.T) {
	f := newSupplyFixture(t)
	enableAutoLease(t, f.h.db, f.wsID, 900)
	escID, credID := f.ask(t, proposalMetadata)
	f.h.db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req := httptest.NewRequest("PATCH", "/", jsonBody(map[string]any{"action": "approve"})).WithContext(ctx)
	req.SetPathValue("escalationId", escID)
	rr := httptest.NewRecorder()
	f.h.ResolveEscalation(rr, withWorkspaceUser(req, f.userID, f.wsID, "OWNER"))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var leased int
	if err := f.h.db.QueryRow(`SELECT COUNT(*) FROM agent_credentials WHERE credential_id = ? AND agent_id = ? AND expires_at IS NOT NULL`,
		credID, f.agentID).Scan(&leased); err != nil || leased != 1 {
		t.Errorf("leased grants = %d (err=%v), want 1", leased, err)
	}
}
