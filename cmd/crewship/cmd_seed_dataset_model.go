package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
)

// The bootstrap installation already has an owner-attributed provider login.
// Verify its identity and delivery mode before granting it to a demo agent.
type datasetModelLogin struct {
	ID        string `json:"id" yaml:"id"`
	Name      string `json:"name" yaml:"name"`
	Scope     string `json:"scope" yaml:"scope"`
	Type      string `json:"type" yaml:"type"`
	Provider  string `json:"provider" yaml:"provider"`
	Creator   string `json:"created_by_actor_id" yaml:"created_by_actor_id"`
	ActorType string `json:"created_by_actor_type" yaml:"created_by_actor_type"`
	Login     *struct {
		Mode  string `json:"mode" yaml:"mode"`
		Owner string `json:"owner_user_id" yaml:"owner_user_id"`
	} `json:"login" yaml:"login"`
}

func (c datasetModelLogin) matches(id, name, owner, provider, mode string) bool {
	return id != "" && c.ID == id && c.Name == name && c.Scope == "WORKSPACE" && c.Type == "PROVIDER_LOGIN" && c.Provider == provider && c.ActorType == "user" && c.Creator == owner && c.Login != nil && c.Login.Owner == owner && c.Login.Mode == mode
}

func seedDatasetModel(client *cli.Client, owner string) (bool, error) {
	def, err := resolveSeedCodexLogin()
	if err != nil {
		return false, errors.New("invalid model login")
	}
	adapter := "CODEX_CLI"
	if def == nil {
		if os.Getenv("SEED_ANTHROPIC_API_KEY") == "" {
			return false, errors.New("model login missing")
		}
		d := seeddata.ResolveAnthropicCredential()
		d.Name = "anthropic-api-key"
		d.Type = "PROVIDER_LOGIN"
		d.Mode = "api_key"
		if strings.HasPrefix(d.Value, "sk-ant-oat") {
			d.Mode = "subscription"
		}
		def = &d
		adapter = "CLAUDE_CODE"
	}
	var entries []datasetModelLogin
	if err := teamSeedJSON(client, "GET", credentialsListPath, nil, &entries); err != nil {
		return false, err
	}
	var id string
	for _, c := range entries {
		if c.Name == def.Name {
			if id != "" {
				return false, errors.New("ambiguous model login")
			}
			id = c.ID
		}
	}
	changed := false
	if id == "" {
		var created struct {
			ID string `json:"id" yaml:"id"`
		}
		if err := teamSeedJSON(client, "POST", "/api/v1/credentials", map[string]string{"name": def.Name, "type": def.Type, "provider": def.Provider, "mode": def.Mode, "scope": "WORKSPACE", "value": def.Value}, &created); err != nil {
			return false, errors.New("provider login creation failed")
		}
		id = created.ID
		changed = true
	}
	var cred datasetModelLogin
	if err := teamSeedJSON(client, "GET", "/api/v1/credentials/"+url.PathEscape(id), nil, &cred); err != nil || !cred.matches(id, def.Name, owner, def.Provider, def.Mode) {
		return changed, errors.New("model login identity, scope, owner or delivery mode differs")
	}
	agents, err := tourListBySlug(client, "/api/v1/agents?limit=500")
	if err != nil {
		return changed, err
	}
	for _, fixture := range seeddata.ActiveAgents() {
		if fixture.CLIAdapter != "CLAUDE_CODE" {
			continue
		}
		agentID := agents[fixture.Slug]
		path := "/api/v1/agents/" + url.PathEscape(agentID)
		var a datasetAgentDetail
		if err := teamSeedJSON(client, "GET", path, nil, &a); err != nil {
			return changed, err
		}
		if a.ID != agentID || a.Slug != fixture.Slug || a.Creator != owner || a.Workspace != client.GetWorkspaceID() || a.Crew == nil || a.Crew.Slug != fixture.CrewSlug || a.CLIAdapter != adapter || a.LLMProvider != def.Provider {
			return changed, fmt.Errorf("demo agent %s identity or model differs", fixture.Slug)
		}
		if a.PaysWith != nil {
			if a.PaysWith.CredentialID != id {
				return changed, fmt.Errorf("demo agent %s has a different payer", fixture.Slug)
			}
			continue
		}
		if err := teamSeedJSON(client, "POST", path+"/credentials", map[string]string{"credential_id": id, "env_var_name": def.EnvVarName}, nil); err != nil {
			return changed, fmt.Errorf("cannot grant model login to %s", fixture.Slug)
		}
		var verify AgentDetailResponse
		if err := teamSeedJSON(client, "GET", path, nil, &verify); err != nil || verify.PaysWith == nil || verify.PaysWith.CredentialID != id {
			return changed, fmt.Errorf("model delivery unconfirmed for %s", fixture.Slug)
		}
		changed = true
	}
	return changed, nil
}

// datasetAgentDetail is the agent record the team seed verifies; it is named so
// the YAML key-parity guard can cover the machine contract it embeds.
type datasetAgentDetail struct {
	AgentDetailResponse `json:",inline" yaml:",inline"`
	Workspace           string `json:"workspace_id" yaml:"workspace_id"`
	Creator             string `json:"created_by_user_id" yaml:"created_by_user_id"`
}
