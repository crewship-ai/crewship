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
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
)

type producerCard struct {
	ID, Kind, State string
	Source          string `json:"source_id" yaml:"source_id"`
	Workspace       string `json:"workspace_id" yaml:"workspace_id"`
	Payload         struct {
		Pipeline string `json:"pipeline_id" yaml:"pipeline_id"`
		Schedule string `json:"schedule_id" yaml:"schedule_id"`
		Revision string `json:"revision" yaml:"revision"`
		Policy   string `json:"catchup_policy" yaml:"catchup_policy"`
		Missed   int    `json:"missed_count" yaml:"missed_count"`
		Slug     string
	}
}

type inboxProducer struct {
	c                   *cli.Client
	ws, crew, root, dir string
}

func (p inboxProducer) cards(kind string) ([]producerCard, error) {
	var cards []producerCard
	cursor := ""
	for {
		var page struct {
			Rows []producerCard
			Next string `json:"next_cursor" yaml:"next_cursor"`
			More bool   `json:"has_more" yaml:"has_more"`
		}
		if err := opsRequest(p.c, "GET", "/api/v1/inbox?limit=500&state=all&kind="+url.QueryEscape(kind)+"&cursor="+url.QueryEscape(cursor), nil, &page); err != nil {
			return nil, err
		}
		cards = append(cards, page.Rows...)
		if !page.More {
			return cards, nil
		}
		if page.Next == "" || page.Next == cursor {
			return nil, errors.New("inbox cursor did not advance")
		}
		cursor = page.Next
	}
}

func (p inboxProducer) routine(slug, kind string, createIfMissing bool) (string, string, error) {
	var def map[string]any
	if err := json.Unmarshal([]byte(seeddata.OpsReceiptDefinition), &def); err != nil {
		return "", "", err
	}
	name := storyBySlug(slug).Name
	def["name"] = slug
	body := map[string]any{"slug": slug, "name": name, "description": producerMarker, "author_crew_id": p.crew, "skip_test_gate": true, "definition": def}
	switch kind {
	case "run_needs_human":
		delete(def, "agentless")
		def["steps"] = []map[string]any{{"id": "review", "type": "agent_run", "agent_slug": "alex", "prompt": "A customer ordered 40 oak storage boxes. The courier can pick them up on Tuesday morning or Thursday afternoon. Tuesday is faster, Thursday leaves time to pack the last 10 boxes. Ask the shop owner to choose. Do not call tools. End your answer with this handoff on separate lines:\n---HANDOFF---\noutcome: NEEDS_HUMAN\nsummary: Should the 40-box order ship Tuesday morning or Thursday afternoon?\nconfidence: high\n---END HANDOFF---"}}
	case "escalation":
		body["trigger"] = map[string]any{"kind": "schedule", "timezone": "UTC", "cron": "0 12 1 1 *"}
		body["activation"] = "draft"
	case "webhook_fire_failed":
		def["inputs"] = []map[string]any{{"name": "receipt", "label": "Order number", "type": "string", "widget": "select", "options": []string{"confirmed"}, "required": true}}
	case "schedule_circuit_breaker_tripped", "schedule_missed":
		def["steps"] = []map[string]any{{"id": "receipt", "type": "transform", "transform": map[string]string{"input": "{}", "expression": ".receipt"}}}
		if kind == "schedule_circuit_breaker_tripped" {
			body["trigger"] = map[string]any{"kind": "schedule", "timezone": "UTC", "cron": "* * * * *", "max_consecutive_failures": 1}
		}
	}
	return p.ensureInboxRoutine(slug, body, false, createIfMissing)
}

