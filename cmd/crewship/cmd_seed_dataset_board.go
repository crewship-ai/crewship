package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
)

// boardRecord contains the fields needed to identify a catalog entry and its
// relationships. The collection routes return flat arrays except for tasks,
// which are embedded in the mission detail.
type boardRecord struct {
	ID, Name, Title, Description, Status, Identifier string
	CrewID                                           string `json:"crew_id" yaml:"crew_id"`
	ProjectID                                        string `json:"project_id" yaml:"project_id"`
	MilestoneID                                      string `json:"milestone_id" yaml:"milestone_id"`
	Filters                                          string `json:"filters_json" yaml:"filters_json"`
	DependsOn                                        string `json:"depends_on" yaml:"depends_on"`
	AssigneeID                                       string `json:"assignee_id" yaml:"assignee_id"`
	NeedsReview                                      bool   `json:"needs_review" yaml:"needs_review"`
	Tasks                                            []boardRecord
}

func boardRows(c *cli.Client, path string, query url.Values) ([]boardRecord, error) {
	if query == nil {
		query = url.Values{}
	}
	query.Set("limit", "100")
	var all []boardRecord
	for {
		query.Set("offset", strconv.Itoa(len(all)))
		r, err := c.Get(path + "?" + query.Encode())
		if err != nil {
			return nil, err
		}
		if err = cli.CheckError(r); err != nil {
			return nil, err
		}
		var rows []boardRecord
		if err = cli.ReadJSON(r, &rows); err != nil {
			return nil, err
		}
		all = append(all, rows...)
		total := r.Header.Get("X-Total-Count")
		if total == "" {
			return all, nil
		}
		count, err := strconv.Atoi(total)
		if err != nil {
			return nil, err
		}
		if len(all) >= count {
			return all, nil
		}
		if len(rows) == 0 {
			return nil, fmt.Errorf("empty board page before end of collection")
		}
	}
}

func boardEnsure(c *cli.Client, results *[]datasetStepResult, step, path, name string, rows []boardRecord, body map[string]any, matches func(boardRecord) bool) (boardRecord, error) {
	var found boardRecord
	for _, row := range rows {
		if row.Name != name && row.Title != name {
			continue
		}
		if found.ID != "" || row.ID == "" || !matches(row) {
			return boardRecord{}, fmt.Errorf("%s: ambiguous or incompatible existing record", step)
		}
		found = row
	}
	status := "EXISTING"
	if found.ID == "" {
		r, err := c.Post(path, body)
		if err != nil {
			return found, err
		}
		if err = cli.CheckError(r); err != nil {
			return found, err
		}
		if err = cli.ReadJSON(r, &found); err != nil {
			return found, err
		}
		// The issue create response omits project_id. Read the persisted issue
		// through its identifier before checking milestone and view membership.
		if found.Identifier != "" {
			if err := verifyBusinessGet(c, path+"/"+url.PathEscape(found.Identifier), &found); err != nil {
				return found, err
			}
		}
		if found.ID == "" || !matches(found) {
			return found, fmt.Errorf("%s: created record does not match catalog", step)
		}
		status = "CREATED"
	}
	*results = append(*results, datasetStepResult{Step: step, Status: status, ID: found.ID})
	return found, nil
}

