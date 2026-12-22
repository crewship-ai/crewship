package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const signedSheetPart = "_xmlsignatures/sig1.xml"

func signedBook(t *testing.T, stored string, flag bool) []byte {
	t.Helper()
	return craftRezip(t, recalculationBook(t, stored, flag), func(_ string, b []byte) []byte { return b }, map[string]string{signedSheetPart: "<Signature/>"})
}

func (rig *gateRig) download(t *testing.T, query string) []byte {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/document/export.xlsx"+query, nil).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	r.Header.Set("X-Craft-Session", rig.token)
	w := httptest.NewRecorder()
	rig.d.exportXLSX(w, r)
	if w.Code != 200 {
		t.Fatalf("download %s: %d %s", query, w.Code, w.Body)
	}
	return w.Body.Bytes()
}

func (rig *gateRig) signatureBreaks(t *testing.T) (out []int64) {
	t.Helper()
	rows, err := rig.db.Query(`SELECT version FROM craft_version_signature_breaks WHERE page_id='native-page' ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSignedSheetIsCalculatedOnlyWhenAPersonAsks(t *testing.T) {
	rig := newGateRig(t)
	original := signedBook(t, "<v>0</v>", true)
	rig.save(t, 0, original)
	rig.refused(t, "calculating") // nobody looked at the file yet
	rig.work(t)
	rig.restart(t)
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 1, "failed", sheetSigned)
	if rig.calls != 0 || len(rig.signatureBreaks(t)) != 0 {
		t.Fatalf("%d calculations, breaks %v", rig.calls, rig.signatureBreaks(t))
	}
	rig.refused(t, CraftSheetReasonNotCalculated)
	got := rig.state(t)
	if got.State != "failed" || got.CanEdit || !got.CanCalculate || got.CanRetry || got.CanConfirm || !strings.Contains(got.Message, "digitally signed") {
		t.Fatalf("%+v", got)
	}
	if !bytes.Equal(rig.download(t, ""), original) {
		t.Fatal("the download is not the signed file")
	}
	for _, action := range []string{"retry", "edit_anyway", "share_anyway"} {
		if code := rig.decide(t, action, "1"); code != 409 {
			t.Fatal(action, code)
		}
	}
	if code := rig.decide(t, "calculate_signed", "9"); code != 409 {
		t.Fatal("decided about another version", code)
	}

	if code := rig.decide(t, "calculate_signed", "1"); code != 200 {
		t.Fatal(code)
	}
	if got := rig.state(t); got.State != "pending" || got.CanEdit || got.CanCalculate {
		t.Fatalf("%+v", got)
	}
	rig.restart(t) // the decision outlives the process
	rig.expect(t, 2, "current", "")
	if breaks := rig.signatureBreaks(t); rig.calls != 1 || len(breaks) != 1 || breaks[0] != 2 {
		t.Fatalf("%d calculations, breaks %v", rig.calls, breaks)
	}
	if !bytes.Equal(rig.download(t, "?version=1"), original) || bytes.Equal(rig.download(t, ""), original) {
		t.Fatal("the signed file changed, or the result was not saved")
	}
	var audited int
	if err := rig.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action=? AND user_id=? AND entity_id='native-page'`, auditActionSheetCalculateSigned, rig.userID).Scan(&audited); err != nil || audited != 1 {
		t.Fatal(audited, err)
	}
	rig.acquired(t)
}

func TestSignedSheetWithResultsStaysAsItIs(t *testing.T) {
	rig := newGateRig(t)
	original := signedBook(t, "<v>42</v>", false)
	rig.save(t, 0, original)
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 1, "current", "")
	if got := rig.state(t); !got.CanEdit || got.CanCalculate || rig.calls != 0 || !bytes.Equal(rig.download(t, ""), original) {
		t.Fatalf("%+v, %d calculations", got, rig.calls)
	}
}

// The signature stays in the file after an edit, but it does not match it any
// more, so there is nothing left to protect.
func TestSignedSheetAPersonChangedIsCalculatedLikeAnyOther(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, signedBook(t, "", false))
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 1, "failed", sheetSigned)
	rig.save(t, 1, signedBook(t, "<v/>", false))
	mustExec(t, rig.db, `INSERT INTO craft_version_signature_breaks(workspace_id,page_id,version,created_at) VALUES(?,'native-page',2,'2026-01-01T00:00:00Z')`, rig.wsID)
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 3, "current", "")
	if breaks := rig.signatureBreaks(t); len(breaks) != 2 || breaks[1] != 3 {
		t.Fatal(breaks)
	}
}

func TestSignedSheetIsNotSharedOrOfferedWithoutAnEngine(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, signedBook(t, "", false))
	rig.p.calculate = nil
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 1, "failed", sheetSigned)
	if got := rig.state(t); got.CanCalculate || got.CanEdit {
		t.Fatalf("%+v", got)
	}
	if code := shareCode(rig.p.shareGate(rig.ctx, rig.scope, 1, sheetPerson{})); code != CraftSheetReasonNotCalculated {
		t.Fatal(code)
	}
	if warning, err := rig.p.warning(rig.ctx, rig.scope, 1); err != nil || !strings.Contains(warning, "digitally signed") {
		t.Fatal(warning, err)
	}
}

// A calculation can fail before the signature is looked at, so trying again is
// not the decision to end it.
func TestSheetRetryIsNotADecisionAboutTheSignature(t *testing.T) {
	for _, signed := range []bool{true, false} {
		for _, reason := range []string{"timeout", "engine", "attempts"} {
			name := reason + " unsigned"
			file := recalculationBook(t, "<v>0</v>", true)
			if signed {
				name, file = reason+" signed", signedBook(t, "<v>0</v>", true)
			}
			t.Run(name, func(t *testing.T) {
				rig := newGateRig(t)
				rig.save(t, 0, file)
				rig.refused(t, "calculating")
				mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='failed',reason=?,attempts=3`, reason)
				if got := rig.state(t); !got.CanRetry || got.CanCalculate {
					t.Fatalf("%+v", got)
				}
				if code := rig.decide(t, "retry", "1"); code != 200 {
					t.Fatal(code)
				}
				rig.work(t)
				var audited int
				if err := rig.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionSheetCalculateSigned).Scan(&audited); err != nil || audited != 0 {
					t.Fatal(audited, err)
				}
				if !signed {
					rig.expect(t, 2, "current", "")
					return
				}
				rig.expect(t, 1, "failed", sheetSigned)
				if got := rig.state(t); rig.calls != 0 || len(rig.signatureBreaks(t)) != 0 || !got.CanCalculate || !bytes.Equal(rig.download(t, ""), file) {
					t.Fatalf("%+v, %d calculations", got, rig.calls)
				}
			})
		}
	}
}
