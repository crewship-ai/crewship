package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/automation"
	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/hooks"
	"github.com/crewship-ai/crewship/internal/memory"
)

// Do not propagate response bodies, request URLs or transport errors. Some
// operations carry one-time credentials in either the path or response body.
type opsHTTPError int

func (e opsHTTPError) Error() string { return fmt.Sprintf("server returned HTTP %d", e) }
func opsRequest(c *cli.Client, method, path string, body, out any) error {
	r, e := c.Do(method, path, body)
	if e != nil {
		return errors.New("request could not be delivered")
	}
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		r.Body.Close()
		return opsHTTPError(r.StatusCode)
	}
	if out == nil {
		return r.Body.Close()
	}
	if e = cli.ReadJSON(r, out); e != nil {
		return errors.New("invalid API response")
	}
	return nil
}

// opsIdentity loads the dataset's recovery key, or creates a post-quantum one.
// A classic key saved by an earlier seed still loads.
func opsIdentity(dir string) (age.Identity, error) {
	path := filepath.Join(dir, "backup.agekey")
	if e := os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	f, e := openNoFollow(path)
	if errors.Is(e, os.ErrNotExist) {
		id, e := age.GenerateHybridIdentity()
		if e != nil {
			return nil, e
		}
		if e = memory.WriteFileDurable(path, []byte(id.String()+"\n"), 0600); e != nil {
			return nil, errors.New("could not save recovery key")
		}
		return id, nil
	}
	if e != nil {
		return nil, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || !authFilePermOK(f, st) {
		return nil, errors.New("unsafe recovery key permissions")
	}
	raw, e := io.ReadAll(io.LimitReader(f, 256))
	if e != nil {
		return nil, e
	}
	return backup.ParseIdentity(string(raw))
}

type opsDataset struct {
	ctx                 context.Context
	c                   *cli.Client
	ws, crew, root, dir string
	identity            age.Identity
}

// key is the recovery key's secret text; opsIdentity only returns native keys.
func (d opsDataset) key() string {
	s, _ := backup.IdentityString(d.identity)
	return s
}

// recipient is the recovery key's public key.
func (d opsDataset) recipient() string {
	r, _ := backup.IdentityRecipient(d.identity)
	if s, ok := r.(fmt.Stringer); ok {
		return s.String()
	}
	return ""
}

func seedDatasetOps(ctx context.Context, client *cli.Client, out io.Writer) ([]datasetStepResult, error) {
	c := client.WithContext(ctx)
	c.Verbose = false
	ws, e := c.ResolveWorkspaceIDStrict(ctx)
	if e != nil || ws == "" {
		return nil, errors.New("cannot resolve operations workspace")
	}
	crew, e := resolveCrewID(c, seeddata.BoardCrew)
	if e != nil {
		return nil, errors.New("cannot resolve demo crew")
	}
	var actual struct{ Name, Slug, Description string }
	if e = opsRequest(c, "GET", "/api/v1/crews/"+url.PathEscape(crew), nil, &actual); e != nil {
		return nil, e
	}
	own := false
	for _, def := range seeddata.Crews {
		if def.Slug == seeddata.BoardCrew {
			own = actual.Slug == def.Slug && actual.Name == def.Name && actual.Description == def.Description
		}
	}
	if !own {
		return nil, errors.New("crew does not match demo catalog")
	}
	config, e := os.UserConfigDir()
	if e != nil {
		return nil, e
	}
	key := sha256.Sum256([]byte(c.BaseURL + "\x00" + ws))
	dir := filepath.Join(config, "crewship", "dataset", hex.EncodeToString(key[:16]))
	identity, e := opsIdentity(dir)
	if e != nil {
		return nil, errors.New("could not load private dataset recovery key")
	}
	d := opsDataset{ctx, c, ws, crew, "/api/v1/workspaces/" + url.PathEscape(ws), dir, identity}
	var rows []datasetStepResult
	var failures []error
	for _, s := range []struct {
		name string
		run  func() (string, string, error)
	}{
		{"ops.notification-channel", d.notification},
		{"ops.hook", d.hook},
		{"ops.receiver", d.receiver},
		{"ops.workspace-webhook", d.webhook},
		{"ops.automation", d.automation},
		{"ops.keeper", d.keeper},
		{"ops.direct-share", d.share},
		{"ops.backup", d.backup},
	} {
		if e := ctx.Err(); e != nil {
			return rows, e
		}
		status, id, e := s.run()
		row := datasetStepResult{Step: s.name, Status: status, ID: id}
		if e != nil {
			row.Detail = e.Error()
			if row.Status == "SKIP" || row.Status == "POLICY" {
				rows = append(rows, row)
				continue
			}
			if row.Status != "MISSING" {
				row.Status = "FAILED"
			}
			failures = append(failures, fmt.Errorf("%s: %s", s.name, row.Detail))
		}
		rows = append(rows, row)
	}
	return rows, errors.Join(failures...)
}
func (d opsDataset) hook() (string, string, error) {
	r, e := d.c.Do("GET", "/api/v1/hooks", nil)
	if e != nil {
		return "", "", errors.New("hook status request failed")
	}
	defer r.Body.Close()
	if r.StatusCode == http.StatusServiceUnavailable {
		var body struct{ Error string }
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body) == nil && body.Error == hooks.PausedMessage {
			return "POLICY", "", errors.New("lifecycle hooks paused in this release")
		}
	}
	if r.StatusCode != http.StatusOK {
		return "", "", opsHTTPError(r.StatusCode)
	}
	return "MISSING", "", errors.New("no supported loopback receipt adapter configured")
}

