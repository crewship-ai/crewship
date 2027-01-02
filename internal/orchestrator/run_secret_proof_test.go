package orchestrator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

func TestRunSecretProof(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("ab", 32))
	req := AgentRunRequest{RunID: "run", LocalModelAPIKey: "local-model-key", Credentials: []Credential{{
		PlainValue: "first-secret", GraceToken: "previous-secret", Headers: map[string]string{"X-Key": "header-secret-value"},
		Fields: []CredentialField{{Key: "token", Value: "field-secret", IsSecret: true}, {Key: "region", Value: "eu-west", IsSecret: false}},
	}}}
	all := []string{"first-secret", "previous-secret", "header-secret-value", "field-secret", "local-model-key"}
	proof := ProveRunSecrets(req)
	require.NotNil(t, proof)
	raw, err := json.Marshal(proof)
	require.NoError(t, err)
	for i, secret := range all {
		require.NotContains(t, string(raw), secret)
		missing := append(append([]string{}, all[:i]...), all[i+1:]...)
		require.False(t, proof.coveredBy("run", missing), "without %s", secret)
	}
	require.True(t, proof.coveredBy("run", append(all, "granted-later")))
	require.False(t, proof.coveredBy("other-run", all), "marks belong to one run")

	t.Setenv("ENCRYPTION_KEY", strings.Repeat("cd", 32))
	require.False(t, proof.coveredBy("run", all), "another key proves nothing")
	t.Setenv("ENCRYPTION_KEY", "")
	require.Nil(t, ProveRunSecrets(req), "no key, no proof")
	require.False(t, (*RunSecretProof)(nil).coveredBy("run", all))
	require.True(t, ProveRunSecrets(AgentRunRequest{RunID: "run"}).coveredBy("run", nil), "a run without secrets needs no key")
}

func TestWithheldAnalysisKeepsOnlyCounters(t *testing.T) {
	a := RetainedAnalysis{ErrorMessage: "said something", Metadata: map[string]any{
		"assignment_result": "answer", "session_id": "s", "errors": []string{"text"}, "num_turns": float64(3),
		"usage": map[string]any{"input_tokens": float64(5), "note": "text", "text key": float64(1)},
	}}
	a.Withhold()
	require.Equal(t, map[string]any{"output_withheld": true, "assignment_result": RetainedWithheldMessage, "num_turns": float64(3),
		"usage": map[string]any{"input_tokens": float64(5)}}, a.Metadata)
	require.Equal(t, RetainedWithheldMessage, a.ErrorMessage)
}

// The run record is written after the token was replaced by its placeholder.
func TestRunSecretProofCoversBrokeredGitHubToken(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("ab", 32))
	token := Credential{ID: "cred", Type: "CLI_TOKEN", Provider: "GITHUB", EnvVarName: "GH_TOKEN", PlainValue: "github-secret-value"}
	o := &Orchestrator{ipcToken: "master"}
	brokered := token
	brokered.brokeredValue = token.PlainValue
	brokered.PlainValue = internaltoken.GitHubPlaceholder(internaltoken.DeriveLLMRouteKey("master", "ws", "crew"), "agent", "run", "cred")
	proof := ProveRunSecrets(AgentRunRequest{RunID: "run", Credentials: []Credential{brokered}})
	run := RunState{ID: "run", WorkspaceID: "ws", CrewID: "crew", AgentID: "agent"}
	require.Len(t, proof.Marks, 2)
	require.True(t, proof.coveredBy("run", o.retainedSecretValues(run, []Credential{token})))
}
