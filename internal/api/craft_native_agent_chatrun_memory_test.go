package api

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A run that a human message bound to artifacts (artifact_run_scope) learns
// nothing from them: the server refuses its memory writes, whatever the agent
// was offered. Learning from a Sheet stays off until its owner decides it.
func TestChatRunWithArtifactsWritesNoMemory(t *testing.T) {
	for name, attach := range map[string]bool{"with a Sheet": true, "without artifacts": false} {
		t.Run(name, func(t *testing.T) {
			s := newChatRunScenario(t, true)
			s.send("what is in the sheet", attach)
			run := s.resolver.runID
			h := NewMemoryMutationHandler(s.f.rig.db, storageDir(t), storageDir(t), newTestLogger(), s.f.pages.artifactMasterToken)
			generation, err := h.attemptGeneration(t.Context(), run)
			if err != nil {
				t.Fatalf("the chat run has no memory attempt: %v", err)
			}
			err = h.authorizeRun(s.f.a.WorkspaceID, s.f.a.AgentID, run, generation)(t.Context())
			if attach && !errors.Is(err, errMemoryArtifactRun) {
				t.Fatalf("a run bound to a Sheet may write memory: %v", err)
			}
			if !attach && err != nil {
				t.Fatalf("an ordinary chat run is refused memory: %v", err)
			}
		})
	}
}

// Nor does it feed learning when it ends: UpdateRun asks artifactScopedRun
// before the outcome verdict (whose summary the consolidator reads) and the
// post-run consolidation, and skips both for such a run.
func TestChatRunWithArtifactsFeedsNoLearningWhenItEnds(t *testing.T) {
	for name, attach := range map[string]bool{"with a Sheet": true, "without artifacts": false} {
		t.Run(name, func(t *testing.T) {
			s := newChatRunScenario(t, true)
			s.send("what is in the sheet", attach)
			scoped, err := artifactScopedRun(t.Context(), s.f.rig.db, s.resolver.runID)
			if err != nil || scoped != attach {
				t.Fatalf("scoped %v %v, attached %v", scoped, err, attach)
			}
		})
	}
	// An unknown run is not scoped; a closed database is an error, never "not scoped".
	s := newChatRunScenario(t, true)
	if scoped, err := artifactScopedRun(t.Context(), s.f.rig.db, "no-such-run"); err != nil || scoped {
		t.Fatalf("unknown run: %v %v", scoped, err)
	}
}

