package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

type inboxReviewIssue struct {
	boardRecord `json:",inline" yaml:",inline"`
	Routine     string `json:"routine_id" yaml:"routine_id"`
	NeedsClient bool   `json:"client_review_required" yaml:"client_review_required"`
	Execution   *struct {
		ID, Stage string
		Run       string `json:"routine_run_id" yaml:"routine_run_id"`
	}
}

// Issue start fences its binding by ID but does not forward a definition hash.
// Permit that tradeoff only for an explicitly selected development server.
func (p inboxProducer) issueReview(ctx context.Context, copy string, story inboxStory) (datasetStepResult, error) {
	slug := story.Slug()
	r := datasetStepResult{Step: "inbox.issue_ready." + copy, Status: "EXISTING"}
	title := story.Name
	// The reviewing agent decides from this brief alone. State the single
	// acceptance criterion plainly so a completed routine is accepted and the
	// owner's sign-off stays in the inbox, not in a request to the owner.
	brief := "Context: " + story.Reason + " Acceptance criterion: the linked routine run completed successfully. Check only that run. If it completed, the criterion is met; the shop owner signs off in the inbox, so do not ask for a human decision."
	base := "/api/v1/crews/" + url.PathEscape(p.crew) + "/issues"
	rows, err := boardRows(p.c, "/api/v1/issues", url.Values{"crew_id": {p.crew}, "q": {title}})
	if err != nil {
		return r, err
	}
	optedIn := os.Getenv("SEED_DEV_ISSUE_REVIEW_SERVER") == p.c.BaseURL
	skip := func() (datasetStepResult, error) {
		r.Status = "SKIP"
		r.Detail = "issue start lacks a server-side definition pin; SEED_DEV_ISSUE_REVIEW_SERVER must match the selected server"
		return r, nil
	}
	if !optedIn {
		found := false
		for _, row := range rows {
			if row.Title == title {
				found = true
				break
			}
		}
		if !found {
			return skip()
		}
	}
	routine, hash, err := p.routine(slug, "issue_ready", optedIn)
	if err != nil {
		return r, err
	}
	var steps []datasetStepResult
	issue, err := boardEnsure(p.c, &steps, r.Step, base, title, rows, map[string]any{"title": title, "description": brief, "routine_id": routine}, func(x boardRecord) bool { return x.Description == brief && x.CrewID == p.crew })
	if err != nil {
		return r, err
	}
	path := base + "/" + url.PathEscape(issue.Identifier)
	var detail inboxReviewIssue
	get := func() error {
		detail = inboxReviewIssue{}
		if err := opsRequest(p.c, "GET", path, nil, &detail); err != nil {
			return err
		}
		if detail.ID != issue.ID || detail.Title != title || detail.Description != brief || detail.Routine != routine || !detail.NeedsClient || detail.CrewID != p.crew {
			return errors.New("issue review binding or acceptance criteria changed")
		}
		return nil
	}
	if err = get(); err != nil {
		return r, err
	}
	expectedRun := ""
	if detail.Execution != nil {
		expectedRun = detail.Execution.Run
	}
	if detail.Execution == nil {
		if detail.Status != "BACKLOG" || detail.AssigneeID != "" {
			return r, errors.New("unstarted review issue was edited")
		}
		if !optedIn {
			return skip()
		}
		var prior []struct {
			Run string `json:"run_id" yaml:"run_id"`
		}
		if err := opsRequest(p.c, "GET", p.root+"/pipelines/"+slug+"/runs", nil, &prior); err != nil {
			return r, err
		}
		if len(prior) != 0 {
			return r, errors.New("dedicated routine already ran without an issue receipt")
		}
		marker, err := os.OpenFile(filepath.Join(p.dir, "issue-review-"+issue.ID), os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			return r, errors.New("review submission reserved without receipt; inspect issue before retrying")
		}
		if err = marker.Close(); err != nil {
			return r, err
		}
		// Confirm the catalog definition and hash immediately before start.
		id, current, err := p.routine(slug, "issue_ready", false)
		if err != nil {
			return r, err
		}
		if id != routine || current != hash {
			return r, errors.New("bound review routine changed before start")
		}
		var launched struct {
			Run string `json:"run_id" yaml:"run_id"`
		}
		if err := opsRequest(p.c, "POST", path+"/start", map[string]any{"expected_routine_id": routine, "routine_inputs": map[string]any{}}, &launched); err != nil {
			return r, err
		}
		if launched.Run == "" {
			return r, errors.New("issue start missing run receipt")
		}
		expectedRun = launched.Run
		r.Status = "CREATED"
	}
	for {
		if err = get(); err != nil {
			return r, err
		}
		if detail.Execution == nil || expectedRun == "" || detail.Execution.Run != expectedRun {
			return r, errors.New("issue execution receipt missing or replaced")
		}
		if detail.Status == "REVIEW" {
			break
		}
		if detail.Status != "IN_PROGRESS" {
			return r, errors.New("issue execution did not reach client review")
		}
		select {
		case <-ctx.Done():
			return r, errors.New("issue review not visible before deadline")
		case <-time.After(3 * time.Second):
		}
	}
	var run actionRun
	if err = opsRequest(p.c, "GET", p.root+"/pipeline-runs/"+url.PathEscape(detail.Execution.Run), nil, &run); err != nil {
		return r, err
	}
	if run.ID != detail.Execution.Run || run.Hash != hash || run.Pipeline != routine || run.Status != "completed" {
		return r, errors.New("issue routine run differs from reviewed definition")
	}
	match := func(x actionItem) bool {
		return x.Source == "issue_review_"+issue.ID && x.Payload["mission_id"] == issue.ID && x.Payload["issue_identifier"] == issue.Identifier && x.Payload["new_status"] == "REVIEW"
	}
	item, err := p.findAction("message", match)
	if err != nil {
		return r, err
	}
	if item.ID == "" {
		if !optedIn {
			return skip()
		}
		return r, errors.New("mission review notice missing")
	}
	r.ID = item.ID
	if copy == "history" && item.State != "resolved" {
		if !optedIn {
			return skip()
		}
		if err = opsRequest(p.c, "PATCH", "/api/v1/inbox/"+url.PathEscape(item.ID), map[string]string{"state": "resolved"}, nil); err != nil {
			return r, err
		}
		r.Status = "CREATED"
	}
	var card actionItem
	if err = opsRequest(p.c, "GET", "/api/v1/inbox/"+url.PathEscape(item.ID), nil, &card); err != nil {
		return r, err
	}
	if card.ID != item.ID || !match(card) || (card.State == "resolved") != (copy == "history") {
		return r, errors.New("mission review notice disposition differs from catalog")
	}
	return r, nil
}