func seedDatasetBoard(ctx context.Context, client *cli.Client, out io.Writer) (results []datasetStepResult, err error) {
	c := client.WithContext(ctx)
	step := "board.crew"
	failureStatus := "FAILED"
	detail := "board API request or catalog verification failed"
	defer func() {
		if err != nil {
			results = append(results, datasetStepResult{Step: step, Status: failureStatus, Detail: detail})
			if errors.Is(err, errBoardScenarioUnavailable) {
				err = fmt.Errorf("%s: %w", step, errBoardScenarioUnavailable)
			} else {
				err = fmt.Errorf("%s: %s", step, detail)
			}
		}
	}()
	crew, err := resolveCrewID(c, seeddata.BoardCrew)
	if err != nil {
		return results, err
	}
	base := "/api/v1/crews/" + url.PathEscape(crew)
	const marker = seeddata.BoardDescription
	marked := func(r boardRecord) bool { return r.Description == marker }
	ensure := func(key, endpoint, name string, body map[string]any, match func(boardRecord) bool) (boardRecord, error) {
		step = key
		rows, e := boardRows(c, endpoint, nil)
		if e != nil {
			return boardRecord{}, e
		}
		return boardEnsure(c, &results, key, endpoint, name, rows, body, match)
	}
	p, err := ensure("board.project", "/api/v1/projects", seeddata.BoardProject, map[string]any{"name": seeddata.BoardProject, "description": marker}, marked)
	if err != nil {
		return results, err
	}
	m, err := ensure("board.milestone", "/api/v1/projects/"+url.PathEscape(p.ID)+"/milestones", seeddata.BoardMilestone, map[string]any{"name": seeddata.BoardMilestone, "description": marker}, marked)
	if err != nil {
		return results, err
	}
	for _, fixture := range []struct{ step, title string }{{"board.issue", seeddata.BoardIssue}, {"board.triage", seeddata.BoardTriage}} {
		step = fixture.step
		rows, e := boardRows(c, "/api/v1/issues", url.Values{"q": {fixture.title}, "crew_id": {crew}})
		if e != nil {
			return results, e
		}
		_, e = boardEnsure(c, &results, step, base+"/issues", fixture.title, rows, map[string]any{"title": fixture.title, "project_id": p.ID, "milestone_id": m.ID, "description": marker}, func(r boardRecord) bool {
			return marked(r) && r.CrewID == crew && r.ProjectID == p.ID && r.MilestoneID == m.ID
		})
		if e != nil {
			return results, e
		}
	}
	filters, _ := json.Marshal(map[string]string{"project_id": p.ID, "crew_id": crew})
	_, err = ensure("board.view", "/api/v1/saved-views", seeddata.BoardView, map[string]any{"name": seeddata.BoardView, "filters_json": string(filters), "view_type": "board", "shared": true}, func(r boardRecord) bool { return r.Filters == string(filters) })
	if err != nil {
		return results, err
	}
	_, err = ensure("board.recurrence", "/api/v1/recurring-issues", seeddata.BoardRecurrence, map[string]any{"title": seeddata.BoardRecurrence, "description": marker, "crew_id": crew, "project_id": p.ID, "milestone_id": m.ID, "cron_expression": "0 9 * * 1"}, func(r boardRecord) bool { return marked(r) && r.CrewID == crew && r.MilestoneID == m.ID })
	if err != nil {
		return results, err
	}
	step = "board.mission"
	lead, err := findLeadAgent(c, crew)
	if err != nil {
		return results, err
	}
	mission, err := ensure(step, base+"/missions", seeddata.BoardMission, map[string]any{"title": seeddata.BoardMission, "description": marker, "lead_agent_id": lead}, marked)
	if err != nil {
		return results, err
	}
	path := base + "/missions/" + url.PathEscape(mission.ID)
	if err = verifyBusinessGet(c, path, &mission); err != nil {
		return results, err
	}
	step = "board.review-task"
	review, err := boardEnsure(c, &results, step, path+"/tasks", seeddata.BoardReview, mission.Tasks, map[string]any{"title": seeddata.BoardReview, "description": marker, "assigned_agent_id": lead}, marked)
	if err != nil {
		return results, err
	}
	deps := []string{review.ID}
	step = "board.dependency"
	_, err = boardEnsure(c, &results, step, path+"/tasks", seeddata.BoardPublish, mission.Tasks, map[string]any{"title": seeddata.BoardPublish, "description": marker, "task_order": 1, "depends_on": deps}, func(r boardRecord) bool {
		var ids []string
		return marked(r) && json.Unmarshal([]byte(r.DependsOn), &ids) == nil && len(ids) == 1 && ids[0] == review.ID
	})
	if err != nil {
		return results, err
	}
	step = "board.inbox-review"
	visible := func(task boardRecord) bool {
		// A NEEDS_HUMAN handoff waits for approval; a low-confidence one is
		// also flagged for review. Either is the review the owner sees.
		return task.ID == review.ID && (task.NeedsReview || task.Status == "AWAITING_APPROVAL") && task.Status != "COMPLETED" && task.Status != "SKIPPED"
	}
	status := "EXISTING"
	if !visible(review) {
		produced, e := boardReviewScenario(ctx, c)
		if e != nil {
			if produced == "MISSING" {
				failureStatus = "MISSING"
			}
			detail = e.Error()
			return results, e
		}
		status = produced
		if e = verifyBusinessGet(c, path, &mission); e != nil {
			return results, e
		}
		found := false
		for _, task := range mission.Tasks {
			found = found || visible(task)
		}
		if !found {
			return results, fmt.Errorf("scenario did not produce a visible task review")
		}
	}
	return append(results, datasetStepResult{Step: step, Status: status, ID: review.ID}), nil
}

var errBoardScenarioUnavailable = errors.New("issue_task_review scenario unavailable")

func boardReviewScenario(ctx context.Context, client *cli.Client) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	c := client.WithContext(ctx)
	pendingSeen := false
	for {
		r, err := c.Post("/api/v1/demo/scenarios", map[string]any{"key": "issue_task_review", "version": 1})
		if err != nil {
			return "", fmt.Errorf("task review request interrupted or unavailable")
		}
		if r.StatusCode == http.StatusNotFound {
			r.Body.Close()
			if pendingSeen {
				return "MISSING", errors.New("previously accepted task review returned HTTP 404")
			}
			return "MISSING", errBoardScenarioUnavailable
		}
		if err := cli.CheckError(r); err != nil {
			return "", fmt.Errorf("task review scenario returned HTTP %d", r.StatusCode)
		}
		var scenario struct{ Key, Status string }
		if err := cli.ReadJSON(r, &scenario); err != nil || scenario.Key != "issue_task_review" {
			return "", fmt.Errorf("invalid task review response")
		}
		switch {
		case r.StatusCode == http.StatusOK && (scenario.Status == "CREATED" || scenario.Status == "EXISTING"):
			return scenario.Status, nil
		case r.StatusCode == http.StatusOK && scenario.Status == "MISSING":
			return "MISSING", fmt.Errorf("scenario did not produce the task review")
		case r.StatusCode == http.StatusAccepted && scenario.Status == "PENDING":
			pendingSeen = true
			seconds, err := strconv.Atoi(r.Header.Get("Retry-After"))
			if err != nil || seconds < 1 {
				seconds = 5
			}
			select {
			case <-ctx.Done():
				return "MISSING", fmt.Errorf("agent handoff still pending when the review wait ended")
			case <-time.After(time.Duration(min(seconds, 240)) * time.Second):
			}
		default:
			return "", fmt.Errorf("unexpected task review scenario status")
		}
	}
}
