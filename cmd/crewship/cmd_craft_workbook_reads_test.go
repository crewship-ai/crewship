package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
)

func TestCraftCLIOperations(t *testing.T) {
	stub := pageStub(t)
	const base = "/api/v1/pages/health/craft"
	token := strings.Repeat("a", 64)
	stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
		return 201, []byte(`{"session_token":"` + token + `","session_id":"public"}`), "application/json"
	})
	stub.OnGet(base+"/document/operations", func(r *http.Request, _ []byte) (int, []byte, string) {
		if r.Header.Get("X-Craft-Session") != token || r.URL.Query().Get("from") != "9007199254740993" || r.URL.Query().Get("workspace_id") != covWSCli3 {
			t.Error("wrong operations admission or base")
		}
		return 200, []byte(`{"head":"9007199254740994","replayable":false,"versions":[{"actor_name":"` + token + `"}]}`), "application/json"
	})
	out, err := runPageCLI(t, "", "craft", "operations", "health", "--from", "9007199254740993")
	if err != nil || !strings.Contains(out, "9007199254740994") || !strings.Contains(out, "false") || strings.Contains(out, token) || len(stub.CallsFor("POST", base+"/sessions")) != 1 {
		t.Fatalf("operations: %q, %v", out, err)
	}
}

func TestCraftCLIUndoReceipt(t *testing.T) {
	stub := pageStub(t)
	const path = "/api/v1/pages/health/craft/document/undo"
	const id = "a+b &x=1/?"
	stub.OnGet(path, func(r *http.Request, _ []byte) (int, []byte, string) {
		if r.Header.Get("X-Craft-Session") != "" || r.URL.Query().Get("workspace_id") != covWSCli3 {
			t.Error("wrong receipt credentials")
		}
		if r.URL.Query().Get("operation_id") == "absent" {
			return 404, []byte(`{"error":"missing"}`), "application/json"
		}
		if r.URL.Query().Get("operation_id") != id {
			t.Error("lost operation ID")
		}
		return 200, []byte(`{"version":"9","skipped":1,"restored":2}`), "application/json"
	})
	out, err := runPageCLI(t, "", "craft", "undo-receipt", "health", id)
	if err != nil || !strings.Contains(out, "restored") || !strings.Contains(out, "skipped") {
		t.Fatalf("receipt: %q, %v", out, err)
	}
	if _, err := runPageCLI(t, "", "craft", "undo-receipt", "health", "absent"); err == nil || len(stub.CallsFor("GET", path)) != 2 {
		t.Fatal("missing receipt must fail")
	}
}

