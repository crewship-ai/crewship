package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

const shareRoute = "/api/v1/pages/demo/artifact/share"

const shareReviewJSON = `{"ends_private":true,"version":2,"latest_version":3,"subjects":[{"subject_type":"user","label":"eva@example.com","sees":"latest","can_edit":true,"via_folder":true}],"withheld_crews":true,"folder":"Plans","folder_agents":"propose","public_links":[{"expires_at":"2027-01-01T00:00:00Z"}],"client_links":[{"label":"Jana (jana@example.com)"}],"review_token":"read-once"}`

// runShare answers the preview with review and records every later body.
func runShare(t *testing.T, review string, confirm int, args ...string) (stderr string, sent []map[string]any, err error) {
	t.Helper()
	stub := pageStub(t)
	stub.OnPost(shareRoute, func(_ *http.Request, raw []byte) (int, []byte, string) {
		var body map[string]any
		if json.Unmarshal(raw, &body) != nil || body["base_version"] != float64(3) || body["version"] != float64(2) {
			t.Errorf("body %s", raw)
		}
		sent = append(sent, body)
		if body["dry_run"] == true {
			return 200, []byte(review), "application/json"
		}
		if confirm != 200 {
			return confirm, []byte(`{"error":"Who can open this artifact changed. Nothing was shared.","code":"stale_review","preview":{"ends_private":true,"review_token":"new"}}`), "application/json"
		}
		return 200, []byte(`{"shared_version":2,"url":"/artifacts/x"}`), "application/json"
	})
	var out, errs bytes.Buffer
	cmd := newPageArtifactCommand()
	cmd.PersistentPreRun = rootCmd.PersistentPreRun
	cmd.SetOut(&out)
	cmd.SetErr(&errs)
	cmd.SetArgs(append([]string{"share", "demo", "--base-version", "3", "--version", "2"}, args...))
	err = cmd.Execute()
	return errs.String(), sent, err
}

func TestPageArtifactShareConfirmsOnlyThePrintedList(t *testing.T) {
	list, sent, err := runShare(t, shareReviewJSON, 200, "--yes")
	if err != nil || len(sent) != 2 {
		t.Fatalf("%v %v", err, sent)
	}
	for _, says := range []string{"Sharing v2 ends that", "user eva@example.com, can edit, sees the latest version (v3), through the folder", "one or more crews you cannot see", "propose changes",
		"Public links from before are turned off for good (--keep-public-links keeps them):", "until 2027-01-01T00:00:00Z", "Client links from before are turned off for good (--keep-client-links keeps them):", "Jana (jana@example.com)"} {
		if !strings.Contains(list, says) {
			t.Errorf("the list lacks %q:\n%s", says, list)
		}
	}
	got := sent[1]
	if got["confirm"] != true || got["review_token"] != "read-once" || got["keep_public_links"] != nil || got["keep_client_links"] != nil {
		t.Errorf("--yes sent %v", got)
	}
}

func TestPageArtifactShareKeepsLinksOnlyByTheirFlag(t *testing.T) {
	_, sent, err := runShare(t, strings.Replace(shareReviewJSON, `"review_token"`, `"keep_client_links":true,"review_token"`, 1), 200, "--yes", "--keep-client-links")
	if err != nil || len(sent) != 2 {
		t.Fatalf("%v %v", err, sent)
	}
	for i, body := range sent {
		if body["keep_client_links"] != true || body["keep_public_links"] != nil {
			t.Errorf("request %d: %v", i, body)
		}
	}
}

func TestPageArtifactShareStopsWithoutAYesOrWithANewList(t *testing.T) {
	for _, answer := range []string{"", "n\n"} {
		withStdin(t, answer, func() {
			if _, sent, err := runShare(t, shareReviewJSON, 200); err == nil || !strings.Contains(err.Error(), "nothing was shared") || len(sent) != 1 {
				t.Errorf("answer %q: %v %v", answer, err, sent)
			}
		})
	}
	if _, sent, err := runShare(t, shareReviewJSON, 409, "--yes"); err == nil || !strings.Contains(err.Error(), "Nothing was shared") || len(sent) != 2 {
		t.Errorf("changed list: %v %v", err, sent)
	}
	if _, sent, err := runShare(t, shareReviewJSON, 200, "--dry-run"); err != nil || len(sent) != 1 {
		t.Errorf("dry run: %v %v", err, sent)
	}
}