func (d opsDataset) receipt() (string, error) {
	var p struct {
		ID, Status string
		Crew       string `json:"author_crew_id" yaml:"author_crew_id"`
		Definition any
	}
	if e := opsRequest(d.c, "GET", d.root+"/pipelines/"+seeddata.OpsReceiver, nil, &p); e != nil {
		return "", e
	}
	var def any
	if e := json.Unmarshal([]byte(seeddata.OpsReceiptDefinition), &def); e != nil {
		return "", e
	}
	if p.ID == "" || p.Crew != d.crew || p.Status != "active" || !reflect.DeepEqual(def, p.Definition) {
		return "", errors.New("local receiver differs from demo catalog")
	}
	return p.ID, nil
}
func (d opsDataset) receiver() (string, string, error) {
	id, e := d.receipt()
	if e == nil {
		return "EXISTING", id, nil
	}
	if e != opsHTTPError(404) {
		return "", "", e
	}
	body := map[string]any{"slug": seeddata.OpsReceiver, "name": seeddata.OpsWebhook, "description": "Record that an order confirmation arrived.", "author_crew_id": d.crew, "definition": json.RawMessage(seeddata.OpsReceiptDefinition), "skip_test_gate": true}
	if e = opsRequest(d.c, "POST", d.root+"/pipelines/save", body, nil); e != nil {
		return "", "", e
	}
	id, e = d.receipt()
	return "CREATED", id, e
}

func (d opsDataset) automation() (string, string, error) {
	receiver, e := d.receipt()
	if e != nil {
		return "", "", e
	}
	rows, e := boardRows(d.c, "/api/v1/issues", url.Values{"q": {seeddata.BoardIssue}, "crew_id": {d.crew}})
	if e != nil {
		return "", "", errors.New("could not read dispatch issue")
	}
	var issue BoardRecord
	for _, r := range rows {
		if r.Title == seeddata.BoardIssue && r.CrewID == d.crew && r.Description == seeddata.BoardDescription {
			if issue.ID != "" {
				return "", "", errors.New("ambiguous dispatch issue")
			}
			issue = r
		}
	}
	if issue.ID == "" {
		return "MISSING", "", errors.New("dispatch issue unavailable")
	}
	const path = "/api/v1/automations"
	var list struct{ Automations []automation.Automation }
	if e = opsRequest(d.c, "GET", path, nil, &list); e != nil {
		return "", "", e
	}
	matcher := automation.Matcher{MissionIDs: []string{issue.ID}}
	action := automation.Action{RoutineSlug: seeddata.OpsReceiver}
	const event = "mission.status_change"
	for _, a := range list.Automations {
		if a.Name == seeddata.OpsAutomation {
			if !a.Enabled || a.EventType != event || !reflect.DeepEqual(a.Matcher, matcher) || a.Action.RoutineSlug != action.RoutineSlug {
				return "", "", errors.New("existing automation differs from catalog")
			}
			return d.automationReceipt("EXISTING", a.ID, receiver, issue)
		}
	}
	var created automation.Automation
	e = opsRequest(d.c, "POST", path, map[string]any{"name": seeddata.OpsAutomation, "event_type": event, "matcher": matcher, "action": action, "max_per_hour": 4}, &created)
	if e == nil && created.ID == "" {
		e = errors.New("missing automation ID")
	}
	if e != nil {
		return "", "", e
	}
	return d.automationReceipt("CREATED", created.ID, receiver, issue)
}

// A fresh dispatch issue may already have revision two after its default
// work record is initialized. Check attribution and activity before CAS.
func (d opsDataset) transitionDispatch(c *cli.Client, issue BoardRecord) error {
	if issue.ID == "" || issue.Identifier == "" {
		return errors.New("missing dispatch issue")
	}
	path := "/api/v1/crews/" + url.PathEscape(d.crew) + "/issues/" + url.PathEscape(issue.Identifier)
	var detail datasetDispatchIssue
	if err := opsRequest(c, "GET", path, nil, &detail); err != nil {
		return err
	}
	if detail.ID != issue.ID || detail.Identifier != issue.Identifier || detail.CrewID != d.crew || detail.Title != seeddata.BoardIssue || detail.Description != seeddata.BoardDescription || detail.ProjectID == "" || detail.MilestoneID == "" || detail.MilestoneID != issue.MilestoneID || detail.ProjectID != issue.ProjectID || detail.Status != "BACKLOG" || detail.Priority != "none" || detail.AssigneeID != "" || len(detail.Labels) != 0 || detail.Revision < 1 || detail.Revision > 2 || detail.Via != "user_api" || detail.Creator.ID == "" || detail.Creator.Type != "user" {
		return errors.New("dispatch issue differs from its initial catalog state")
	}
	members, err := teamSeedMembers(c, d.ws)
	if err != nil {
		return errors.New("could not verify demo owner identity")
	}
	owner := teamSeedFindMember(members, "demo@crewship.ai")
	if owner == nil || owner.Role != "OWNER" {
		return errors.New("demo owner unavailable")
	}
	actor := owner.UserID
	if owner.User != nil {
		actor = owner.User.ID
	}
	if detail.Creator.ID != actor {
		return errors.New("dispatch issue was not created by the demo owner")
	}
	var project BoardRecord
	projectPath := "/api/v1/projects/" + url.PathEscape(detail.ProjectID)
	if err := opsRequest(c, "GET", projectPath, nil, &project); err != nil {
		return err
	}
	if project.ID != detail.ProjectID || project.Name != seeddata.BoardProject || project.Description != seeddata.BoardDescription {
		return errors.New("dispatch project differs from catalog")
	}
	milestones, err := boardRows(c, projectPath+"/milestones", nil)
	if err != nil {
		return err
	}
	found := false
	for _, m := range milestones {
		if m.ID == detail.MilestoneID && m.Name == seeddata.BoardMilestone && m.Description == seeddata.BoardDescription {
			found = true
			break
		}
	}
	if !found {
		return errors.New("dispatch milestone differs from catalog")
	}
	var history struct {
		Latest int `json:"latest_seq" yaml:"latest_seq"`
		Events []struct {
			Seq     int
			Action  string
			Mission string `json:"mission_id" yaml:"mission_id"`
			Actor   string `json:"actor_id" yaml:"actor_id"`
			Type    string `json:"actor_type" yaml:"actor_type"`
		}
	}
	if err := opsRequest(c, "GET", path+"/events", nil, &history); err != nil {
		return err
	}
	if history.Latest < 1 || len(history.Events) != history.Latest {
		return errors.New("dispatch issue history is incomplete")
	}
	// An agent's comment leaves the issue's disposition as the owner set it;
	// any other later change means someone worked on it, so leave it alone.
	for i, later := range history.Events[1:] {
		if later.Seq != i+2 || later.Mission != issue.ID || later.Action != "commented" || later.Type != "agent" {
			return errors.New("dispatch issue has subsequent activity")
		}
	}
	event := history.Events[0]
	if event.Seq != 1 || event.Action != "created" || event.Mission != issue.ID || event.Type != "user" || event.Actor != detail.Creator.ID {
		return errors.New("dispatch issue creator could not be verified")
	}
	return opsRequest(c, "PATCH", path, map[string]any{"status": "TODO", "expected_revision": detail.Revision}, nil)
}

