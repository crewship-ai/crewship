package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const workbookShareReviewJSON = `{"ends_private":true,"version":4,"latest_version":4,"subjects":[{"subject_type":"user","label":"eva@example.com","sees":"latest","can_edit":true},{"subject_type":"user","label":"dan@example.com","sees":"name"}],"withheld_crews":true,"folder_agents":"none","public_links":[{"expires_at":"2027-01-01T00:00:00Z"}],"client_links":[{"label":"Jana (jana@example.com)","expires_at":"2027-02-01T00:00:00Z"}],"review_token":"read-once"}`

// runWorkbookShareStub answers the review and records every body.
func runWorkbookShareStub(t *testing.T, review string, confirm int, args ...string) (stderr string, sent []map[string]any, err error) {
	t.Helper()
	stub := pageStub(t)
	stub.OnPost("/api/v1/pages/budget/workbook/editors", func(_ *http.Request, raw []byte) (int, []byte, string) {
		var body map[string]any
		if json.Unmarshal(raw, &body) != nil || body["editor"] != "eva@example.com" {
			t.Errorf("body %s", raw)
		}
		sent = append(sent, body)
		if body["dry_run"] == true {
			return 200, []byte(review), "application/json"
		}
		if confirm != 200 {
			return confirm, []byte(`{"error":"Who can open this workbook changed. Nothing was shared.","code":"stale_review"}`), "application/json"
		}
		return 200, []byte(`{"published":true}`), "application/json"
	})
	var out, errs bytes.Buffer
	cmd := newWorkbookShareCommand()
	cmd.PersistentPreRun = rootCmd.PersistentPreRun
	cmd.SetOut(&out)
	cmd.SetErr(&errs)
	cmd.SetArgs(append([]string{"budget", "--editor", "eva@example.com"}, args...))
	err = cmd.Execute()
	return errs.String(), sent, err
}

func TestWorkbookShareConfirmsOnlyThePrintedList(t *testing.T) {
	list, sent, err := runWorkbookShareStub(t, workbookShareReviewJSON, 200, "--publish", "--yes")
	if err != nil || len(sent) != 2 {
		t.Fatalf("%v %v", err, sent)
	}
	for _, says := range []string{"This workbook is private. Sharing v4 ends that", "user eva@example.com, can edit\n", "user dan@example.com, sees only its name through this grant", "Their members see only its name", "Public links from before are turned off for good:\n  anyone who has the address, until 2027-01-01T00:00:00Z\n", "Client links from before are turned off for good:\n  Jana (jana@example.com), until 2027-02-01T00:00:00Z\n"} {
		if !strings.Contains(list, says) {
			t.Errorf("the list lacks %q:\n%s", says, list)
		}
	}
	if sent[0]["confirm"] != nil || sent[1]["publish"] != true || sent[1]["confirm"] != true || sent[1]["review_token"] != "read-once" {
		t.Errorf("sent %v", sent)
	}
	for _, flag := range []string{"keep-public-links", "keep-client-links"} {
		if newWorkbookShareCommand().Flags().Lookup(flag) != nil {
			t.Errorf("--%s is offered", flag)
		}
	}
}

func TestWorkbookShareStopsWithoutAYesOrWithANewList(t *testing.T) {
	for _, answer := range []string{"", "n\n"} {
		withStdin(t, answer, func() {
			list, sent, err := runWorkbookShareStub(t, workbookShareReviewJSON, 200, "--publish")
			if err == nil || !strings.Contains(err.Error(), "nothing was shared") || len(sent) != 1 || !strings.Contains(list, "eva@example.com") {
				t.Errorf("answer %q: %v %v\n%s", answer, err, sent, list)
			}
		})
	}
	withStdin(t, "y\n", func() {
		if _, sent, err := runWorkbookShareStub(t, workbookShareReviewJSON, 200, "--publish"); err != nil || len(sent) != 2 {
			t.Errorf("yes: %v %v", err, sent)
		}
	})
	if _, sent, err := runWorkbookShareStub(t, workbookShareReviewJSON, 409, "--publish", "--yes"); err == nil || !strings.Contains(err.Error(), "changed") || len(sent) != 2 {
		t.Errorf("a new list: %v %v", err, sent)
	}
}

func TestWorkbookShareAsksOnlyWhenItEndsThePrivacy(t *testing.T) {
	if _, sent, err := runWorkbookShareStub(t, workbookShareReviewJSON, 200, "--publish", "--dry-run"); err != nil || len(sent) != 1 || sent[0]["dry_run"] != true {
		t.Errorf("dry run: %v %v", err, sent)
	}
	if _, sent, err := runWorkbookShareStub(t, "", 200); err != nil || len(sent) != 1 || sent[0]["publish"] != false || sent[0]["dry_run"] != nil {
		t.Errorf("another editor: %v %v", err, sent)
	}
	if _, sent, err := runWorkbookShareStub(t, `{"ends_private":false,"subjects":[]}`, 200, "--publish"); err != nil || len(sent) != 2 || sent[1]["confirm"] != nil {
		t.Errorf("already published: %v %v", err, sent)
	}
}

// An administrator named as the editor is in the list like anybody else.
func TestWorkbookShareNamesAnAdministratorWhoGetsToWrite(t *testing.T) {
	list, _, err := runWorkbookShareStub(t, `{"ends_private":true,"version":4,"latest_version":4,"subjects":[{"subject_type":"user","label":"boss@example.com","sees":"latest","can_edit":true}],"folder_agents":"none","review_token":"x"}`, 200, "--publish", "--yes")
	if err != nil || !strings.Contains(list, "user boss@example.com, can edit\n") {
		t.Errorf("%v\n%s", err, list)
	}
	if usage := newWorkbookShareCommand().Flags().Lookup("publish").Usage; !strings.Contains(usage, "owners and admins can read it already") {
		t.Errorf("--publish says %q", usage)
	}
}
