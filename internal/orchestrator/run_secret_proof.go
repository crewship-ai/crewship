package orchestrator

import (
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// RunSecretProof fingerprints every credential value a run started with. A
// server that recovers the run's output can tell by it whether it knows all the
// values to mask. The record holds no value.
type RunSecretProof struct {
	KeyVersion string   `json:"key_version,omitempty"`
	Marks      []string `json:"marks,omitempty"`
}

// ProveRunSecrets returns nil when the values cannot be fingerprinted. The
// output of such a run cannot be shown after a restart.
func ProveRunSecrets(req AgentRunRequest) *RunSecretProof {
	values := collectSecretValues(req)
	if len(values) == 0 {
		return &RunSecretProof{}
	}
	version, err := encryption.CurrentKeyVersion()
	if err != nil {
		return nil
	}
	proof := &RunSecretProof{KeyVersion: version}
	for _, value := range values {
		mark, err := encryption.Fingerprint(version, "run-secret:"+req.RunID, value)
		if err != nil {
			return nil
		}
		proof.Marks = append(proof.Marks, mark)
	}
	return proof
}

// coveredBy reports whether values include every value the run started with.
// A missing record proves nothing.
func (p *RunSecretProof) coveredBy(runID string, values []string) bool {
	if p == nil {
		return false
	}
	if len(p.Marks) == 0 {
		return true
	}
	known := make(map[string]bool, len(values))
	for _, value := range values {
		mark, err := encryption.Fingerprint(p.KeyVersion, "run-secret:"+runID, value)
		if err != nil {
			return false
		}
		known[mark] = true
	}
	for _, mark := range p.Marks {
		if !known[mark] {
			return false
		}
	}
	return true
}

// retainedSecretValues are the values to mask in the output of run. A brokered
// GitHub token was replaced by a placeholder, which is a secret of its own.
func (o *Orchestrator) retainedSecretValues(run RunState, credentials []Credential) []string {
	values := collectSecretValues(AgentRunRequest{RunID: run.ID, Credentials: credentials})
	o.mu.RLock()
	ipcToken := o.ipcToken
	o.mu.RUnlock()
	for _, c := range credentials {
		if !brokersGitHub(c) {
			continue
		}
		if placeholder := internaltoken.GitHubPlaceholder(internaltoken.DeriveLLMRouteKey(ipcToken, run.WorkspaceID, run.CrewID), run.AgentID, run.ID, c.ID); placeholder != "" {
			values = append(values, placeholder)
		}
	}
	return values
}
