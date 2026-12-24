package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func stubArchiveDelete(t *testing.T) *[]string {
	t.Helper()
	stub := pageStub(t)
	var sent []string
	answer := func(ref, preview string, code int, refusal string) {
		stub.OnPost("/api/v1/pages/"+ref+"/archive/delete", func(_ *http.Request, body []byte) (int, []byte, string) {
			sent = append(sent, ref+" "+string(body))
			var req struct {
				DryRun bool `json:"dry_run"`
			}
			_ = json.Unmarshal(body, &req)
			if req.DryRun && preview != "" {
				return 200, []byte(preview), "application/json"
			}
			return code, []byte(refusal), "application/json"
		})
	}
	answer("one", `{"dry_run":true,"page_id":"p1","page":"one","pages_version":4,"content_state":"c1","client_links":2}`, 500, `{}`)
	answer("two", `{"dry_run":true,"page_id":"p2","page":"two","pages_version":7,"content_state":"c2","client_links":0}`, 500, `{}`)
	answer("live", "", 409, `{"error":"the page is not in the archive; archive it first"}`)
	answer("@p1", "", 204, "")
	answer("@p2", "", 409, `{"error":"the page changed since the preview; preview again"}`)
	return &sent
}

func TestPageDeleteArchivedReportsEveryPage(t *testing.T) {
	sent := stubArchiveDelete(t)
	out, err := runPageCLI(t, "", "page", "delete", "one", "two", "live", "one", "--archived", "--yes", "--format", "json")
	if err == nil || !strings.Contains(err.Error(), "2 of 3 pages were not deleted") {
		t.Fatalf("partial failure: %v\n%s", err, out)
	}
	for _, want := range []string{`"deleted": true`, "not in the archive", "changed since the preview"} {
		if !strings.Contains(out, want) {
			t.Fatalf("%q missing in %s", want, out)
		}
	}
	if len(*sent) != 5 || !strings.Contains((*sent)[3], `@p1 `) || !strings.Contains((*sent)[3], `"pages_version":4`) || !strings.Contains((*sent)[4], `"pages_version":7`) || !strings.Contains((*sent)[3], `"content_state":"c1"`) || !strings.Contains((*sent)[4], `"content_state":"c2"`) {
		t.Fatalf("requests %q", *sent)
	}
}

func TestPageDeleteArchivedWritesNothingWithoutConfirmation(t *testing.T) {
	guardCLIState(t) // the subtests cannot register the reset
	for name, args := range map[string][]string{
		"dry run":  {"page", "delete", "one", "two", "--archived", "--dry-run"},
		"declined": {"page", "delete", "one", "two", "--archived"},
	} {
		t.Run(name, func(t *testing.T) {
			resetCLIState() // flags of the case before
			sent := stubArchiveDelete(t)
			out, err := runPageCLI(t, "n\n", args...)
			if (err == nil) != (name == "dry run") {
				t.Fatalf("%v\n%s", err, out)
			}
			for _, request := range *sent {
				if strings.Contains(request, "confirm") {
					t.Fatalf("a deletion was sent: %q", *sent)
				}
			}
		})
	}
}

func TestPageDeleteWithoutArchivedStillTakesOnePage(t *testing.T) {
	guardCLIState(t)
	for _, args := range [][]string{
		{"page", "delete", "one", "two", "--yes"},
		{"page", "delete", "one", "--dry-run", "--yes"},
		{"page", "delete", "--archived", "--yes"},
	} {
		resetCLIState() // flags of the case before
		sent := stubArchiveDelete(t)
		if _, err := runPageCLI(t, "", args...); err == nil {
			t.Fatalf("%v accepted", args)
		}
		if len(*sent) != 0 {
			t.Fatalf("%v sent %q", args, *sent)
		}
	}
}
