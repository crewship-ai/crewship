package main

import "testing"

func TestDatasetKeeperDeniedNeedsBothCredentialRequests(t *testing.T) {
	denied := func(step string) datasetStepResult {
		return datasetStepResult{Step: step, Status: "PREREQ", Detail: "Keeper not configured; decision=deny"}
	}
	both := []datasetStepResult{denied("inbox.credential_request.history"), denied("inbox.credential_request.open")}
	if !datasetKeeperDenied(both) {
		t.Fatal("two Keeper denials not recognised")
	}
	if datasetKeeperDenied(both[:1]) {
		t.Fatal("one denial must not mark Keeper as missing")
	}
	other := []datasetStepResult{denied("inbox.credential_request.history"), {Step: "inbox.credential_request.open", Status: "CREATED"}}
	if datasetKeeperDenied(other) {
		t.Fatal("a created credential request means Keeper answered")
	}
}
