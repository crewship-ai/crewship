package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/memory"
)

type datasetVaultInput struct {
	step, crew, slot, kind, provider                         string
	value, clientID, clientSecret, authURL, tokenURL, scopes string
}

func datasetVaultInputs() []datasetVaultInput {
	rows := []datasetVaultInput{
		{step: "google-account", crew: "ops", slot: "GOOGLE_API_CREDENTIALS", kind: "SECRET", provider: "GOOGLE"},
		{step: "github", crew: "engineering", slot: "GH_TOKEN", kind: "CLI_TOKEN", provider: "GITHUB"},
		{step: "google-workspace", crew: "ops", slot: "GOOGLE_WORKSPACE_ACCESS_TOKEN", kind: "OAUTH2", provider: "GOOGLE"},
		{step: "linear", crew: "engineering", slot: "LINEAR_ACCESS_TOKEN", kind: "OAUTH2", provider: "LINEAR"},
	}
	if c := seeddata.ResolveGoogleCredential(); c != nil {
		rows[0].value = c.Value
	}
	if c := seeddata.ResolveGitHubCredential(); c != nil {
		rows[1].value = c.Value
	}
	for i := range rows {
		for _, c := range seeddata.ResolveOAuthCredentials() {
			if rows[i].step == c.IntegrationName {
				rows[i].value = c.AccessToken
				if c.OAuthClientID != "" && c.OAuthClientSecret != "" {
					rows[i].clientID, rows[i].clientSecret = c.OAuthClientID, c.OAuthClientSecret
				}
				rows[i].authURL, rows[i].tokenURL = c.OAuthAuthURL, c.OAuthTokenURL
				if c.IntegrationName == "linear" {
					rows[i].scopes = "read"
				} else {
					rows[i].scopes = "https://www.googleapis.com/auth/drive.metadata.readonly"
				}
			}
		}
	}
	return rows
}

type datasetVaultReceipt struct {
	Key                     []byte
	ID, ValueMAC, ClientMAC string
}

func (r datasetVaultReceipt) mac(values ...string) string {
	h := hmac.New(sha256.New, r.Key)
	raw, _ := json.Marshal(values)
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

func vaultReceipt(path string) (datasetVaultReceipt, error) {
	var r datasetVaultReceipt
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		r.Key = make([]byte, 32)
		if _, err := rand.Read(r.Key); err != nil {
			return r, err
		}
		return r, saveVaultReceipt(path, r)
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return r, errors.New("invalid private vault receipt")
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &r) != nil || len(r.Key) != 32 {
		return r, errors.New("invalid private vault receipt")
	}
	return r, nil
}

func saveVaultReceipt(path string, r datasetVaultReceipt) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return memory.WriteFileDurable(path, b, 0600)
}

func seedDatasetVault(c *cli.Client, actor, dir string) ([]datasetStepResult, error) {
	var rows []datasetStepResult
	var failures error
	for _, in := range datasetVaultInputs() {
		row := datasetStepResult{Step: "vault/" + in.step, Status: "SKIP", Detail: "optional credential inputs missing or incomplete"}
		if in.value != "" || in.clientID != "" {
			var err error
			row, err = storeDatasetCredential(c, actor, dir, in)
			if err != nil {
				row.Status = "FAILED"
				row.Detail = err.Error()
				failures = errors.Join(failures, fmt.Errorf("%s: %s", row.Step, row.Detail))
			}
		}
		rows = append(rows, row)
	}
	return rows, failures
}

