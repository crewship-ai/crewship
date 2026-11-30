package main

import (
	"context"
	"errors"
	"net/url"
	"time"
)

type producerSchedule struct {
	ID, Name, Timezone string
	Target             string `json:"target_pipeline_id" yaml:"target_pipeline_id"`
	Version            int    `json:"target_pipeline_version" yaml:"target_pipeline_version"`
	Enabled            bool
	Cron               string    `json:"cron_expr" yaml:"cron_expr"`
	Policy             string    `json:"catchup_policy" yaml:"catchup_policy"`
	MaxFailures        int       `json:"max_consecutive_failures" yaml:"max_consecutive_failures"`
	Reason             string    `json:"disabled_reason" yaml:"disabled_reason"`
	Next               time.Time `json:"next_run_at" yaml:"next_run_at"`
}

func missedCardFor(card producerCard, ws, schedule string) bool {
	if card.ID == "" || card.Workspace != ws || card.Kind != "schedule_missed" || card.Payload.Schedule != schedule || card.Payload.Policy != "skip" || card.Payload.Missed < 2 {
		return false
	}
	prefix := schedule + ":"
	if len(card.Source) <= len(prefix) || card.Source[:len(prefix)] != prefix {
		return false
	}
	_, err := time.Parse(time.RFC3339, card.Source[len(prefix):])
	return err == nil
}

// A disabled minute schedule retains its next due time. Enabling it after
// two real occurrences lets the ordinary scheduler record a catch-up skip.
// If the client disconnects, the pinned failing transform trips the breaker
// at the next on-time occurrence.
func (p inboxProducer) missedSchedule(ctx context.Context, slug, pipeline, hash string, before []producerCard) (string, error) {
	var version struct {
		Hash    string `json:"definition_hash" yaml:"definition_hash"`
		Version int
	}
	if err := opsRequest(p.c, "GET", p.root+"/pipelines/"+slug+"/versions/1", nil, &version); err != nil {
		return "", err
	}
	if version.Hash != hash || version.Version != 1 {
		return "", errors.New("missed schedule requires its original routine version")
	}
	path := p.root + "/pipeline-schedules"
	var list []producerSchedule
	if err := opsRequest(p.c, "GET", path, nil, &list); err != nil {
		return "", err
	}
	var s producerSchedule
	for _, row := range list {
		if row.Name == storyBySlug(slug).Name {
			if s.ID != "" {
				return "", errors.New("ambiguous demo schedule")
			}
			s = row
		}
	}
	if s.ID == "" {
		if err := opsRequest(p.c, "POST", path, map[string]any{"name": storyBySlug(slug).Name, "target_pipeline_id": pipeline, "target_pipeline_version": 1, "enabled": false, "cron_expr": "* * * * *", "timezone": "UTC", "catchup_policy": "skip", "max_consecutive_failures": 1}, &s); err != nil {
			return "", err
		}
	}
	if s.ID == "" || s.Target != pipeline || s.Version != 1 || s.Name != storyBySlug(slug).Name || s.Cron != "* * * * *" || s.Timezone != "UTC" || s.Policy != "skip" || s.MaxFailures != 1 {
		return "", errors.New("demo catch-up schedule differs from catalog")
	}
	schedulePath := path + "/" + url.PathEscape(s.ID)
	for _, card := range before {
		if missedCardFor(card, p.ws, s.ID) {
			if s.Enabled {
				if err := opsRequest(p.c, "PATCH", schedulePath, map[string]bool{"enabled": false}, nil); err != nil {
					return "", err
				}
			}
			return s.ID, nil
		}
	}
	if !s.Enabled {
		if s.Reason != "" || s.Next.IsZero() {
			return "", errors.New("demo catch-up schedule was stopped or has no due time")
		}
		timer := time.NewTimer(time.Until(s.Next.Add(61 * time.Second)))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
		}
		if err := opsRequest(p.c, "PATCH", schedulePath, map[string]bool{"enabled": true}, nil); err != nil {
			return "", err
		}
	}
	for {
		cards, err := p.cards("schedule_missed")
		if err != nil {
			return "", err
		}
		for _, card := range cards {
			if missedCardFor(card, p.ws, s.ID) {
				if err = opsRequest(p.c, "PATCH", schedulePath, map[string]bool{"enabled": false}, nil); err != nil {
					return "", err
				}
				return s.ID, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", errors.New("no skipped schedule occurrence observed")
		case <-time.After(2 * time.Second):
		}
	}
}
