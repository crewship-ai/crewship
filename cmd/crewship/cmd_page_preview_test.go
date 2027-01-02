package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const pagePreviewReady = `{"state":"ready","kind":"sheet","version":"3","renderer":"sheet/1","body":{"sheet":"Budget","rows":[["Item","Price","","","",""],["Desk\nlamp","\u001b[31m12.50","","","",""]],"truncated":true},"added_later":1}`

func stubPagePreview(t *testing.T, status int, body string) *int {
	t.Helper()
	calls := 0
	pageStub(t).OnGet("/api/v1/pages/budget/preview", func(_ *http.Request, _ []byte) (int, []byte, string) {
		calls++
		return status, []byte(body), "application/json"
	})
	return &calls
}

func TestPagePreviewCLIShowsTheFirstCells(t *testing.T) {
	stubPagePreview(t, 200, pagePreviewReady)
	out, err := runPageCLI(t, "", "page", "preview", "budget", "--format", "table")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Budget, version 3", "Item", "Price", "Desk lamp", "12.50", "more rows or columns"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[31m12.50") {
		t.Errorf("a cell's control character reached the terminal: %q", out)
	}
}

func TestPagePreviewCLIPassesTheServerDocumentThrough(t *testing.T) {
	stubPagePreview(t, 200, pagePreviewReady)
	out, err := runPageCLI(t, "", "page", "preview", "budget", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("%v in:\n%s", err, out)
	}
	if doc["state"] != "ready" || doc["added_later"] != float64(1) {
		t.Errorf("document changed on the way out: %v", doc)
	}
}

func TestPagePreviewCLISaysWhyThereAreNoCells(t *testing.T) {
	guardCLIState(t)
	for state, want := range map[string]string{
		"pending":     "Run the command again",
		"unsupported": "There is no preview",
		"failed":      "could not be prepared",
	} {
		t.Run(state, func(t *testing.T) {
			calls := stubPagePreview(t, 200, `{"state":"`+state+`","kind":"sheet","version":"3"}`)
			out, err := runPageCLI(t, "", "page", "preview", "budget", "--format", "table")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
			if *calls != 1 {
				t.Errorf("asked %d times, want once", *calls)
			}
		})
	}
}

func TestPagePreviewCLIReportsARefusal(t *testing.T) {
	stubPagePreview(t, 404, `{"error":"page not found"}`)
	if _, err := runPageCLI(t, "", "page", "preview", "budget"); err == nil {
		t.Fatal("a 404 was accepted")
	}
}

func TestPagePreviewCLIDoesNotPrintAPicture(t *testing.T) {
	stubPagePreview(t, 200, `{"state":"ready","kind":"pdf","version":"4","body":{"media_type":"image/jpeg","content":"AAAA","width":4,"height":3}}`)
	out, err := runPageCLI(t, "", "page", "preview", "budget", "--format", "table")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "version 4, is not text") || strings.Contains(out, "AAAA") || strings.Contains(out, "worksheet") {
		t.Errorf("a picture: %s", out)
	}
}
