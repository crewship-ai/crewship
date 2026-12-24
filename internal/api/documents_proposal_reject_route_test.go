package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Rejecting a proposal reaches the document engine with the caller's own
// credentials, once the page is found in the caller's workspace. The engine
// decides who may review, and its refusal reaches the caller unchanged.
func TestRejectDocumentProposalRoute(t *testing.T) {
	f := newInstanceFixture(t)
	carol := mintTokenFor(t, f.db, "carol", "proposalrejectcarol00000000")
	mustExec(t, f.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('doc-page','ws-old','plan','Plan','boss','{}')`)
	mustExec(t, f.db, `INSERT INTO documents(workspace_id,page_id,schema_version,snapshot,projection) VALUES('ws-old','doc-page',5,X'01',CAST('{}' AS BLOB))`)

	calls := 0
	f.r.pages.documentCall = func(_ context.Context, ws, bearer, page, operation string, body any) ([]byte, int, error) {
		calls++
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if ws != "ws-old" || page != "doc-page" || operation != "proposal-reject" || string(raw) != `{"id":"decision-1","ifRev":3,"proposal":"proposal-1"}` {
			t.Errorf("engine got %s %s %s %s", ws, page, operation, raw)
		}
		if bearer != "Bearer "+f.boss {
			return []byte(`{"error":"edit access required"}`), http.StatusForbidden, nil
		}
		return []byte(`{"id":"decision-1","rev":4,"kind":"proposal-reject"}`), http.StatusOK, nil
	}
	const path = "/api/v1/pages/plan/document/proposals/proposal-1/reject?workspace_id="
	const body = `{"request_id":"decision-1","expected_rev":3}`

	wantCode(t, f.do(carol, http.MethodPost, path+"ws-old", body), http.StatusForbidden, "reject as an outsider of the workspace")
	wantCode(t, f.do(carol, http.MethodPost, path+"ws-new", body), http.StatusNotFound, "reject through another workspace")
	wantCode(t, f.do(f.boss, http.MethodPost, path+"ws-old", `{"request_id":"decision-1"}`), http.StatusBadRequest, "reject without the revision")
	if calls != 0 {
		t.Fatalf("%d refused requests reached the engine", calls)
	}
	refused := f.do(f.wsAdmin, http.MethodPost, path+"ws-old", body)
	wantCode(t, refused, http.StatusForbidden, "reject refused by the engine")
	if calls != 1 || !strings.Contains(refused.Body.String(), "edit access required") {
		t.Fatalf("engine refusal: %d calls, %s", calls, refused.Body)
	}
	done := f.do(f.boss, http.MethodPost, path+"ws-old", body)
	wantCode(t, done, http.StatusOK, "reject")
	var receipt DocumentProposalReceipt
	if err := json.Unmarshal(done.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if want := (DocumentProposalReceipt{PageID: "doc-page", Proposal: "proposal-1", ID: "decision-1", Rev: 4, Kind: "proposal-reject"}); receipt != want {
		t.Fatalf("receipt %+v, want %+v", receipt, want)
	}
}