func (p inboxProducer) ensureInboxRoutine(slug string, body map[string]any, proposal, createIfMissing bool) (string, string, error) {
	def := body["definition"]
	var expected any
	raw, err := json.Marshal(def)
	if err != nil {
		return "", "", err
	}
	if err = json.Unmarshal(raw, &expected); err != nil {
		return "", "", err
	}
	path := p.root + "/pipelines/" + slug
	var routine struct {
		ID, Description, Status string
		Hash                    string `json:"definition_hash" yaml:"definition_hash"`
		Crew                    string `json:"author_crew_id" yaml:"author_crew_id"`
		Definition              any
	}
	if err = opsRequest(p.c, "GET", path, nil, &routine); err == opsHTTPError(404) && createIfMissing {
		if err = opsRequest(p.c, "POST", p.root+"/pipelines/save", body, nil); err == nil {
			err = opsRequest(p.c, "GET", path, nil, &routine)
		}
	}
	if err != nil {
		return "", "", err
	}
	if routine.ID == "" || routine.Crew != p.crew || (routine.Status != "active" && !(proposal && routine.Status == "proposed")) || routine.Description != producerMarker || !reflect.DeepEqual(expected, routine.Definition) {
		return "", "", errors.New("inbox routine differs from catalog")
	}
	digest, err := hex.DecodeString(routine.Hash)
	if err != nil || len(digest) != sha256.Size {
		return "", "", errors.New("invalid catalog definition hash")
	}
	return routine.ID, routine.Hash, nil
}

