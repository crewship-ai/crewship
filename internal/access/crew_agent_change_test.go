package access

import (
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

const (
	joinCrew   = `INSERT INTO agents(id,workspace_id,crew_id,name,slug,agent_role) VALUES('c','w','crew','C','access-c','AGENT')`
	deleteB    = `UPDATE agents SET deleted_at='now' WHERE id='b'`
	restoreB   = `UPDATE agents SET deleted_at=NULL WHERE id='b'`
	deleteA    = `UPDATE agents SET deleted_at='now' WHERE id='a'`
	restoreA   = `UPDATE agents SET deleted_at=NULL WHERE id='a'`
	otherCrew  = `INSERT INTO crews(id,workspace_id,name,slug) VALUES('elsewhere','w','Elsewhere','elsewhere')`
	moveB      = `UPDATE agents SET crew_id='elsewhere' WHERE id='b'`
	returnB    = `UPDATE agents SET crew_id='crew' WHERE id='b'`
	eraseB     = `DELETE FROM agents WHERE id='b'`
	eraseTrash = `UPDATE agents SET deleted_at='now' WHERE id='b'; DELETE FROM agents WHERE id='b'`
)

func apply(t *testing.T, s Store, query string) {
	t.Helper()
	if _, err := s.DB.ExecContext(t.Context(), query); err != nil {
		t.Fatal(err)
	}
}

// A change to one agent of a crew is no reason to end a guest's work with
// another one. What did end must stay ended when the agent comes back.
func TestGuestWorkEndsOnlyWithAnAgentItUses(t *testing.T) {
	runB := Right{"agent", "b", "run"}
	for name, tc := range map[string]struct {
		uses    []Right // beside agent A
		change  string
		ends    bool
		restore string
	}{
		"another agent joins":                {nil, joinCrew, false, ""},
		"another agent is deleted":           {nil, deleteB, false, restoreB},
		"another agent moves":                {nil, moveB, false, returnB},
		"another agent is erased":            {nil, eraseB, false, ""},
		"another agent is erased from trash": {nil, eraseTrash, false, ""},
		"its agent is deleted":               {nil, deleteA, true, restoreA},
		"an agent joins a routine's crew":    {[]Right{runB}, joinCrew, false, ""},
		"a routine's agent is deleted":       {[]Right{runB}, deleteB, true, restoreB},
		"a routine's agent moves":            {[]Right{runB}, moveB, true, returnB},
		"a routine's agent is erased":        {[]Right{runB}, eraseB, true, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,agent_role) VALUES('b','w','crew','B','access-b','AGENT')`},
	} {
		t.Run(name, func(t *testing.T) {
			s := fixture(t)
			apply(t, s, otherCrew)
			policy(t, s, "h1", Right{"crew", "crew", "use"})
			// A guest routine rests on a completed attempt, a chat on a live one.
			origin, first, err := s.Admit(t.Context(), "h1", "w", "a", "c1", "", tc.uses)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.CompleteAttempt(t.Context(), origin); err != nil {
				t.Fatal(err)
			}
			running, _, err := s.Admit(t.Context(), "h1", "w", "a", "c1", "", tc.uses)
			if err != nil {
				t.Fatal(err)
			}
			verify := func(when string) {
				t.Helper()
				if _, err := s.Resolve(t.Context(), running); tc.ends != errors.Is(err, ErrDenied) || (!tc.ends && err != nil) {
					t.Errorf("%s: running work: %v, want it ended: %v", when, err, tc.ends)
				}
				var usable bool
				if err := s.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM access_attempts a JOIN workspace_members wm ON wm.id=a.member_id AND wm.access_revision=a.member_revision WHERE a.id=? AND a.revoked_at IS NULL)`, first.ID).Scan(&usable); err != nil {
					t.Fatal(err)
				}
				if usable == tc.ends {
					t.Errorf("%s: a routine could go on from the completed attempt: %v, want %v", when, usable, !tc.ends)
				}
			}
			apply(t, s, tc.change)
			verify("after the change")
			if tc.restore != "" {
				apply(t, s, tc.restore)
				verify("after the agent came back")
			}
		})
	}
}

// Another guest's work with the same crew is fenced by its own agents only.
func TestDeletedAgentEndsTheWorkOfEveryGuestWhoUsesIt(t *testing.T) {
	s := fixture(t)
	policy(t, s, "h1", Right{"crew", "crew", "use"})
	policy(t, s, "h2", Right{"crew", "crew", "use"})
	apply(t, s, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('b2','w','b','h2','private')`)
	one, _, err := s.Admit(t.Context(), "h1", "w", "a", "c1", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	two, _, err := s.Admit(t.Context(), "h2", "w", "b", "b2", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	apply(t, s, deleteB)
	apply(t, s, restoreB)
	if _, err = s.Resolve(t.Context(), one); err != nil {
		t.Errorf("work with another agent ended: %v", err)
	}
	if _, err = s.Resolve(t.Context(), two); !errors.Is(err, ErrDenied) {
		t.Errorf("work with the deleted agent goes on: %v", err)
	}
}

// A member who may manage the crew chats under a receipt, not an attempt.
func TestCrewManagerChatGoesOnWhenAnotherAgentChanges(t *testing.T) {
	for name, tc := range map[string]struct {
		change string
		ends   bool
	}{
		"another agent joins":      {joinCrew, false},
		"another agent is deleted": {deleteB, false},
		"another agent is erased":  {eraseB, false},
		"its agent is deleted":     {deleteA, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := fixture(t)
			m, err := s.Membership(t.Context(), "h1", "w")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.Replace(t.Context(), "owner", "h1", "w", "trusted", m, []Right{{"crew", "crew", "manage"}}); err != nil {
				t.Fatal(err)
			}
			receipt, err := chataudience.CaptureTrusted(t.Context(), s.DB, "c1", "h1", nil)
			if err != nil || receipt == nil {
				t.Fatalf("no receipt: %v", err)
			}
			apply(t, s, tc.change)
			live, err := chataudience.CaptureTrusted(t.Context(), s.DB, "c1", "h1", receipt)
			if err != nil {
				t.Fatal(err)
			}
			if (live == nil) != tc.ends {
				t.Errorf("chat goes on: %v, want %v", live != nil, !tc.ends)
			}
		})
	}
}
