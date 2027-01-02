package main

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

const sheetSessionPath = "/api/v1/pages/budget/craft"

func sheetSessionStub(t *testing.T, app string) (*clitest.StubServer, string) {
	t.Helper()
	stub := pageStub(t)
	secret := strings.Repeat("b", 64)
	stub.OnPost(sheetSessionPath+"/sessions", func(_ *http.Request, _ []byte) (int, []byte, string) {
		return 201, []byte(`{"session_token":"` + secret + `","session_id":"public","application_id":"` + app + `"}`), "application/json"
	})
	return stub, secret
}

func TestCraftCLISheetUndo(t *testing.T) {
	for _, tc := range []struct {
		name, app, input string
		want             bool
	}{
		{"held", "gridcraft", `{"action":"undo","operation_id":"change:42","generation":"9007199254740993"}`, true},
		{"stale", "gridcraft", `{"action":"undo","operation_id":"change:42","generation":"7"}`, false},
		{"malformed", "gridcraft", `{"action":"undo","operation_id":"bad/id","generation":"9007199254740993"}`, false},
		{"missing", "gridcraft", `{"action":"undo","operation_id":"change:42"}`, false},
		{"other app", "wordcraft", `{"action":"undo","operation_id":"change:42","generation":"9007199254740993"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub, secret := sheetSessionStub(t, tc.app)
			stub.OnPost(sheetSessionPath+"/lease", func(_ *http.Request, _ []byte) (int, []byte, string) {
				return 200, []byte(`{"mine":true,"generation":"9007199254740993"}`), "application/json"
			})
			stub.OnPost(sheetSessionPath+"/lease/release", func(r *http.Request, _ []byte) (int, []byte, string) {
				if r.Header.Get("X-Craft-Generation") != "" {
					t.Error("generation header escaped undo")
				}
				return 200, []byte("{}"), "application/json"
			})
			stub.OnPost(sheetSessionPath+"/document/undo", func(r *http.Request, b []byte) (int, []byte, string) {
				if r.Header.Get("X-Craft-Session") != secret || r.Header.Get("X-Craft-Generation") != "9007199254740993" || string(b) != `{"operation_id":"change:42"}` {
					t.Error("wrong undo binding")
				}
				return 201, []byte(`{"version":"8","restored":2,"skipped":1}`), "application/json"
			})
			input := `{"action":"acquire"}` + "\n" + tc.input + "\n" + `{"action":"release","generation":"9007199254740993"}` + "\n"
			out, err := runPageCLI(t, input, "craft", "connect", "budget")
			n := len(stub.CallsFor("POST", sheetSessionPath+"/document/undo"))
			if (err == nil) != tc.want || (n == 1) != tc.want || n > 1 || strings.Contains(out, secret) || tc.want && !strings.Contains(out, "skipped") {
				t.Fatalf("calls=%d, error=%v", n, err)
			}
			if len(stub.CallsFor("POST", sheetSessionPath+"/lease/release")) != 1 {
				t.Error("lease not returned exactly once")
			}
		})
	}
}

func TestCraftCLISheetUndoOperationIDLength(t *testing.T) {
	guardCLIState(t)
	for _, n := range []int{128, 129, 300, 301} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			stub, _ := sheetSessionStub(t, "gridcraft")
			stub.OnPost(sheetSessionPath+"/lease", clitest.JSONResponse(200, map[string]any{"mine": true, "generation": "7"}))
			stub.OnPost(sheetSessionPath+"/lease/release", clitest.JSONResponse(200, map[string]any{}))
			stub.OnPost(sheetSessionPath+"/document/undo", clitest.JSONResponse(201, map[string]any{"version": "8", "restored": 1}))
			id := "run:" + strings.Repeat("x", n-4)
			input := `{"action":"acquire"}
{"action":"undo","operation_id":"` + id + `","generation":"7"}
{"action":"release","generation":"7"}
`
			_, err := runPageCLI(t, input, "craft", "connect", "budget")
			calls := stub.CallsFor("POST", sheetSessionPath+"/document/undo")
			if n == 301 {
				if err == nil || !strings.Contains(err.Error(), "operation_id") || len(calls) != 0 {
					t.Fatal("oversized operation ID was not refused locally")
				}
				return
			}
			if err != nil || len(calls) != 1 || string(calls[0].Body) != `{"operation_id":"`+id+`"}` {
				t.Fatalf("expected unchanged operation ID, calls=%d err=%v", len(calls), err)
			}
		})
	}
}

func TestCraftCLISheetMigration(t *testing.T) {
	for _, tc := range []struct {
		name, action, app, code    string
		status, reads, posts, exit int
	}{
		{"legacy", "migrate-workbook", "gridcraft", "legacy_workbook", 200, 2, 1, 0},
		{"current", "migrate-workbook", "gridcraft", "", 200, 1, 0, 0},
		{"read only", "read", "gridcraft", "legacy_workbook", 200, 1, 0, cli.ExitConflict},
		{"other conflict", "migrate-workbook", "gridcraft", "legacy_workbook_busy", 200, 1, 0, cli.ExitConflict},
		{"denied", "migrate-workbook", "gridcraft", "legacy_workbook", 403, 1, 1, cli.ExitAuth},
		{"still legacy", "migrate-workbook", "gridcraft", "legacy_workbook", 200, 2, 1, cli.ExitConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub, secret := sheetSessionStub(t, tc.app)
			path := sheetSessionPath + "/document"
			stub.OnGet(path, func(r *http.Request, _ []byte) (int, []byte, string) {
				if r.Header.Get("X-Craft-Session") != secret {
					t.Error("missing session on read")
				}
				if tc.code != "" && (tc.name == "still legacy" || len(stub.CallsFor("POST", path+"/migrate-workbook")) == 0) {
					return 409, []byte(`{"code":"` + tc.code + `","error":"unavailable"}`), "application/json"
				}
				return 200, []byte(`{"version":"2","bytes":"YWJj"}`), "application/json"
			})
			stub.OnPost(path+"/migrate-workbook", func(r *http.Request, _ []byte) (int, []byte, string) {
				if r.Header.Get("X-Craft-Session") != secret || len(stub.CallsFor("GET", path)) != 1 {
					t.Error("conversion without bound read")
				}
				return tc.status, []byte(`{"version":"2"}`), "application/json"
			})
			out, err := runPageCLI(t, `{"action":"`+tc.action+`"}`+"\n", "craft", "connect", "budget")
			if cli.ExitCodeFor(err) != tc.exit || len(stub.CallsFor("GET", path)) != tc.reads || len(stub.CallsFor("POST", path+"/migrate-workbook")) != tc.posts || strings.Contains(out, secret) || tc.exit == 0 && !strings.Contains(out, "YWJj") {
				t.Fatalf("unexpected result: %v, reads=%d writes=%d", err, len(stub.CallsFor("GET", path)), len(stub.CallsFor("POST", path+"/migrate-workbook")))
			}
		})
	}
}

func TestCraftCLISheetConnectHelp(t *testing.T) {
	cmd, _, err := newCraftCommand().Find([]string{"connect"})
	if err != nil {
		t.Fatal(err)
	}
	for _, guidance := range []string{
		"do not repeat the POST blindly",
		"crewship craft undo-receipt <page> <operation-id>",
		"Neither undo nor restore can reverse the format conversion",
		"crewship craft original-workbook <page> --output FILE",
	} {
		if !strings.Contains(cmd.Long, guidance) {
			t.Errorf("connect help missing %q", guidance)
		}
	}
}