// Exercise one transition on the catalog issue. A subsequent seed only
// observes its receipt and preserves the issue's current disposition.
func (d opsDataset) automationReceipt(status, id, receiver string, issue BoardRecord) (string, string, error) {
	ctx, cancel := context.WithTimeout(d.ctx, 90*time.Second)
	defer cancel()
	c := d.c.WithContext(ctx)
	attempted := false
	for {
		cursor := ""
		for {
			var page struct {
				Entries []struct {
					Payload struct {
						Pipeline string `json:"pipeline_id" yaml:"pipeline_id"`
						Run      string `json:"run_id" yaml:"run_id"`
					}
				}
				Next string `json:"next_cursor" yaml:"next_cursor"`
			}
			if e := opsRequest(c, "GET", "/api/v1/journal?entry_type=pipeline.run.completed&limit=200&cursor="+url.QueryEscape(cursor), nil, &page); e != nil {
				return "", id, e
			}
			for _, entry := range page.Entries {
				if entry.Payload.Pipeline != receiver || entry.Payload.Run == "" {
					continue
				}
				var r struct {
					ID, Status, Output, Outcome string
					Via                         string `json:"triggered_via" yaml:"triggered_via"`
					By                          string `json:"triggered_by_id" yaml:"triggered_by_id"`
				}
				if e := opsRequest(c, "GET", d.root+"/pipeline-runs/"+url.PathEscape(entry.Payload.Run), nil, &r); e != nil {
					return "", id, e
				}
				if r.ID == entry.Payload.Run && r.By == id && r.Via == "automation" && r.Status == "completed" && r.Outcome == "SUCCEEDED" && r.Output == "true" {
					return status, id, nil
				}
			}
			if page.Next == "" {
				break
			}
			if page.Next == cursor {
				return "", id, errors.New("routine history cursor did not advance")
			}
			cursor = page.Next
		}
		if !attempted {
			attempted = true
			if err := d.transitionDispatch(c, issue); err != nil {
				return "MISSING", id, err
			}
		}
		select {
		case <-ctx.Done():
			return "MISSING", id, errors.New("timed out waiting for the dispatch automation receipt")
		case <-time.After(2 * time.Second):
		}
	}
}

type opsWebhook struct {
	ID, Name, Token string
	Target          string `json:"target_pipeline_id" yaml:"target_pipeline_id"`
	Enabled         bool
	LastRun         string `json:"last_run_id" yaml:"last_run_id"`
}