func TestCraftCLIWorkbookReadValidation(t *testing.T) {
	pageStub(t)
	for _, args := range [][]string{
		{"operations", "health", "--from", "0"},
		{"undo-receipt", "health", strings.Repeat("x", 301)},
		{"export-workbook", "health", "-o", "file.txt"},
		{"export-workbook", "health", "-o", "file.xlsx", "--version", "01"},
		{"export-word", "health"},
		{"export-word", "health", "-o", "file.doc"},
		{"export-word", "health", "-o", "file.docx", "--version", "0"},
	} {
		if _, err := runPageCLI(t, "", append([]string{"craft"}, args...)...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestCraftCLIExportWorkbook(t *testing.T) {
	guardCLIState(t)
	const base = "/api/v1/pages/health/craft"
	const data = "PK\x03\x04\x00\xff"
	token := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, ext, version, media string
		ok                        bool
	}{
		{"latest", ".xlsx", "", mooring.WorkbookMediaTypeXLSX, true},
		{"historical", ".xlsm", "7", mooring.WorkbookMediaTypeXLSM, true},
		{"macro mismatch", ".xlsx", "7", mooring.WorkbookMediaTypeXLSM, false},
		{"wrong version", ".xlsx", "8", mooring.WorkbookMediaTypeXLSX, false},
		{"wrong type", ".xlsx", "7", "text/html", false},
		{"truncated", ".xlsx", "7", mooring.WorkbookMediaTypeXLSX, false},
		{"denied", ".xlsx", "7", mooring.WorkbookMediaTypeXLSX, false},
		{"partial", ".xlsx", "7", mooring.WorkbookMediaTypeXLSX, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetCLIState()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST " + base + "/sessions":
					w.WriteHeader(201)
					fmt.Fprintf(w, `{"session_token":"%s","session_id":"public"}`, token)
				case "GET " + base + "/document/export.xlsx":
					if r.Header.Get("X-Craft-Session") != token || r.URL.Query().Get("version") != tc.version {
						t.Error("wrong export admission or version")
					}
					if tc.name == "denied" {
						http.Error(w, token, 403)
						return
					}
					w.Header().Set("Content-Type", tc.media)
					w.Header().Set("X-Craft-Version", "7")
					w.Header().Set("X-Craft-Calculation", "pending")
					if tc.name == "truncated" {
						w.Header().Set("Content-Length", "100")
					}
					if tc.name == "partial" {
						w.WriteHeader(206)
					}
					io.WriteString(w, data)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			dir := t.TempDir()
			cfg := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(cfg, []byte("server: "+srv.URL+"\ntoken: page-acceptance-token\nworkspace: "+covWSCli3+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CREWSHIP_CONFIG", cfg)
			t.Setenv("HOME", dir)
			path := filepath.Join(dir, "export"+tc.ext)
			if err := os.WriteFile(path, []byte("old"), 0644); err != nil {
				t.Fatal(err)
			}
			args := []string{"craft", "export-workbook", "health", "-o", path}
			if tc.version != "" {
				args = append(args, "--version", tc.version)
			}
			out, err := runPageCLI(t, "", args...)
			if (err == nil) != tc.ok || strings.Contains(out+fmt.Sprint(err), token) {
				t.Fatalf("export: %q, %v", out, err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.ok {
				if string(got) != "old" {
					t.Fatal("overwrote destination on failure")
				}
				return
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 || string(got) != data || !strings.Contains(out, "pending") || !strings.Contains(out, tc.ext[1:]) {
				t.Fatalf("bad workbook file or metadata: %q, %v", out, err)
			}
		})
	}
}

func TestCraftCLIExportWord(t *testing.T) {
	guardCLIState(t)
	const base = "/api/v1/pages/health/craft"
	const data = "PK\x03\x04\x00\xff"
	docx := docExportFormats["docx"].media
	token := strings.Repeat("c", 64)
	for _, tc := range []struct {
		name, version, media, loss string
		status                     int
		want                       string // import_loss of a success; "" is a refusal
		code                       int
	}{
		{"latest", "", docx, "", 200, `[]`, 0},
		{"historical with loss", "7", docx, "table-changes, extension", 200, `["table-changes","extension"]`, 0},
		{"unknown loss", "7", docx, "unknown", 200, `["unknown"]`, 0},
		{"unrecognised loss", "7", docx, "something", 200, "", 0},
		{"wrong version", "8", docx, "", 200, "", 0},
		{"wrong type", "7", "text/html", "", 200, "", 0},
		{"truncated", "7", docx, "", 200, "", 0},
		{"partial", "7", docx, "", 206, "", 0},
		{"denied", "7", docx, "", 403, "", 403},
		{"a Sheet", "7", docx, "", 422, "", 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetCLIState()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST " + base + "/sessions":
					w.WriteHeader(201)
					fmt.Fprintf(w, `{"session_token":"%s","session_id":"public"}`, token)
				case "GET " + base + "/document/export.docx":
					if r.Header.Get("X-Craft-Session") != token || r.URL.Query().Get("version") != tc.version {
						t.Error("wrong export admission or version")
					}
					if tc.status >= 400 {
						http.Error(w, token, tc.status)
						return
					}
					w.Header().Set("Content-Type", tc.media)
					w.Header().Set("X-Craft-Version", "7")
					if tc.loss != "" {
						w.Header().Set("X-Craft-Import-Loss", tc.loss)
					}
					if tc.name == "truncated" {
						w.Header().Set("Content-Length", "100")
					}
					w.WriteHeader(tc.status)
					io.WriteString(w, data)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			dir := t.TempDir()
			cfg := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(cfg, []byte("server: "+srv.URL+"\ntoken: page-acceptance-token\nworkspace: "+covWSCli3+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CREWSHIP_CONFIG", cfg)
			t.Setenv("HOME", dir)
			path := filepath.Join(dir, "export.docx")
			if err := os.WriteFile(path, []byte("old"), 0644); err != nil {
				t.Fatal(err)
			}
			args := []string{"craft", "export-word", "health", "-o", path}
			if tc.version != "" {
				args = append(args, "--version", tc.version)
			}
			out, err := runPageCLI(t, "", args...)
			if (err == nil) != (tc.want != "") || strings.Contains(out+fmt.Sprint(err), token) {
				t.Fatalf("export: %q, %v", out, err)
			}
			got, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.want == "" {
				if string(got) != "old" {
					t.Fatal("overwrote destination on failure")
				}
				if tc.code != 0 && !strings.Contains(err.Error(), fmt.Sprint(tc.code)) {
					t.Fatalf("the refusal lost its status %d: %v", tc.code, err)
				}
				return
			}
			var receipt struct {
				Version, Format string
				Bytes           int
				Loss            []string `json:"import_loss"`
			}
			if err := json.Unmarshal([]byte(out), &receipt); err != nil {
				t.Fatalf("receipt %q: %v", out, err)
			}
			loss, _ := json.Marshal(receipt.Loss)
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 || string(got) != data || receipt.Version != "7" || receipt.Format != "docx" || receipt.Bytes != len(data) || string(loss) != tc.want {
				t.Fatalf("bad document file or receipt: %q, %v", out, err)
			}
		})
	}
}