func storeDatasetCredential(c *cli.Client, actor, dir string, in datasetVaultInput) (datasetStepResult, error) {
	row := datasetStepResult{Step: "vault/" + in.step, Status: "EXISTING"}
	crews, _, err := verifyListCrews(c)
	crew := crews[in.crew]
	if err != nil || crew == "" {
		return row, errors.New("could not verify demo crew")
	}
	path := filepath.Join(dir, "vault-"+in.step+".json")
	r, err := vaultReceipt(path)
	if err != nil {
		return row, errors.New("could not load private ownership receipt")
	}
	name := "demo-full-" + in.step
	purpose := "Full dataset " + in.step + " " + r.mac("purpose")[:24]
	type metadata struct {
		ID, Name, Description, Type, Scope, Provider, Status string
		Actor                                                string   `json:"created_by_actor_id" yaml:"created_by_actor_id"`
		ActorType                                            string   `json:"created_by_actor_type" yaml:"created_by_actor_type"`
		Crews                                                []string `json:"crew_ids" yaml:"crew_ids"`
	}
	var list []metadata
	if teamSeedJSON(c, "GET", credentialsListPath, nil, &list) != nil {
		return row, errors.New("could not list vault metadata")
	}
	id := ""
	for _, v := range list {
		if v.Name != name {
			continue
		}
		if id != "" || v.ID == "" {
			return row, errors.New("ambiguous vault identity")
		}
		id = v.ID
	}
	clientMAC := r.mac(in.clientID, in.clientSecret)
	valueMAC := r.mac(in.value)
	if id == "" {
		if r.ID != "" {
			return row, errors.New("previously owned vault entry absent")
		}
		body := map[string]any{"name": name, "description": purpose, "type": in.kind, "provider": in.provider, "scope": "CREW", "crew_ids": []string{crew}, "value": in.value}
		if in.clientID != "" {
			body["oauth_client_id"], body["oauth_client_secret"] = in.clientID, in.clientSecret
			body["oauth_auth_url"], body["oauth_token_url"], body["oauth_scopes"] = in.authURL, in.tokenURL, in.scopes
		}
		var made metadata
		if teamSeedJSON(c, "POST", "/api/v1/credentials", body, &made) != nil || made.ID == "" {
			return row, errors.New("vault refused credential creation")
		}
		id = made.ID
		r.ID, r.ValueMAC, r.ClientMAC = id, valueMAC, clientMAC
		if saveVaultReceipt(path, r) != nil {
			return row, errors.New("could not persist vault receipt")
		}
		row.Status = "CREATED"
	}
	var current metadata
	resource := "/api/v1/credentials/" + url.PathEscape(id)
	if teamSeedJSON(c, "GET", resource, nil, &current) != nil || current.ID != id || (r.ID != "" && id != r.ID) || current.Actor != actor || current.ActorType != "user" || current.Name != name || current.Description != purpose || current.Type != in.kind || current.Provider != in.provider || current.Scope != "CREW" || !reflect.DeepEqual(current.Crews, []string{crew}) || current.Status == "REVOKED" {
		return row, errors.New("vault ownership, purpose or crew scope differs")
	}
	if r.ClientMAC != "" && clientMAC != r.ClientMAC {
		return row, errors.New("OAuth client registration differs")
	}
	if current.Status != "ACTIVE" && current.Status != "PENDING" {
		return row, errors.New("vault entry has unexpected status")
	}
	if valueMAC != r.ValueMAC && in.value != "" {
		if teamSeedJSON(c, "PATCH", resource, map[string]string{"value": in.value}, nil) != nil {
			return row, errors.New("vault refused token rotation")
		}
		row.Status = "CREATED"
	}
	r.ID, r.ClientMAC = id, clientMAC
	if in.value != "" {
		r.ValueMAC = valueMAC
	}
	if saveVaultReceipt(path, r) != nil {
		return row, errors.New("could not persist vault receipt")
	}
	row.ID = id
	if in.value == "" && current.Status == "PENDING" {
		row.Status = "PREREQ"
		row.Detail = "OAuth client registered; user consent required"
		return row, nil
	}
	if err := ensureVaultBinding(c, id, crew, in.slot); err != nil {
		return row, err
	}
	if in.kind == "SECRET" {
		row.Detail = "account stored and bound to demo crew"
		return row, nil
	}
	if err := verifyDatasetVaultRead(c, in, crew, name); err != nil {
		return row, err
	}
	row.Detail = "crew provider read verified"
	return row, nil
}