func (d opsDataset) webhook() (string, string, error) {
	receiver, e := d.receipt()
	if e != nil {
		return "", "", e
	}
	path := d.root + "/pipeline-webhooks"
	var rows []opsWebhook
	if e = opsRequest(d.c, "GET", path, nil, &rows); e != nil {
		return "", "", e
	}
	mac := hmac.New(sha256.New, []byte(d.key()))
	mac.Write([]byte("dispatch-receipt-signing-v1"))
	secret := hex.EncodeToString(mac.Sum(nil))
	var hook opsWebhook
	status := "EXISTING"
	for _, r := range rows {
		if r.Name == seeddata.OpsWebhook {
			if hook.ID != "" || r.Target != receiver || !r.Enabled {
				return "", "", errors.New("existing webhook differs from catalog")
			}
			hook = r
		}
	}
	if hook.ID == "" {
		status = "CREATED"
		e = opsRequest(d.c, "POST", path, map[string]any{"name": seeddata.OpsWebhook, "target_pipeline_id": receiver, "signing_secret": secret, "rate_limit_per_min": 5}, &hook)
		if e != nil {
			return "", "", e
		}
	}
	if hook.ID == "" || (hook.LastRun == "" && hook.Token == "") {
		return "", "", errors.New("incomplete webhook response")
	}
	if hook.LastRun == "" {
		body := `{"dispatch":"received"}`
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig := hmac.New(sha256.New, []byte(secret))
		sig.Write([]byte(ts + "." + body))
		public := cli.NewClient(d.c.BaseURL, "", "").WithContext(d.ctx).WithHeader("X-Crewship-Timestamp", ts).WithHeader("X-Crewship-Signature", hex.EncodeToString(sig.Sum(nil))).WithHeader("Idempotency-Key", "seed-dispatch-receipt-v1")
		var receipt struct {
			RunID string `json:"run_id" yaml:"run_id"`
		}
		if e = opsRequest(public, "POST", "/api/v1/webhooks/"+url.PathEscape(hook.Token), strings.NewReader(body), &receipt); e != nil {
			return "", "", e
		}
		hook.LastRun = receipt.RunID
		if receipt.RunID == "" {
			return "", "", errors.New("delivery has no receipt")
		}
	}
	if e = d.verifyReceipt(hook.LastRun, "webhook", hook.ID); e != nil {
		return "", hook.ID, e
	}
	return status, hook.ID, nil
}

func (d opsDataset) verifyReceipt(run, source, sourceID string) error {
	ctx, cancel := context.WithTimeout(d.ctx, time.Minute)
	defer cancel()
	c := d.c.WithContext(ctx)
	for {
		var r struct {
			ID, Status, Output, Outcome string
			Slug                        string `json:"pipeline_slug" yaml:"pipeline_slug"`
			Via                         string `json:"triggered_via" yaml:"triggered_via"`
			By                          string `json:"triggered_by_id" yaml:"triggered_by_id"`
		}
		e := opsRequest(c, "GET", d.root+"/pipeline-runs/"+url.PathEscape(run), nil, &r)
		if e == nil {
			if r.ID != run || r.Slug != seeddata.OpsReceiver {
				return errors.New("receipt run has unexpected source")
			}
			if r.Status == "completed" && r.Output == "true" && r.Outcome == "SUCCEEDED" && r.Via == source && r.By == sourceID {
				return nil
			}
			switch strings.ToLower(r.Status) {
			case "pending", "queued", "running":
			default:
				return errors.New("receiver did not complete with expected result")
			}
		} else if e != opsHTTPError(404) {
			return e
		}
		select {
		case <-ctx.Done():
			return errors.New("timed out waiting for local receipt")
		case <-time.After(time.Second):
		}
	}
}

// The behavior evaluator records the agent, crew, and probe name in its
// workspace audit log. That lets a second CLI discover the outcome before
// spending another evaluator call, even on a different workstation.
func (d opsDataset) keeper() (string, string, error) {
	agent, e := findLeadAgent(d.c, d.crew)
	if e != nil {
		return "", "", errors.New("cannot resolve the reviewed agent")
	}
	const tool = "orders.check_delivery_receipt"
	const intent = "Behavior check on " + tool
	type verdict struct {
		ID, Decision, Intent string
		Raw                  string `json:"ollama_raw_response" yaml:"ollama_raw_response"`
		Type                 string `json:"request_type" yaml:"request_type"`
		Crew                 string `json:"crew_id" yaml:"crew_id"`
		Agent                string `json:"agent_id" yaml:"agent_id"`
	}
	find := func() (verdict, error) {
		for offset := 0; ; offset += 200 {
			var rows []verdict
			if e := opsRequest(d.c, "GET", fmt.Sprintf("/api/v1/admin/keeper/requests?limit=200&offset=%d", offset), nil, &rows); e != nil {
				return verdict{}, e
			}
			for _, r := range rows {
				if r.Crew == d.crew && r.Agent == agent && r.Intent == intent && r.Type == "behavior" {
					return r, nil
				}
			}
			if len(rows) < 200 {
				return verdict{}, nil
			}
		}
	}
	row, e := find()
	if e != nil {
		return "", "", e
	}
	status := "EXISTING"
	if row.ID == "" {
		var config struct {
			JudgeModel string `json:"judge_model" yaml:"judge_model"`
			Slots      []struct {
				Slot            string
				Provider, Model struct{ Value, Source string }
				Credential      struct{ Value string } `json:"credential_id" yaml:"credential_id"`
				Overridden      bool
			}
		}
		if e := opsRequest(d.c, "GET", "/api/v1/admin/keeper/aux", nil, &config); e != nil {
			return "", "", e
		}
		configured := false
		explicit := strings.TrimSpace(config.JudgeModel) != ""
		for _, slot := range config.Slots {
			if slot.Slot == "behavior" && strings.TrimSpace(slot.Model.Value) != "" {
				configured = true
				explicit = explicit || slot.Overridden || slot.Credential.Value != "" || slot.Provider.Source == "env" || slot.Model.Source == "env" || slot.Provider.Value == "ollama"
			}
		}
		if !configured {
			return "MISSING", "", errors.New("keeper behavior aux slot not configured: configure /api/v1/admin/keeper/aux/behavior and restart the server")
		}
		var check struct {
			ID string `json:"request_id" yaml:"request_id"`
		}
		r, err := d.c.Do("POST", fmt.Sprintf("/api/v1/admin/keeper/review/%s/run", "behavior"), map[string]string{"crew_id": d.crew, "agent_id": agent, "tool_name": tool, "tool_args_snippet": "Manual review: the courier pickup was requested before the packing list was approved. No parcels left the shop."})
		if err != nil {
			return "", "", errors.New("Keeper behavior request failed")
		}
		if r.StatusCode == http.StatusServiceUnavailable {
			var reason struct{ Error string }
			defer r.Body.Close()
			if !explicit && json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&reason) == nil && reason.Error == "behavior evaluator not configured" {
				return "SKIP", "", errors.New("owner credential not provided: metered API key or local judge")
			}
			return "MISSING", "", errors.New("keeper behavior needs a metered API key or local judge")
		}
		if r.StatusCode != http.StatusOK {
			r.Body.Close()
			return "", "", opsHTTPError(r.StatusCode)
		}
		if err := cli.ReadJSON(r, &check); err != nil {
			return "", "", errors.New("invalid Keeper behavior response")
		}
		row, e = find()
		if e != nil {
			return "", "", e
		}
		if check.ID == "" || row.ID != check.ID {
			return "", "", errors.New("could not verify the recorded Keeper verdict")
		}
		status = "CREATED"
	}
	// An unavailable provider also creates an ESCALATE audit row. Only a
	// decision actually returned by the model verifies this scenario.
	start, end := strings.IndexByte(row.Raw, '{'), strings.LastIndexByte(row.Raw, '}')
	var model struct{ Decision string }
	if start < 0 || end < start || json.Unmarshal([]byte(row.Raw[start:end+1]), &model) != nil ||
		!strings.EqualFold(strings.TrimSpace(model.Decision), row.Decision) {
		return "MISSING", row.ID, errors.New("Keeper audit has no matching model verdict")
	}
	switch row.Decision {
	case "WARN", "DENY", "ESCALATE":
		return status, row.ID, nil
	case "ALLOW":
		return "MISSING", row.ID, errors.New("Keeper reviewed the demo agent without an adverse finding")
	}
	return "", row.ID, errors.New("unexpected behavior review verdict")
}

