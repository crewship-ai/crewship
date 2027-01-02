package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCraftCLIViewReadsAPDFWithoutAnEditorSession(t *testing.T) {
	const path = "/api/v1/pages/health/craft/view"
	pdf := []byte("%PDF-1.7 synthetic")
	sum := sha256.Sum256(pdf)
	digest := hex.EncodeToString(sum[:])
	for name, c := range map[string]struct {
		answer string
		body   []byte
		output bool
		fails  string
	}{
		"state":       {answer: `{"state":"ready","version":"3","pdf":"` + digest + `"}`},
		"saved":       {answer: `{"state":"ready","version":"3","pdf":"` + digest + `"}`, body: pdf, output: true},
		"damaged":     {answer: `{"state":"ready","version":"3","pdf":"` + digest + `"}`, body: []byte("other"), output: true, fails: "damaged"},
		"pending":     {answer: `{"state":"pending","version":"3","retry_after_ms":1000}`, output: true, fails: "still being prepared"},
		"unsupported": {answer: `{"state":"unsupported"}`, output: true, fails: "no PDF to read"},
	} {
		t.Run(name, func(t *testing.T) {
			// The command is one for the whole process and keeps --output.
			view, _, err := rootCmd.Find([]string{"craft", "view"})
			if err != nil {
				t.Fatal(err)
			}
			covResetFlags(t, view)
			stub := pageStub(t)
			stub.OnGet(path, func(r *http.Request, _ []byte) (int, []byte, string) {
				if r.Header.Get("X-Craft-Session") != "" {
					t.Error("view sent an editor admission")
				}
				if asked := r.URL.Query().Get("pdf"); asked != "" {
					if asked != digest {
						t.Errorf("asked for %q", asked)
					}
					return 200, c.body, "application/pdf"
				}
				return 200, []byte(c.answer), "application/json"
			})
			args := []string{"craft", "view", "health"}
			file := filepath.Join(t.TempDir(), "view.pdf")
			if c.output {
				args = append(args, "--output", file)
			}
			out, err := runPageCLI(t, "", args...)
			saved, _ := os.ReadFile(file)
			switch {
			case c.fails != "":
				if err == nil || !strings.Contains(err.Error(), c.fails) || len(saved) != 0 {
					t.Fatalf("err %v, saved %q", err, saved)
				}
			case err != nil:
				t.Fatal(err)
			case c.output && string(saved) != string(pdf):
				t.Fatalf("saved %q", saved)
			case !c.output && !strings.Contains(out, digest):
				t.Fatalf("state is missing: %s", out)
			}
			if len(stub.CallsFor("POST", "/api/v1/pages/health/craft/sessions")) != 0 {
				t.Fatal("view opened an editor session")
			}
		})
	}
}