func ensureVaultBinding(c *cli.Client, id, crew, slot string) error {
	const path = "/api/v1/credentials/bindings"
	query := url.Values{"scope": {"CREW"}, "crew_id": {crew}, "slot": {slot}}
	type binding struct {
		ID, Scope, Slot string
		Credential      string `json:"credential_id" yaml:"credential_id"`
		Crew            string `json:"crew_id" yaml:"crew_id"`
	}
	read := func() (bool, error) {
		var page struct{ Bindings []binding }
		if teamSeedJSON(c, "GET", path+"?"+query.Encode(), nil, &page) != nil {
			return false, errors.New("could not read vault binding")
		}
		if len(page.Bindings) == 0 {
			return false, nil
		}
		b := page.Bindings[0]
		if len(page.Bindings) != 1 || b.ID == "" || b.Scope != "CREW" || b.Slot != slot || b.Credential != id || b.Crew != crew {
			return false, errors.New("crew slot belongs to another binding")
		}
		return true, nil
	}
	if ok, err := read(); ok || err != nil {
		return err
	}
	if teamSeedJSON(c, "POST", path, map[string]string{"credential_id": id, "crew_id": crew, "scope": "CREW", "slot": slot}, nil) != nil {
		return errors.New("vault refused crew binding")
	}
	if ok, err := read(); !ok || err != nil {
		return errors.New("crew binding unconfirmed")
	}
	return nil
}

// Run the read through the crew-scoped vault resolver. The fixed request and
// the checked definition hash keep human edits from changing its destination.
func verifyDatasetVaultRead(c *cli.Client, in datasetVaultInput, crew, name string) error {
	method, endpoint, field := "GET", "", ""
	switch in.step {
	case "github":
		endpoint, field = "https://api.github.com/user", ".id"
	case "google-workspace":
		endpoint, field = "https://www.googleapis.com/drive/v3/files?pageSize=1&fields=kind", ".kind"
	case "linear":
		method, endpoint, field = "POST", "https://api.linear.app/graphql", ".data.viewer.id"
	default:
		return errors.New("unknown demo service")
	}
	u, _ := url.Parse(endpoint)
	httpStep := map[string]any{"method": method, "url": endpoint, "success_codes": []int{200}, "credential_ref": map[string]string{"type": "name." + name, "inject_as": "bearer"}}
	if in.step == "linear" {
		httpStep["body"] = `{"query":"query { viewer { id } }"}`
	}
	slug := "demo-read-" + in.step
	def := map[string]any{"dsl_version": "1.0", "name": slug, "agentless": true, "egress_targets": []string{u.Hostname()}, "steps": []any{
		map[string]any{"id": "read", "type": "http", "http": httpStep},
		map[string]any{"id": "proof", "type": "transform", "transform": map[string]string{"input": "{{ steps.read.output }}", "expression": field}},
	}}
	root := "/api/v1/workspaces/" + url.PathEscape(c.GetWorkspaceID()) + "/pipelines"
	path := root + "/" + slug
	var record struct {
		ID, Status string
		Crew       string `json:"author_crew_id" yaml:"author_crew_id"`
		Hash       string `json:"definition_hash" yaml:"definition_hash"`
		Definition json.RawMessage
	}
	err := teamSeedJSON(c, "GET", path, nil, &record)
	var status *teamSeedStatusError
	if errors.As(err, &status) && status.status == 404 {
		if teamSeedJSON(c, "POST", root+"/save", map[string]any{"name": slug, "slug": slug, "author_crew_id": crew, "definition": def, "skip_test_gate": true, "skip_governance_gate": true}, nil) != nil {
			return errors.New("could not create demo provider read")
		}
		err = teamSeedJSON(c, "GET", path, nil, &record)
	}
	var expected, actual any
	raw, _ := json.Marshal(def)
	_ = json.Unmarshal(raw, &expected)
	if err != nil || record.ID == "" || record.Status != "active" || record.Crew != crew || len(record.Hash) != 64 || json.Unmarshal(record.Definition, &actual) != nil || !reflect.DeepEqual(actual, expected) {
		return errors.New("provider read routine differs from demo definition")
	}
	var run struct {
		ID             string `json:"run_id" yaml:"run_id"`
		Pipeline       string `json:"pipeline_id" yaml:"pipeline_id"`
		Status, Output string
	}
	if teamSeedJSON(c, "POST", path+"/run", map[string]any{"expected_definition_hash": record.Hash, "queue_if_busy": false}, &run) != nil || run.ID == "" || run.Pipeline != record.ID || run.Status != "COMPLETED" || run.Output == "" || run.Output == "null" {
		return errors.New("crew provider read failed")
	}
	return nil
}