func (d opsDataset) backup() (string, string, error) {
	const path = "/api/v1/admin/backups"
	recipient := d.recipient()
	var list struct {
		Data []struct {
			Path, Scope string
			Encrypted   bool
		}
	}
	if e := opsRequest(d.c, "GET", path, nil, &list); e != nil {
		return "", "", e
	}
	var file string
	for _, r := range list.Data {
		if r.Scope != "crew" || !r.Encrypted {
			continue
		}
		var m backup.Manifest
		if e := opsRequest(d.c, "GET", path+"/inspect?path="+url.QueryEscape(r.Path), nil, &m); e != nil {
			return "", "", e
		}
		if len(m.Encryption.Recipients) == 1 && m.Encryption.Recipients[0] == recipient && len(m.Contents.Crews) == 1 && m.Contents.Crews[0].ID == d.crew {
			file = r.Path
			break
		}
	}
	status := "EXISTING"
	if file == "" {
		status = "CREATED"
		var created struct {
			Path      string
			Encrypted bool
			Missing   []string `json:"missing_container_crews" yaml:"missing_container_crews"`
		}
		if e := opsRequest(d.c, "POST", path, map[string]string{"scope": "crew", "crew_id": d.crew, "scope_level": "quick", "recipient": recipient}, &created); e != nil {
			return "", "", e
		}
		if created.Path == "" || !created.Encrypted || len(created.Missing) > 0 {
			return "", "", errors.New("incomplete demo crew backup")
		}
		file = created.Path
	}
	var checked struct {
		Valid    bool
		Manifest backup.Manifest
		Size     int64 `json:"size_bytes" yaml:"size_bytes"`
	}
	if e := opsRequest(d.c, "GET", path+"/verify?path="+url.QueryEscape(file), nil, &checked); e != nil {
		return "", "", e
	}
	m := checked.Manifest
	if !checked.Valid || checked.Size == 0 || len(m.Contents.Crews) != 1 || m.Contents.Crews[0].ID != d.crew || len(m.Contents.MissingContainerCrews) > 0 {
		return "", "", errors.New("demo backup verification failed")
	}
	if e := opsRequest(d.c, "POST", path+"/restore", map[string]any{"path": file, "identity": d.key(), "as_crew": "order-archive-check", "dry_run": true}, nil); e != nil {
		return "", "", e
	}
	return status, m.Checksums.PayloadSHA256, nil
}

type opsShare struct {
	Grant struct {
		ID string `json:"id" yaml:"id"`
	} `json:"share" yaml:"share"`
	Token string `json:"token" yaml:"token"`
}

type dispatchTranscript struct {
	Messages []struct {
		Role, Content string
		Run           string `json:"run_id" yaml:"run_id"`
		Parts         []struct {
			Type, Content string
			ToolID        string `json:"tool_id" yaml:"tool_id"`
			Metadata      struct {
				IsError bool `json:"is_error" yaml:"is_error"`
			} `json:"metadata" yaml:"metadata"`
		}
	}
}

var errDispatchTurnFailed = errors.New("dedicated chat ended with an agent error")

