package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/keeper/behaviorhook"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
	"github.com/crewship-ai/crewship/internal/llm"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/policy"
)

type askedProvider struct {
	fanoutCannedProvider
	asked string
}

func (p *askedProvider) Complete(ctx context.Context, r llm.Request) (*llm.Response, error) {
	b, _ := json.Marshal(r)
	p.asked = string(b)
	return p.fanoutCannedProvider.Complete(ctx, r)
}

// The check after a tool call bills the agent by its ID and names it to the model.
// An event carries only the ID, and the model used to be told that instead.
func TestSampledCallIsBilledToTheAgentAndNamesIt(t *testing.T) {
	for _, verdict := range []string{"ALLOW", "WARN", "DENY"} {
		t.Run(verdict, func(t *testing.T) {
			_, db := fanoutFixture(t, "guided", "block", `{"decision":"ALLOW","reason":"first","risk":1}`)
			if _, err := db.Exec(`DELETE FROM keeper_requests; DELETE FROM inbox_items; DELETE FROM cost_ledger`); err != nil {
				t.Fatal(err)
			}
			logger := slog.New(slog.DiscardHandler)
			model := &askedProvider{fanoutCannedProvider: fanoutCannedProvider{content: `{"decision":"` + verdict + `","reason":"because","risk":4}`}}
			jr := &allEntriesJournal{}
			ev := gatekeeper.NewBehaviorEvaluator(gatekeeper.New(llm.Middleware(model, jr, db), "judge", logger), logger)
			prev := behaviorhook.Get()
			t.Cleanup(func() { behaviorhook.Set(prev) })
			registerBehaviorHook(ev, policy.NewResolver(db), db, logger)
			newPostToolCallObserver(logger, jr, db).
				withRecorder(api.NewKeeperPhase2Handler(db, "tok", policy.NewResolver(db), nil, ev, nil, nil, logger)).
				Observe(orchestrator.ToolCallObservation{WorkspaceID: "ws1", CrewID: "cr1", AgentID: "agent-a", ToolName: "shell_exec"})

			if got := behaviorDecision(t, db); got != verdict {
				t.Errorf("decision %s, want %s", got, verdict)
			}
			var billed string
			if err := db.QueryRow(`SELECT COALESCE(crew_id,'')||'/'||COALESCE(agent_id,'') FROM cost_ledger`).Scan(&billed); err != nil || billed != "cr1/agent-a" {
				t.Errorf("billed to %q: %v", billed, err)
			}
			var about, card string
			if err := db.QueryRow(`SELECT COALESCE(r.requesting_agent_id,''),COALESCE((SELECT title FROM inbox_items WHERE source_id=r.id),'') FROM keeper_requests r`).Scan(&about, &card); err != nil || about != "agent-a" {
				t.Errorf("the record is about %q: %v", about, err)
			}
			if verdict != "ALLOW" && card != "Behavior monitor: Agent A on shell_exec ("+verdict+")" {
				t.Errorf("the card says %q", card)
			}
			if !strings.Contains(model.asked, "Agent A") || strings.Contains(model.asked, "agent-a") {
				t.Errorf("the model was told the wrong name: %.600s", model.asked)
			}
		})
	}
}