func (p inboxProducer) webhookFailures(ctx context.Context, slug, pipeline string) (string, error) {
	path := p.root + "/pipeline-webhooks"
	var rows []opsWebhook
	if err := opsRequest(p.c, "GET", path, nil, &rows); err != nil {
		return "", err
	}
	var id string
	for _, h := range rows {
		if h.Name == storyBySlug(slug).Name {
			if id != "" || h.Target != pipeline {
				return "", errors.New("ambiguous inbox webhook")
			}
			id = h.ID
		}
	}
	filename := filepath.Join(p.dir, slug+".json")
	var h struct {
		ID, Token string
		Secret    string `json:"signing_secret" yaml:"signing_secret"`
	}
	if id != "" {
		cards, err := p.cards("webhook_fire_failed")
		if err != nil {
			return "", err
		}
		for _, card := range cards {
			if card.Source == id && card.Payload.Pipeline == pipeline && card.Workspace == p.ws {
				return id, nil
			}
		}
		f, err := openNoFollow(filename)
		if err != nil {
			return "", errors.New("existing webhook has no delivery credentials in private state")
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() || !authFilePermOK(f, st) {
			return "", errors.New("unsafe webhook state file")
		}
		if err = json.NewDecoder(io.LimitReader(f, 4096)).Decode(&h); err != nil || h.ID != id {
			return "", errors.New("webhook state mismatch")
		}
	} else {
		if err := opsRequest(p.c, "POST", path, map[string]any{"name": storyBySlug(slug).Name, "target_pipeline_id": pipeline, "rate_limit_per_min": 10}, &h); err != nil {
			return "", err
		}
		if h.ID == "" || h.Token == "" || h.Secret == "" {
			return "", errors.New("missing webhook delivery credentials")
		}
		raw, err := json.Marshal(h)
		if err != nil {
			return "", err
		}
		if err = craftWritePrivateFile(filename, raw); err != nil {
			return "", errors.New("could not persist webhook state")
		}
	}
	if h.Token == "" || h.Secret == "" {
		return "", errors.New("incomplete webhook state")
	}
	// Three correctly signed requests without the required form value exercise
	// the ordinary admission failure threshold. None creates a routine run.
	for i := 0; i < 3; i++ {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		body := "{}"
		mac := hmac.New(sha256.New, []byte(h.Secret))
		mac.Write([]byte(ts + "." + body))
		client := cli.NewClient(p.c.BaseURL, "", "").WithContext(ctx).WithHeader("X-Crewship-Timestamp", ts).WithHeader("X-Crewship-Signature", hex.EncodeToString(mac.Sum(nil)))
		if err := opsRequest(client, "POST", "/api/v1/webhooks/"+url.PathEscape(h.Token), strings.NewReader(body), nil); err != opsHTTPError(400) {
			return "", errors.New("expected webhook admission rejection")
		}
		cards, err := p.cards("webhook_fire_failed")
		if err != nil {
			return "", err
		}
		for _, card := range cards {
			if card.Source == h.ID && card.Workspace == p.ws && card.Payload.Pipeline == pipeline {
				return h.ID, nil
			}
		}

	}
	return "", errors.New("webhook failure streak did not produce a card")
}

// The journal survives lost client state. Reserve the one paid attempt
// locally before submission as well, to cover an ambiguous HTTP failure.
func (p inboxProducer) humanRun(ctx context.Context, slug, pipeline, hash, copy string) (string, error) {
	path := p.root + "/pipelines/" + slug
	var history []struct {
		Run      string `json:"run_id" yaml:"run_id"`
		Pipeline string `json:"pipeline_id" yaml:"pipeline_id"`
	}
	if err := opsRequest(p.c, "GET", path+"/runs", nil, &history); err != nil {
		return "", err
	}
	const originalKey = "full-demo-human-review-v1"
	const openKey = "full-demo-human-review-open-v1"
	key := originalKey
	markerName := "human-" + pipeline
	if copy == "open" {
		key = openKey
		markerName += "-open"
	} else if copy != "history" {
		return "", errors.New("unknown review copy")
	}
	var run, historyRun string
	seen := map[string]bool{}
	for _, event := range history {
		if event.Pipeline != pipeline || event.Run == "" || seen[event.Run] {
			continue
		}
		seen[event.Run] = true
		var receipt struct {
			ID       string
			Pipeline string `json:"pipeline_id" yaml:"pipeline_id"`
			Hash     string `json:"definition_hash" yaml:"definition_hash"`
			Key      string `json:"idempotency_key" yaml:"idempotency_key"`
		}
		if err := opsRequest(p.c, "GET", p.root+"/pipeline-runs/"+url.PathEscape(event.Run), nil, &receipt); err != nil {
			return "", err
		}
		if receipt.ID != event.Run || receipt.Pipeline != pipeline || receipt.Hash != hash || (receipt.Key != originalKey && receipt.Key != openKey) {
			return "", errors.New("unexpected run in dedicated review routine")
		}
		if receipt.Key == originalKey {
			historyRun = event.Run
		}
		if receipt.Key == key {
			if run != "" {
				return "", errors.New("ambiguous review copy")
			}
			run = event.Run
		}
	}
	if copy == "open" && run == "" {
		var resolved bool
		cards, err := p.cards("run_needs_human")
		if err != nil {
			return "", err
		}
		for _, card := range cards {
			if historyRun != "" && card.Workspace == p.ws && card.Source == historyRun && card.Kind == "run_needs_human" && card.State == "resolved" {
				resolved = true
				break
			}
		}
		if !resolved {
			return "", errors.New("a resolved review is required before starting the open copy")
		}
	}

	if run == "" {
		err := reserveDatasetFile(filepath.Join(p.dir, markerName), nil)
		if errors.Is(err, os.ErrExist) {
			return "", errors.New("human review run was already reserved")
		}
		if err != nil {
			return "", fmt.Errorf("reserve human review run: %w", err)
		}
		client := p.c.WithHeader("Prefer", "respond-async").WithHeader("Idempotency-Key", key)
		var receipt struct {
			Run string `json:"run_id" yaml:"run_id"`
		}
		if err = opsRequest(client, "POST", path+"/run", map[string]any{"inputs": map[string]any{}, "expected_definition_hash": hash}, &receipt); err != nil {
			return "", err
		}
		run = receipt.Run
	}
	if run == "" {
		return "", errors.New("no human review run in receipt")
	}
	for {
		var r struct {
			ID, Status, Outcome string
			Pipeline            string `json:"pipeline_id" yaml:"pipeline_id"`
			Hash                string `json:"definition_hash" yaml:"definition_hash"`
			Key                 string `json:"idempotency_key" yaml:"idempotency_key"`
		}
		if err := opsRequest(p.c, "GET", p.root+"/pipeline-runs/"+url.PathEscape(run), nil, &r); err != nil {
			return "", err
		}
		if r.ID != run || r.Pipeline != pipeline {
			return "", errors.New("human review run source mismatch")
		}
		switch strings.ToLower(r.Status) {
		case "completed":
			if r.Hash != hash || r.Key != key {
				return "", errors.New("human review run definition or submission key mismatch")
			}
			if r.Outcome != "NEEDS_HUMAN" {
				return "", errors.New("review run did not request human input")
			}
			return run, nil
		case "pending", "queued", "running", "in_progress":
		default:
			return "", errors.New("review run did not complete")
		}
		select {
		case <-ctx.Done():
			return "", errors.New("human review run still pending")
		case <-time.After(2 * time.Second):
		}
	}
}

func (p inboxProducer) exercise(ctx context.Context, kind, copy string) (datasetStepResult, error) {
	result := datasetStepResult{Step: "inbox." + kind + "." + copy}
	story := storyFor(kind, copy)
	if kind == "run_needs_human" {
		story = storyFor(kind, "history")
	}
	slug := story.Slug()
	before, err := p.cards(kind)
	if err != nil {
		return result, err
	}
	pipeline, hash, err := p.routine(slug, kind, true)
	if err != nil {
		return result, err
	}
	var source string
	if kind == "schedule_missed" {
		source, err = p.missedSchedule(ctx, slug, pipeline, hash, before)
		if err != nil {
			return result, err
		}
	}
	if kind == "webhook_fire_failed" {
		source, err = p.webhookFailures(ctx, slug, pipeline)
		if err != nil {
			return result, err
		}
	}
	if kind == "run_needs_human" {
		source, err = p.humanRun(ctx, slug, pipeline, hash, copy)
		if err != nil {
			return result, err
		}
	}
	for {
		rows, err := p.cards(kind)
		if err != nil {
			return result, err
		}
		for _, card := range rows {
			if card.ID == "" || card.Kind != kind || card.Workspace != p.ws {
				continue
			}
			switch kind {
			case "schedule_missed":
				if !missedCardFor(card, p.ws, source) {
					continue
				}
			case "run_needs_human":
				if card.Source != source {
					continue
				}
			case "webhook_fire_failed":
				if card.Source != source || card.Payload.Pipeline != pipeline {
					continue
				}
			case "escalation":
				if card.Payload.Pipeline != pipeline || card.Payload.Slug != slug || card.Payload.Schedule == "" || card.Source != "routinetrigger:"+p.ws+":"+card.Payload.Schedule {
					continue
				}
			case "schedule_circuit_breaker_tripped":
				if card.Source == "" || card.Source != card.Payload.Schedule {
					continue
				}
				var schedules []struct {
					ID      string
					Target  string `json:"target_pipeline_id" yaml:"target_pipeline_id"`
					Reason  string `json:"disabled_reason" yaml:"disabled_reason"`
					Enabled bool
				}
				if err := opsRequest(p.c, "GET", p.root+"/pipeline-schedules", nil, &schedules); err != nil {
					return result, err
				}
				matched := false
				for _, sched := range schedules {
					if sched.ID == card.Source && sched.Target == pipeline && !sched.Enabled && sched.Reason == "circuit_breaker" {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			result.ID = card.ID
			result.Status = "CREATED"
			for _, prior := range before {
				if prior.ID == card.ID {
					result.Status = "EXISTING"
					break
				}
			}
			if copy == "open" && card.State == "resolved" {
				return result, errors.New("demo inbox example was already resolved")
			}
			if copy == "history" && card.State != "resolved" {
				if kind == "escalation" {
					err = opsRequest(p.c, "POST", p.root+"/pipeline-schedules/"+url.PathEscape(card.Payload.Schedule)+"/activate", map[string]any{"revision": card.Payload.Revision}, nil)
				} else {
					err = opsRequest(p.c, "PATCH", "/api/v1/inbox/"+url.PathEscape(card.ID), map[string]string{"state": "resolved"}, nil)
				}
				if err != nil {
					return result, err
				}
				result.Status = "CREATED"
			}
			var item producerCard
			if err = opsRequest(p.c, "GET", "/api/v1/inbox/"+url.PathEscape(card.ID), nil, &item); err != nil {
				return result, err
			}
			if item.ID != card.ID || item.Source != card.Source || (item.State == "resolved") != (copy == "history") {
				return result, errors.New("inbox decision not visible")
			}
			return result, nil
		}
		if kind != "schedule_circuit_breaker_tripped" {
			return result, errors.New("producer did not yield its inbox item")
		}
		select {
		case <-ctx.Done():
			return result, errors.New("scheduler did not trip the demo breaker")
		case <-time.After(3 * time.Second):
		}
	}
}

func seedDatasetInboxProducers(ctx context.Context, c *cli.Client, out io.Writer) ([]datasetStepResult, error) {
	c = c.WithContext(ctx)
	c.Verbose = false
	ws, err := c.ResolveWorkspaceIDStrict(ctx)
	if err != nil || ws == "" {
		return nil, errors.New("workspace required")
	}
	crew, err := resolveCrewID(c, seeddata.BoardCrew)
	if err != nil {
		return nil, err
	}
	home, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	privatePath, err := teamSeedPrivateState(filepath.Join(home, "crewship", "inbox-producers"), c.BaseURL, ws)
	if err != nil {
		return nil, err
	}
	p := inboxProducer{c, ws, crew, "/api/v1/workspaces/" + url.PathEscape(ws), filepath.Dir(privatePath)}
	// The kinds are independent: each uses its own routines, schedules and
	// cards. Most of their time is waiting (a schedule's real occurrences, an
	// agent's run), so they run side by side; the copies of one kind stay in
	// order (a run_needs_human open copy needs its resolved history first).
	// Results and the summary lines keep the catalog order.
	kinds := []string{"escalation", "run_needs_human", "webhook_fire_failed", "automation_enqueue_failed", "schedule_missed", "schedule_circuit_breaker_tripped", "memory_consolidation"}
	type kindOutcome struct {
		results  []datasetStepResult
		failures []error
		summary  string
	}
	outcomes := make([]kindOutcome, len(kinds))
	var wg sync.WaitGroup
	for i, kind := range kinds {
		wg.Add(1)
		go func(o *kindOutcome, kind string) {
			defer wg.Done()
			var results []datasetStepResult
			var failures []error
			var summary string
			defer func() { o.results, o.failures, o.summary = results, failures, summary }()
			switch kind {
			case "escalation", "webhook_fire_failed", "schedule_circuit_breaker_tripped", "run_needs_human", "schedule_missed":
				copies := []string{"open", "history"}
				if kind == "run_needs_human" {
					copies = []string{"history", "open"}
				}
				for _, copy := range copies {
					window, cancel := context.WithTimeout(ctx, 3*time.Minute)
					r, e := p.exercise(window, kind, copy)
					cancel()
					if e != nil {
						r.Status = "MISSING"
						r.Detail = e.Error()
						failures = append(failures, fmt.Errorf("%s: %w", r.Step, e))
					}
					results = append(results, r)
					if kind == "escalation" {
						trigger := r
						trigger.Step = "inbox.routine_trigger_ready." + copy
						results = append(results, trigger)
						if copy == "open" && e == nil {
							read, readErr := p.markTriggerRead(r.ID)
							if readErr != nil {
								read.Status = "MISSING"
								read.Detail = readErr.Error()
								failures = append(failures, readErr)
							}
							results = append(results, read)
						}
					}
				}
			case "automation_enqueue_failed", "memory_consolidation":
				// A missing routine is skipped before enqueue, while disabling
				// one fails at execution. Neither is a pending-store failure.
				// Manual consolidation does not enable proposal mode.
				results = append(results, datasetStepResult{Step: "inbox." + kind, Status: "PREREQ", Detail: "needs server scenario (PR #5707)"})
			}
			cards, e := p.cards(kind)
			if e != nil {
				failures = append(failures, e)
				return
			}
			history := 0
			for _, card := range cards {
				if card.State == "resolved" {
					history++
				}
			}
			summary = fmt.Sprintf("%s active=%d resolved=%d\n", kind, len(cards)-history, history)

		}(&outcomes[i], kind)
	}
	wg.Wait()
	var results []datasetStepResult
	var failures []error
	for _, o := range outcomes {
		results = append(results, o.results...)
		failures = append(failures, o.failures...)
		if o.summary != "" {
			fmt.Fprint(out, o.summary)
		}
	}
	actions, err := p.moreActions(ctx, out)
	results = append(results, actions...)
	failures = append(failures, err)
	return results, errors.Join(failures...)
}
