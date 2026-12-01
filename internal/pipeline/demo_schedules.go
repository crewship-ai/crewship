package pipeline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const demoScheduleDefinition = `{"dsl_version":"1.0","name":"Dispatch count","steps":[{"id":"count","type":"transform","transform":{"input":"{{ inputs.batch }}","expression":".count"}}],"inputs":[{"name":"batch","type":"string","default":"{}"}]}`
const demoScheduleSlug = "dispatch-count"

func (s *PipelineScheduler) demoTarget(ctx context.Context, ws, owner string) (*Pipeline, int, error) {
	p, err := s.pipelines.GetBySlug(ctx, ws, demoScheduleSlug)
	if errors.Is(err, ErrNotFound) {
		var dsl DSL
		if err := json.Unmarshal([]byte(demoScheduleDefinition), &dsl); err != nil {
			return nil, 0, err
		}
		var result *RunResult
		result, err = s.executor.RunDefinition(ctx, &dsl, RunInput{WorkspaceID: ws, Mode: ModeDryRun, Inputs: map[string]any{"batch": `{"count":3}`}})
		if err != nil {
			return nil, 0, err
		}
		if result.Status != "DRY_RUN_OK" {
			return nil, 0, fmt.Errorf("local count routine failed validation")
		}
		now := time.Now()
		p, err = s.pipelines.Save(ctx, SaveInput{WorkspaceID: ws, Slug: demoScheduleSlug, Name: "Dispatch count", DefinitionJSON: demoScheduleDefinition, Author: AuthorMeta{UserID: owner, Via: AuthoredViaUser}, LastTestRunPassed: true, LastTestRunAt: &now})
	}
	if err != nil {
		return nil, 0, err
	}
	var version int
	err = s.store.db.QueryRowContext(ctx, `SELECT version FROM pipeline_versions WHERE pipeline_id=? AND definition_json=? AND COALESCE(chat_origin_id,'')='' ORDER BY version LIMIT 1`, p.ID, demoScheduleDefinition).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	return p, version, err
}

// EnsureDemoSchedule drives only the pinned, local transform above. Schedules
// use stable identities and the ordinary scheduler's occurrence bookkeeping.
func (s *PipelineScheduler) EnsureDemoSchedule(ctx context.Context, ws, owner, key string) (string, bool, error) {
	paused := key == "paused_schedule"
	if !paused && key != "missed_schedule" {
		return "", false, fmt.Errorf("unknown schedule scenario")
	}
	// v2: the schedules carry their plain names; a workspace seeded with the
	// earlier "Demo …" schedules gets new ones instead of the old cards.
	sum := sha256.Sum256([]byte(ws + "\x00" + key + "\x00v2"))
	id := fmt.Sprintf("sched_demo_%x", sum[:12])
	thread := "schedule:" + id + ":missed"
	if paused {
		thread = "schedule:" + id + ":circuit_breaker"
	}
	lookup := func() (string, error) {
		var card string
		err := s.store.db.QueryRowContext(ctx, `SELECT i.id FROM inbox_items i JOIN pipeline_schedules s ON s.id=? AND s.workspace_id=i.workspace_id AND s.deleted_at IS NULL WHERE i.workspace_id=? AND i.thread_key=?`, id, ws, thread).Scan(&card)
		return card, err
	}
	if card, err := lookup(); !errors.Is(err, sql.ErrNoRows) {
		return card, false, err
	}
	p, version, err := s.demoTarget(ctx, ws, owner)
	if p == nil || err != nil {
		return "", false, err
	}
	const annual = "0 0 1 1 *"
	input := SaveScheduleInput{WorkspaceID: ws, Name: "Yearly dispatch count", CronExpr: annual, Timezone: "UTC", TargetPipelineID: p.ID, TargetPipelineVersion: &version, Inputs: map[string]any{"batch": `{"count":3}`}, Enabled: paused, CatchupPolicy: CatchupSkip, CreatorKind: ScheduleCreatorHuman, CreatorUserID: owner}
	now := time.Now().UTC()
	if paused {
		input.Name = "Daily dispatch count"
		input.Inputs = map[string]any{"batch": "1"}
		input.MaxConsecutiveFailures = 2
	}
	sched, err := s.store.GetByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		prepared, err := prepareScheduleWrite(input)
		if err != nil {
			return "", false, err
		}
		if !paused {
			prepared.nextRun = time.Date(now.Year()-2, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		sched, err = insertScheduleRow(ctx, s.store.db, id, prepared)
		if err != nil {
			return "", false, err
		}
	} else if err != nil {
		return "", false, err
	}
	// Never fire the mutable stored target or a subsequently attached wake probe.
	if sched.WorkspaceID != ws || sched.TargetPipelineID != p.ID || sched.TargetPipelineVersion == nil || *sched.TargetPipelineVersion != version || sched.WakePipelineID != "" || sched.ChatOriginID != "" || sched.CronExpr != annual || sched.CatchupPolicy != CatchupSkip || sched.Enabled != paused {
		return "", false, nil
	}
	if paused {
		for attempt := 0; attempt < 2 && sched.ConsecutiveFailures < 2; attempt++ {
			before := sched.ConsecutiveFailures
			sched.InputsJSON = `{"batch":"1"}`
			s.fireSingleOccurrence(ctx, sched, now.Add(time.Duration(before-2)*time.Minute), *sched.NextRunAt, 0)
			sched, err = s.store.GetByID(ctx, id)
			if err != nil {
				return "", false, err
			}
			if sched.ConsecutiveFailures <= before || !sched.Enabled {
				break
			}
		}
	} else if sched.NextRunAt != nil && sched.NextRunAt.Before(time.Date(now.Year()-1, 1, 1, 0, 0, 0, 0, time.UTC)) {
		s.fireOne(ctx, sched)
	}
	card, err := lookup()
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return card, true, err
}