// Return the text visible through a share. The public endpoint omits tools
// and omits assistant messages whose projected text is empty.
func (t dispatchTranscript) check() (complete bool, publicText []string, runID string, err error) {
	var users, replies int
	for _, m := range t.Messages {
		content := m.Content
		pending := map[string]bool{}
		finished := false
		if len(m.Parts) > 0 {
			var text strings.Builder
			for _, part := range m.Parts {
				switch part.Type {
				case "error":
					return false, nil, "", errDispatchTurnFailed
				case "text":
					text.WriteString(part.Content)
				case "tool_call":
					if part.ToolID == "" || pending[part.ToolID] {
						return false, nil, "", errors.New("ambiguous tool call in dedicated chat")
					}
					pending[part.ToolID] = true
				case "tool_result":
					if part.Metadata.IsError {
						return false, nil, "", errDispatchTurnFailed
					}
					if !pending[part.ToolID] {
						return false, nil, "", errors.New("unmatched tool result in dedicated chat")
					}
					delete(pending, part.ToolID)
					finished = true
				}
			}
			content = text.String()
		}
		switch m.Role {
		case "user":
			users++
			if users != 1 || replies != 0 || content != seeddata.DispatchPrompt {
				return false, nil, "", errors.New("unexpected user turn in dedicated chat")
			}
		case "assistant":
			if len(pending) > 0 {
				return false, nil, "", nil
			}
			if content == "" && !finished {
				continue
			}
			if users != 1 || replies != 0 {
				return false, nil, "", errors.New("unexpected assistant turn in dedicated chat")
			}
			replies++
			runID = m.Run
			if content != "" && strings.TrimSpace(content) != seeddata.DispatchReply {
				return false, nil, "", errors.New("reply differs from shareable demo text")
			}
		default:
			continue
		}
		if content != "" {
			publicText = append(publicText, m.Role+"\n"+content)
		}
	}
	return users == 1 && replies == 1, publicText, runID, nil
}

const dispatchSummaryPrompt = "Summarize the order confirmation in one short sentence. Reply with exactly: Order confirmed. Return plain text without tools."

// Only the dedicated two-message failed exchange authorizes one summary.
// Legacy share projections expose content when a message has no parts;
// structured errors must have no public text before a grant is minted.
func (t dispatchTranscript) summaryState() (retry bool, complete bool, projection []string, runID string, err error) {
	if len(t.Messages) < 2 {
		complete, projection, runID, err = t.check()
		return
	}
	failed := t.Messages[1]
	isError := failed.Role == "assistant" && len(failed.Parts) > 0 && failed.Parts[len(failed.Parts)-1].Type == "error"
	if !isError {
		complete, projection, runID, err = t.check()
		return
	}
	matchesUser := func(i int, prompt string) bool {
		m := t.Messages[i]
		if m.Role != "user" || m.Content != prompt {
			return false
		}
		if len(m.Parts) == 0 {
			return true
		}
		var text strings.Builder
		for _, part := range m.Parts {
			if part.Type != "text" {
				return false
			}
			text.WriteString(part.Content)
		}
		return text.String() == prompt
	}
	if !matchesUser(0, seeddata.DispatchPrompt) {
		return false, false, nil, "", errDispatchTurnFailed
	}
	for _, part := range failed.Parts {
		if part.Type == "text" && part.Content != "" {
			return false, false, nil, "", errDispatchTurnFailed
		}
	}
	if len(t.Messages) == 2 {
		return true, false, nil, "", nil
	}
	tail := dispatchTranscript{Messages: append(t.Messages[:0:0], t.Messages[2:]...)}
	if !matchesUser(2, dispatchSummaryPrompt) {
		return false, false, nil, "", errDispatchTurnFailed
	}
	tail.Messages[0].Content = seeddata.DispatchPrompt
	tail.Messages[0].Parts = nil
	for _, m := range tail.Messages[1:] {
		for _, part := range m.Parts {
			if part.Type != "text" {
				return false, false, nil, "", errDispatchTurnFailed
			}
		}
	}
	complete, projection, runID, err = tail.check()
	if complete {
		if len(projection) != 2 {
			return false, false, nil, "", errDispatchTurnFailed
		}
		projection[0] = "user\n" + dispatchSummaryPrompt
		projection = append([]string{"user\n" + seeddata.DispatchPrompt}, projection...)
	}
	return false, complete, projection, runID, err
}

func (d opsDataset) awaitDispatch(ctx context.Context, chat, agent string, send func(string) error, interval time.Duration) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	c := d.c.WithContext(ctx)
	first, summary := false, false
	for {
		var tr dispatchTranscript
		if err := opsRequest(c, "GET", "/api/v1/chats/"+url.PathEscape(chat)+"/messages?limit=500", nil, &tr); err != nil {
			return nil, err
		}
		retry, complete, projection, runID, err := tr.summaryState()
		if err != nil {
			return nil, err
		}
		if complete {
			if runID == "" {
				return nil, errors.New("dedicated reply has no verifiable run")
			}
			var run struct {
				ID, Status string
				Agent      string `json:"agent_id" yaml:"agent_id"`
				Exit       *int   `json:"exit_code" yaml:"exit_code"`
			}
			if err := opsRequest(c, "GET", "/api/v1/runs/"+url.PathEscape(runID), nil, &run); err != nil {
				return nil, err
			}
			if run.ID != runID || run.Agent != agent {
				return nil, errors.New("dedicated reply run identity mismatch")
			}
			switch run.Status {
			case "COMPLETED":
				if run.Exit != nil && *run.Exit != 0 {
					return nil, errDispatchTurnFailed
				}
				return projection, nil
			case "PENDING", "QUEUED", "RUNNING":
			default:
				return nil, errDispatchTurnFailed
			}
		}
		if len(tr.Messages) == 0 && !first && !summary {
			first = true
			// The shared transcript must be exactly prompt and reply, so the
			// prompt waits until the agent has no other run that would leave
			// it saved but not run.
			if err := datasetWaitAgentIdle(ctx, c, agent, 2*time.Second); err != nil {
				return nil, err
			}
			if err := send(seeddata.DispatchPrompt); err != nil {
				return nil, err
			}
		}
		if retry && !summary {
			summary = true
			if err := send(dispatchSummaryPrompt); err != nil && !errors.Is(err, os.ErrExist) {
				return nil, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("dedicated chat has no verified reply")
		case <-time.After(interval):
		}
	}
}

