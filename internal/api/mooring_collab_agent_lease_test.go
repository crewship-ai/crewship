package api

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// The server renews a working run's lease all the time. What an agent was
// admitted with must follow the lease as it is now, not as it was at the first
// call: otherwise it could no longer write a minute into its work.
//
// Nor does the person's session end it by running out. Signing out does.
func TestCollaborationAgentWritesAfterItsFirstLease(t *testing.T) {
	for name, tc := range map[string]struct{ renewed, expires, signsOut, writes bool }{
		"renewed":                              {renewed: true, writes: true},
		"lost":                                 {},
		"the session expired":                  {renewed: true, expires: true, writes: true},
		"signed out":                           {renewed: true, signsOut: true},
		"signed out after the session expired": {renewed: true, expires: true, signsOut: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, source := originalSessionFixture(t)
			sessionEnds := time.Now().Add(3 * time.Second).UTC()
			if tc.expires {
				source.ExpiresAt = sessionEnds.Format(time.RFC3339Nano)
				mustExec(t, f.rig.db, `UPDATE user_sessions SET expires_at=? WHERE id=?`, source.ExpiresAt, source.ID)
				if err := f.rig.db.QueryRow(`SELECT CAST(authority_revision AS TEXT) FROM users WHERE id=?`, source.UserID).Scan(&source.UserAuthorityRevision); err != nil {
					t.Fatal(err)
				}
			}
			x := newCollaborationAgentTestFixtureForPrincipal(t, f, source)
			handle := x.attach(t, x.prepare(t))
			lease := func(until time.Time) {
				t.Helper()
				mustExec(t, x.f.rig.db, `UPDATE work_attempts SET lease_expires_at=? WHERE run_id=?`, tsformat.Format(until), x.f.a.RunID)
			}
			first := time.Now().Add(2 * time.Second)
			lease(first)
			stamp, err := collaborationHumanLifecycleStamp(x.fence)
			if err != nil {
				t.Fatal(err)
			}
			h := &collaborationHumanRegistry{lifecycle: stamp, bindingID: "test-binding", runtime: &mooring.Runtime{}, pages: x.f.pages, fence: x.fence, clock: x.clock, scope: x.key}
			registry, err := newCollaborationSubmissionRegistry(h)
			if err != nil {
				t.Fatal(err)
			}
			binding, _ := h.storeBinding()
			request := x.request()
			seal := func(change string) error {
				return registry.run(request.Context(), binding, func(ctx context.Context) error {
					participant, err := registry.admitAgent(ctx, request, x.store, handle)
					if err != nil {
						return err
					}
					return registry.sealAgent(ctx, request, participant, []mooring.BatchChange{submissionTestChange(t, x.key, change, x.workID, participant.id)})
				})
			}
			if err := seal("first_change"); err != nil {
				t.Fatalf("first change: %v", err)
			}
			if tc.renewed {
				lease(time.Now().Add(time.Minute))
			}
			time.Sleep(time.Until(first) + 50*time.Millisecond)
			if tc.expires {
				time.Sleep(time.Until(sessionEnds) + 50*time.Millisecond)
			}
			if tc.signsOut {
				mustExec(t, f.rig.db, `UPDATE user_sessions SET revoked_at=? WHERE id=?`, tsformat.Format(time.Now()), source.ID)
			}
			if err := seal("later_change"); (err == nil) != tc.writes {
				t.Errorf("later change: %v", err)
			}
		})
	}
}
