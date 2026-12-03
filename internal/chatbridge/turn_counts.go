package chatbridge

import "github.com/crewship-ai/crewship/internal/orchestrator"

// turnStepCounter counts what one chat turn did, for the end-of-reply line
// "time · n steps · n retries · cost" (Chat v5 V6).
//
// A step is one tool call. A runtime that re-emits the same call (streamed
// input, then the final input) is counted once by its tool id; without an id,
// a call that repeats the previous id-less call exactly (same tool, same
// input) is that re-emit, not a new step. A retry is one
// model_retry the runtime announced; a runtime that repeats the announcement
// for the same attempt counts once.
type turnStepCounter struct {
	seenTools   map[string]bool
	steps       int
	retries     int
	lastAttempt int
	lastAnon    string
}

func (c *turnStepCounter) observe(event orchestrator.AgentEvent) {
	switch event.Type {
	case "tool_call":
		id := metaStringOf(event.Metadata, "tool_id")
		if id != "" {
			if c.seenTools == nil {
				c.seenTools = map[string]bool{}
			}
			if c.seenTools[id] {
				return
			}
			c.seenTools[id] = true
		} else {
			anon := metaStringOf(event.Metadata, "tool") + "\x00" + metaStringOf(event.Metadata, "tool_name") + "\x00" + event.Content
			if anon == c.lastAnon {
				return
			}
			c.lastAnon = anon
		}
		c.steps++
	case orchestrator.ModelRetryEventType:
		attempt := 0
		if m, ok := event.Metadata.(map[string]any); ok {
			switch v := m["attempt"].(type) {
			case int:
				attempt = v
			case float64:
				attempt = int(v)
			}
		}
		if attempt > 0 && attempt == c.lastAttempt {
			return
		}
		c.lastAttempt = attempt
		c.retries++
	}
}

// stamp writes the counts onto a result event's metadata.
func (c *turnStepCounter) stamp(meta map[string]any) {
	meta["steps"] = c.steps
	meta["retries"] = c.retries
}

func metaStringOf(metadata any, key string) string {
	m, ok := metadata.(map[string]any)
	if !ok {
		return ""
	}
	v, _ := m[key].(string)
	return v
}