// A run without a person that may reach artifacts, and a chat run that opened
// one through standing access, write no memory and feed no learning. A chat
// whose agent merely holds a grant keeps both.
func TestRunsThatReachArtifactsLearnNothing(t *testing.T) {
	setup := func(t *testing.T) (*runScopeRig, func(run string) error, func(run string) int) {
		g := newRunScopeRig(t)
		g.standing(t, "learn-standing", g.f.a.AgentID, "read", g.f.a.HumanUserID)
		h := NewMemoryMutationHandler(g.f.rig.db, storageDir(t), storageDir(t), newTestLogger(), g.f.pages.artifactMasterToken)
		write := func(run string) error {
			generation, err := h.attemptGeneration(t.Context(), run)
			if err != nil {
				t.Fatal(err)
			}
			return h.authorizeRun(g.f.a.WorkspaceID, g.f.a.AgentID, run, generation)(t.Context())
		}
		ends := func(run string) int {
			writer := journal.NewWriter(g.f.rig.db, newTestLogger(), journal.WriterOptions{ChainKey: []byte(artifactRunChainKey), FlushSize: 1})
			t.Cleanup(func() { _ = writer.Close() })
			runs, trigger := NewInternalHandler(g.f.rig.db, unattendedRunMaster, newTestLogger()), &fakeTrigger{}
			runs.SetJournal(writer)
			runs.SetPostRunTrigger(trigger)
			req := httptest.NewRequest("PATCH", "/", strings.NewReader(`{"status":"COMPLETED"}`))
			req.SetPathValue("runId", run)
			w := httptest.NewRecorder()
			runs.UpdateRun(w, req)
			if w.Code != 200 {
				t.Fatalf("end run: %d %s", w.Code, w.Body)
			}
			return int(trigger.calls.Load())
		}
		return g, write, ends
	}
	t.Run("without a person", func(t *testing.T) {
		g, write, ends := setup(t)
		g.unattended(t, "learn-run", g.f.a.AgentID, "SCHEDULED")
		if err := write("learn-run"); !errors.Is(err, errMemoryArtifactRun) {
			t.Fatalf("may write memory: %v", err)
		}
		if n := ends("learn-run"); n != 0 {
			t.Fatal("feeds learning")
		}
	})
	t.Run("a chat that opened one", func(t *testing.T) {
		g, write, ends := setup(t)
		g.start(t)
		if err := write(g.f.a.RunID); err != nil {
			t.Fatalf("refused before it opened anything: %v", err)
		}
		if w := g.tool("artifact_versions", "learn-standing", `{}`); w.Code != 200 {
			t.Fatalf("open: %d %s", w.Code, w.Body)
		}
		if err := write(g.f.a.RunID); !errors.Is(err, errMemoryArtifactRun) {
			t.Fatalf("may write memory: %v", err)
		}
		if n := ends(g.f.a.RunID); n != 0 {
			t.Fatal("feeds learning")
		}
	})
	// The next message of a chat reads what an earlier run said there. A person may
	// have it saved; nothing is learned from it on its own.
	t.Run("a later message of that chat", func(t *testing.T) {
		g, write, ends := setup(t)
		g.start(t)
		if w := g.tool("artifact_versions", "learn-standing", `{}`); w.Code != 200 {
			t.Fatalf("open: %d %s", w.Code, w.Body)
		}
		later := g.nextMessage(t)
		if err := write(later); err != nil {
			t.Fatalf("refused what a person asked for: %v", err)
		}
		if blocked, err := ArtifactLearningBlocked(t.Context(), g.f.rig.db, later); err != nil || !blocked {
			t.Fatalf("the agent is told to save on its own: %v %v", blocked, err)
		}
		if n := ends(later); n != 0 {
			t.Fatal("feeds learning")
		}
	})
	t.Run("a later message after an attachment", func(t *testing.T) {
		g, write, ends := setup(t)
		g.start(t, "ref-own")
		later := g.nextMessage(t)
		if err := write(later); err != nil {
			t.Fatalf("refused what a person asked for: %v", err)
		}
		if blocked, err := ArtifactLearningBlocked(t.Context(), g.f.rig.db, later); err != nil || !blocked {
			t.Fatalf("the agent is told to save on its own: %v %v", blocked, err)
		}
		if n := ends(later); n != 0 {
			t.Fatal("feeds learning")
		}
	})
	t.Run("a chat that opened none", func(t *testing.T) {
		g, write, ends := setup(t)
		g.start(t)
		if err := write(g.f.a.RunID); err != nil {
			t.Fatalf("refused memory: %v", err)
		}
		if blocked, err := ArtifactLearningBlocked(t.Context(), g.f.rig.db, g.f.a.RunID); err != nil || blocked {
			t.Fatalf("the agent is told to save only on request: %v %v", blocked, err)
		}
		if n := ends(g.f.a.RunID); n != 1 {
			t.Fatalf("fed learning %d times, want 1", n)
		}
	})
}

// nextMessage is the person's next message in the fixture's chat, with nothing
// attached, and the run it starts.
func (g *runScopeRig) nextMessage(t *testing.T) string {
	t.Helper()
	mustExec(t, g.f.rig.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES('next-message',?,?,'user','and remember this',?,?)`,
		g.f.a.ChatID, g.f.a.AgentID, tsformat.Format(time.Now()), g.f.a.HumanUserID)
	if code := artifactRefsStartRun(t, g.f, "next-run", "next-message"); code != 201 {
		t.Fatalf("next run start: %d", code)
	}
	return "next-run"
}
