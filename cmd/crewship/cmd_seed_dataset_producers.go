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
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
)

const producerMarker = "Full demo dataset: inbox producer evidence."

type producerCard struct {
	ID, Kind, State string
	Source          string `json:"source_id"`
	Workspace       string `json:"workspace_id"`
	Payload         struct {
		Pipeline string `json:"pipeline_id"`
		Schedule string `json:"schedule_id"`
		Slug     string
	}
}

type inboxProducer struct {
	c              *cli.Client
	ws, crew, root string
}

func (p inboxProducer) cards(kind string) ([]producerCard, error) {
	var cards []producerCard
	cursor := ""
	for {
		var page struct {
			Rows []producerCard
			Next string `json:"next_cursor"`
			More bool   `json:"has_more"`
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

func (p inboxProducer) routine(slug, kind string) (string, error) {
	var def map[string]any
	if err := json.Unmarshal([]byte(seeddata.OpsReceiptDefinition), &def); err != nil {
		return "", err
	}
	def["name"] = slug
	body := map[string]any{"slug": slug, "name": slug, "description": producerMarker, "author_crew_id": p.crew, "skip_test_gate": true, "definition": def}
	switch kind {
	case "escalation":
		body["trigger"] = map[string]any{"kind": "schedule", "timezone": "UTC", "cron": "0 12 1 1 *"}
		body["activation"] = "draft"
	case "webhook_fire_failed":
		def["inputs"] = []map[string]any{{"name": "receipt", "label": "Dispatch receipt", "type": "string", "widget": "select", "options": []string{"confirmed"}, "required": true}}
	case "schedule_circuit_breaker_tripped":
		def["steps"] = []map[string]any{{"id": "receipt", "type": "transform", "transform": map[string]string{"input": "{}", "expression": ".receipt"}}}
		body["trigger"] = map[string]any{"kind": "schedule", "timezone": "UTC", "cron": "* * * * *", "max_consecutive_failures": 1}
	}
	var expected any
	raw, err := json.Marshal(def)
	if err != nil {
		return "", err
	}
	if err = json.Unmarshal(raw, &expected); err != nil {
		return "", err
	}
	path := p.root + "/pipelines/" + slug
	var routine struct {
		ID, Description, Status string
		Crew                    string `json:"author_crew_id"`
		Definition              any
	}
	if err = opsRequest(p.c, "GET", path, nil, &routine); err == opsHTTPError(404) {
		if err = opsRequest(p.c, "POST", p.root+"/pipelines/save", body, nil); err == nil {
			err = opsRequest(p.c, "GET", path, nil, &routine)
		}
	}
	if err != nil {
		return "", err
	}
	if routine.ID == "" || routine.Crew != p.crew || routine.Status != "active" || routine.Description != producerMarker || !reflect.DeepEqual(expected, routine.Definition) {
		return "", errors.New("inbox routine differs from catalog")
	}
	return routine.ID, nil
}

func (p inboxProducer) webhookFailures(ctx context.Context, slug, pipeline string) (string, error) {
	path := p.root + "/pipeline-webhooks"
	var rows []opsWebhook
	if err := opsRequest(p.c, "GET", path, nil, &rows); err != nil {
		return "", err
	}
	var id string
	for _, h := range rows {
		if h.Name == slug {
			if id != "" || h.Target != pipeline {
				return "", errors.New("ambiguous inbox webhook")
			}
			id = h.ID
		}
	}
	if id != "" {
		return id, nil
	}
	var h struct {
		ID, Token string
		Secret    string `json:"signing_secret"`
	}
	if err := opsRequest(p.c, "POST", path, map[string]any{"name": slug, "target_pipeline_id": pipeline, "rate_limit_per_min": 5}, &h); err != nil {
		return "", err
	}
	if h.ID == "" || h.Token == "" || h.Secret == "" {
		return "", errors.New("missing webhook delivery credentials")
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
	}
	return h.ID, nil
}

func (p inboxProducer) exercise(ctx context.Context, kind, copy string) (datasetStepResult, error) {
	result := datasetStepResult{Step: "inbox." + kind + "." + copy}
	slug := "demo-inbox-" + strings.ReplaceAll(kind, "_", "-") + "-" + copy
	pipeline, err := p.routine(slug, kind)
	if err != nil {
		return result, err
	}
	var source string
	if kind == "webhook_fire_failed" {
		source, err = p.webhookFailures(ctx, slug, pipeline)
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
					Target  string `json:"target_pipeline_id"`
					Reason  string `json:"disabled_reason"`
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
			result.Status = "EXISTING"
			if copy == "open" && card.State == "resolved" {
				return result, errors.New("demo inbox example was already resolved")
			}
			if copy == "history" && card.State != "resolved" {
				if kind == "escalation" {
					err = opsRequest(p.c, "POST", p.root+"/pipeline-schedules/"+url.PathEscape(card.Payload.Schedule)+"/activate", map[string]any{}, nil)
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
	p := inboxProducer{c, ws, crew, "/api/v1/workspaces/" + url.PathEscape(ws)}
	var results []datasetStepResult
	var failures []error
	for _, kind := range []string{"escalation", "run_needs_human", "webhook_fire_failed", "automation_enqueue_failed", "schedule_missed", "schedule_circuit_breaker_tripped", "memory_consolidation"} {
		switch kind {
		case "escalation", "webhook_fire_failed", "schedule_circuit_breaker_tripped":
			for _, copy := range []string{"open", "history"} {
				window, cancel := context.WithTimeout(ctx, 150*time.Second)
				r, e := p.exercise(window, kind, copy)
				cancel()
				if e != nil {
					r.Status = "MISSING"
					r.Detail = e.Error()
					failures = append(failures, fmt.Errorf("%s: %w", r.Step, e))
				}
				results = append(results, r)
			}
		default:
			results = append(results, datasetStepResult{Step: "inbox." + kind, Status: "PREREQ", Detail: "needs server scenario (PR #5707)"})
		}
		cards, e := p.cards(kind)
		if e != nil {
			failures = append(failures, e)
			continue
		}
		history := 0
		for _, card := range cards {
			if card.State == "resolved" {
				history++
			}
		}
		fmt.Fprintf(out, "%s active=%d resolved=%d\n", kind, len(cards)-history, history)
	}
	return results, errors.Join(failures...)
}