func TestPageArtifactShareSaysNobodyOnlyWhenNobodyGetsIn(t *testing.T) {
	const nobody = "Nobody new can open it yet."
	for more, says := range map[string]bool{
		`"folder_agents":"none"`:                       true,
		`"folder_agents":"read"`:                       false,
		`"withheld_crews":true`:                        false,
		`"public_links":[{}]`:                          true,
		`"public_links":[{}],"keep_public_links":true`: false,
		`"client_links":[{}],"keep_client_links":true`: false,
	} {
		list, _, err := runShare(t, `{"ends_private":true,"version":2,"latest_version":3,"subjects":[],`+more+`,"review_token":"x"}`, 200, "--yes")
		if err != nil || strings.Contains(list, nobody) != says {
			t.Errorf("%s: %v\n%s", more, err, list)
		}
	}
}

// An old version is shared, but whoever edits through a crew opens the newest one too.
func TestPageArtifactShareSaysThatEditorsSeeTheLatest(t *testing.T) {
	const says = "Editors may also see the latest version (v3)."
	crew := func(edit string) string {
		return `"subjects":[{"subject_type":"crew","label":"design","can_edit":` + edit + `}]`
	}
	for body, want := range map[string]bool{
		`"latest_version":3,"subjects":[],"withheld_crews":true,"withheld_can_edit":true`:  true,
		`"latest_version":3,"subjects":[],"withheld_crews":true,"withheld_can_edit":false`: false,
		`"latest_version":2,"subjects":[],"withheld_crews":true,"withheld_can_edit":true`:  false,
		`"latest_version":3,` + crew("true"):                                               true,
		`"latest_version":3,` + crew("false"):                                              false,
		`"latest_version":2,` + crew("true"):                                               false,
	} {
		list, _, err := runShare(t, `{"ends_private":true,"version":2,`+body+`,"review_token":"x"}`, 200, "--yes")
		if err != nil || strings.Contains(list, says) != want || strings.Contains(list, "v3") != want {
			t.Errorf("%s: %v\n%s", body, err, list)
		}
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestPageArtifactShareNeedsAPrintedList(t *testing.T) {
	stub := pageStub(t)
	stub.OnPost(shareRoute, func(_ *http.Request, raw []byte) (int, []byte, string) {
		if !strings.Contains(string(raw), `"dry_run":true`) {
			t.Errorf("confirmed a list nobody could read: %s", raw)
		}
		return 200, []byte(shareReviewJSON), "application/json"
	})
	cmd := newPageArtifactCommand()
	cmd.PersistentPreRun = rootCmd.PersistentPreRun
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(brokenWriter{})
	cmd.SetArgs([]string{"share", "demo", "--base-version", "3", "--version", "2", "--yes"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "could not be printed") {
		t.Fatal(err)
	}
}

func TestPageArtifactShareOfASharedArtifactAsksNothing(t *testing.T) {
	list, sent, err := runShare(t, `{"ends_private":false,"version":2,"subjects":[]}`, 200)
	if err != nil || list != "" || len(sent) != 2 || sent[1]["confirm"] != nil {
		t.Fatalf("%v %q %v", err, list, sent)
	}
}

func TestPageArtifactShareSaysWhenThereIsNoLinkToKeep(t *testing.T) {
	const say = "links to keep: making an artifact private turns its links off for good, so create new ones after sharing.\n"
	for _, c := range []struct {
		name, answer string
		args         []string
		want         string
	}{
		{"public", `"public_links":[],"client_links":[],"keep_public_links":true,`, []string{"--keep-public-links"}, "There are no public " + say},
		{"client", `"public_links":[],"client_links":[],"keep_client_links":true,`, []string{"--keep-client-links"}, "There are no client " + say},
		{"both, said once", `"public_links":[],"client_links":[],"keep_public_links":true,"keep_client_links":true,`, []string{"--keep-public-links", "--keep-client-links"}, "There are no public or client " + say},
		{"only the missing kind", `"public_links":[{"label":""}],"client_links":[],"keep_public_links":true,"keep_client_links":true,`, []string{"--keep-public-links", "--keep-client-links"}, "There are no client " + say},
		{"not asked", `"public_links":[],"client_links":[],`, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			review := `{"ends_private":true,"version":2,"latest_version":2,"subjects":[],"folder_agents":"none",` + c.answer + `"review_token":"read-once"}`
			stderr, sent, err := runShare(t, review, 200, append([]string{"--yes"}, c.args...)...)
			if err != nil || len(sent) != 2 {
				t.Fatalf("err %v, requests %d", err, len(sent))
			}
			if got := strings.Count(stderr, "links to keep"); (c.want == "") != (got == 0) || got > 1 || !strings.Contains(stderr, c.want) {
				t.Errorf("printed %q, want once %q", stderr, c.want)
			}
		})
	}
}