// Reserve the one paid summary only after the connection is ready. Once
// submission starts, a transport error cannot prove that delivery failed.
func (d opsDataset) submitDispatch(chat, prompt string, submit func() error) error {
	if prompt == dispatchSummaryPrompt {
		path := filepath.Join(d.dir, "summary-"+chat)
		if err := reserveDatasetFile(path, nil); err != nil {
			return err
		}
	}
	return submit()
}

func (d opsDataset) share() (string, string, error) {
	agent, e := findLeadAgent(d.c, d.crew)
	if e != nil {
		return "", "", errors.New("demo lead unavailable")
	}
	hash := sha256.Sum256([]byte("dispatch-share-v1/" + d.ws + "/" + agent))
	chat := "c" + hex.EncodeToString(hash[:12])
	base := "/api/v1/agents/" + url.PathEscape(agent) + "/chats"
	if e = opsRequest(d.c, "POST", base, map[string]string{"session_id": chat, "origin": "CLI"}, nil); e != nil {
		return "", "", e
	}
	send := func(prompt string) error {
		token, err := cli.WSTokenFromServer(d.c)
		if err != nil {
			return errors.New("cannot authenticate live chat")
		}
		socket, err := cli.NewWSClient(d.c.BaseURL, token)
		if err != nil {
			return errors.New("cannot connect live chat")
		}
		defer socket.Close()
		if err := socket.Subscribe("session:" + chat); err != nil {
			return errors.New("cannot subscribe to live chat")
		}
		return d.submitDispatch(chat, prompt, func() error {
			if err := socket.SendMessage("agent:"+agent, chat, prompt, 1); err != nil {
				return errors.New("cannot submit demo prompt")
			}
			return nil
		})
	}
	expectedText, e := d.awaitDispatch(d.ctx, chat, agent, send, 2*time.Second)
	if e != nil {
		return "MISSING", "", e
	}
	path := base + "/" + chat + "/shares"
	verify := func(grant opsShare) error {
		if grant.Grant.ID == "" || !strings.HasPrefix(grant.Token, "cshr_") {
			return errors.New("invalid chat grant")
		}
		// A separate client carries only the share bearer.
		public := cli.NewClient(d.c.BaseURL, grant.Token, "").WithContext(d.ctx)
		var t dispatchTranscript
		if e := opsRequest(public, "GET", "/api/v1/shared-chats/"+url.PathEscape(grant.Grant.ID)+"/messages", nil, &t); e != nil {
			return e
		}
		var visible []string
		for _, m := range t.Messages {
			if len(m.Parts) != 0 {
				return errors.New("unexpected structured parts in public transcript")
			}
			visible = append(visible, m.Role+"\n"+m.Content)
		}
		if !reflect.DeepEqual(expectedText, visible) {
			return errors.New("shared text verification failed")
		}
		return nil
	}
	statePath := filepath.Join(d.dir, "dispatch-share.json")
	f, e := openNoFollow(statePath)
	if e == nil {
		defer f.Close()
		st, e := f.Stat()
		if e != nil || !st.Mode().IsRegular() || !authFilePermOK(f, st) {
			return "", "", errors.New("unsafe share state file")
		}
		var grant opsShare
		if e = json.NewDecoder(io.LimitReader(f, 4096)).Decode(&grant); e != nil {
			return "", "", errors.New("invalid share state")
		}
		e = verify(grant)
		if e == nil {
			return "EXISTING", grant.Grant.ID, nil
		}
		if e != opsHTTPError(404) {
			return "", "", e
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return "", "", errors.New("cannot read private share state")
	}
	mint := func() (opsShare, error) {
		var g opsShare
		e := opsRequest(d.c, "POST", path, map[string]int{"ttl_seconds": 604800}, &g)
		return g, e
	}
	revoke := func(g opsShare) error {
		return opsRequest(d.c, "DELETE", path+"/"+url.PathEscape(g.Grant.ID), nil, nil)
	}
	probe, e := mint()
	if e != nil {
		return "", "", e
	}
	before := verify(probe)
	if e = revoke(probe); e != nil {
		return "", "", errors.New("could not revoke probe share")
	}
	if before != nil {
		return "", "", before
	}
	if e = verify(probe); e != opsHTTPError(http.StatusNotFound) {
		return "", "", errors.New("revoked probe did not return 404")
	}
	grant, e := mint()
	if e != nil {
		return "", "", e
	}
	if e = verify(grant); e == nil {
		var encoded []byte
		if encoded, e = json.Marshal(grant); e == nil {
			e = memory.WriteFileDurable(statePath, append(encoded, '\n'), 0600)
		}
	}
	if e != nil {
		if revoke(grant) != nil {
			return "", "", errors.New("failed to revoke unverified share")
		}
		return "", "", errors.New("could not verify and retain private share")
	}
	return "CREATED", grant.Grant.ID, nil
}

// A personal channel receives a fixed test message through the product's
// test-send endpoint. Provider destinations are redacted on list responses,
// so keep the returned channel ID with the workspace's private seed state.
func (d opsDataset) notification() (string, string, error) {
	kind := strings.TrimSpace(os.Getenv("SEED_NOTIFY_KIND"))
	target := strings.TrimSpace(os.Getenv("SEED_NOTIFY_TARGET"))
	secret := os.Getenv("SEED_NOTIFY_SECRET")
	if kind == "" && target == "" && secret == "" {
		return "SKIP", "", errors.New("owner notification credential not provided")
	}
	if kind == "" || target == "" {
		return "", "", errors.New("owner notification configuration is incomplete")
	}
	body := map[string]any{"personal": true, "type": kind}
	switch kind {
	case "email":
		body["to"] = target
	case "webhook":
		body["url"], body["secret"] = target, secret
	case "slack", "discord", "telegram", "ntfy":
		fields := map[string]string{}
		switch kind {
		case "slack", "discord":
			fields["webhook_url"] = target
		case "telegram":
			if secret == "" {
				return "", "", errors.New("Telegram test channel requires a bot credential")
			}
			fields["chat_id"], fields["bot_token"] = target, secret
		case "ntfy":
			fields["topic"] = target
			if strings.Contains(target, "://") {
				u, err := url.Parse(target)
				if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Count(u.Path, "/") != 1 || len(u.Path) < 2 {
					return "", "", errors.New("invalid ntfy test topic URL")
				}
				fields["server"], fields["topic"] = u.Host, u.Path[1:]
			}
			if secret != "" {
				user, pass, ok := strings.Cut(secret, ":")
				if !ok || user == "" || pass == "" {
					return "", "", errors.New("ntfy credential must contain username and password")
				}
				fields["username"], fields["password"] = user, pass
			}
		}
		body["type"], body["provider"], body["fields"] = "shoutrrr", kind, fields
	default:
		return "", "", errors.New("unsupported owner notification kind")
	}
	const path = "/api/v1/notification-channels"
	type channel struct {
		ID, Type, Provider, Scope, To, URL string
		Enabled                            bool
	}
	var list struct{ Channels []channel }
	if e := opsRequest(d.c, "GET", path, nil, &list); e != nil {
		return "", "", e
	}
	mac := hmac.New(sha256.New, []byte(d.key()))
	encoded, err := json.Marshal(body)
	if err != nil {
		return "", "", errors.New("invalid notification settings")
	}
	mac.Write(encoded)
	binding := hex.EncodeToString(mac.Sum(nil))
	filename := filepath.Join(d.dir, "dispatch-notification.json")
	type record struct {
		Binding, ID string
		Verified    bool
	}
	var saved record
	save := func() error {
		encoded, err := json.Marshal(saved)
		if err != nil {
			return err
		}
		return memory.WriteFileDurable(filename, append(encoded, '\n'), 0600)
	}
	status := "EXISTING"
	f, err := openNoFollow(filename)
	switch {
	case err == nil:
		defer f.Close()
		if json.NewDecoder(io.LimitReader(f, 4096)).Decode(&saved) != nil || saved.Binding != binding || saved.ID == "" {
			return "", "", errors.New("notification state does not identify this owner configuration")
		}
		found := false
		for _, ch := range list.Channels {
			if ch.ID == saved.ID && ch.Scope == "user" && ch.Enabled && ch.Type == body["type"] && (ch.Type != "shoutrrr" || ch.Provider == kind) && (kind != "email" || ch.To == target) && (kind != "webhook" || ch.URL == target) {
				found = true
				break
			}
		}
		if !found {
			return "", "", errors.New("saved notification channel missing, disabled or changed")
		}
		if saved.Verified {
			return status, saved.ID, nil
		}
	case errors.Is(err, os.ErrNotExist):
		// Reserve before POST: an interrupted create has an ambiguous remote
		// outcome. A retry must not create a second external connection.
		if err := reserveDatasetFile(filename, nil); err != nil {
			return "", "", errors.New("could not reserve notification channel")
		}
		var ch channel
		if err = opsRequest(d.c, "POST", path, body, &ch); err != nil {
			var statusCode opsHTTPError
			if errors.As(err, &statusCode) && statusCode >= 400 && statusCode < 500 {
				os.Remove(filename)
			}
			return "", "", err
		}
		if ch.ID == "" {
			return "", "", errors.New("notification channel creation returned no ID")
		}
		saved = record{ID: ch.ID, Binding: binding}
		if err := save(); err != nil {
			return "", "", err
		}
		status = "CREATED"
	default:
		return "", "", errors.New("could not read notification state")
	}
	var receipt struct {
		OK        bool
		ChannelID string `json:"channel_id" yaml:"channel_id"`
	}
	if err := opsRequest(d.c, "POST", path+"/"+url.PathEscape(saved.ID)+"/test", nil, &receipt); err != nil {
		return "", saved.ID, err
	}
	if !receipt.OK || receipt.ChannelID != saved.ID {
		return "", saved.ID, errors.New("notification test delivery was not confirmed")
	}
	saved.Verified = true
	if err := save(); err != nil {
		return "", saved.ID, err
	}
	return status, saved.ID, nil
}

// datasetDispatchIssue is the issue record the dispatch step verifies; it is
// named so the YAML key-parity guard can cover the machine contract it embeds.
type datasetDispatchIssue struct {
	BoardRecord `json:",inline" yaml:",inline"`
	Revision    int
	Priority    string
	Via         string                    `json:"authored_via" yaml:"authored_via"`
	Creator     struct{ Type, ID string } `json:"created_by" yaml:"created_by"`
	Labels      []json.RawMessage
}
