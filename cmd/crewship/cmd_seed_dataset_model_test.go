package main

import (
	"encoding/json"
	"testing"
)

func TestSeedDatasetCredentialsModelIdentity(t *testing.T) {
	var row datasetModelLogin
	if err := json.Unmarshal([]byte(`{"id":"login","name":"provider","scope":"WORKSPACE","type":"PROVIDER_LOGIN","provider":"ANTHROPIC","created_by_actor_type":"user","created_by_actor_id":"owner","login":{"mode":"subscription","owner_user_id":"owner"}}`), &row); err != nil {
		t.Fatal(err)
	}
	match := func() bool { return row.matches("login", "provider", "owner", "ANTHROPIC", "subscription") }
	if !match() {
		t.Fatal("expected owner login")
	}
	row.Login.Owner = "someone"
	if match() {
		t.Fatal("accepted foreign billing identity")
	}
	row.Login.Owner = "owner"
	row.Scope = "CREW"
	if match() {
		t.Fatal("accepted narrower scope as workspace")
	}
}
