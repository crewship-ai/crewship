package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// Claude Code prints a list-price total_cost_usd even on a subscription. That
// money is never charged, so a step must not hand it to the routine's budget.
func TestRunStepSubscriptionCostsNoMoney(t *testing.T) {
	const stream = `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.5,"usage":{"input_tokens":10,"output_tokens":20}}` + "\n"
	for _, tc := range []struct {
		name string
		cred orchestrator.Credential
		fail bool
		cost float64
	}{
		{"subscription", orchestrator.Credential{ID: "login", Provider: "ANTHROPIC", Type: "AI_CLI_TOKEN", PlainValue: "sk-ant-oat01-fixture"}, false, 0},
		{"failed subscription step", orchestrator.Credential{ID: "login", Provider: "ANTHROPIC", Type: "AI_CLI_TOKEN", PlainValue: "sk-ant-oat01-fixture"}, true, 0},
		{"API key", orchestrator.Credential{ID: "key", Provider: "ANTHROPIC", Type: "API_KEY", PlainValue: "sk-ant-api03-fixture"}, false, 0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := stream
			if tc.fail {
				out = strings.Replace(out, `"is_error":false`, `"is_error":true`, 1)
			}
			info := covChatInfo()
			info.Credentials = []orchestrator.Credential{tc.cred}
			r := newOrchRunnerRig(t, &orchCovContainer{preflightSucceeds: true, agentStream: out}, &orchCovResolver{info: info})
			got, err := r.RunStep(context.Background(), AgentStepRequest{WorkspaceID: "ws_cov", AuthorCrewID: "crew_cov", AgentSlug: "cov-agent", Prompt: "hello", TimeoutSec: 30})
			if (err != nil) != tc.fail {
				t.Fatalf("err = %v", err)
			}
			if got.CostUSD != tc.cost || got.TokensIn != 10 || got.TokensOut != 20 {
				t.Fatalf("cost %v, tokens %d/%d", got.CostUSD, got.TokensIn, got.TokensOut)
			}
		})
	}
}
