package api

import (
	"encoding/json"
	"strings"

	"github.com/crewship-ai/crewship/internal/chatentities"
	"github.com/crewship-ai/crewship/internal/inbox"
)

// A question with options (B6) is an ordinary TEXT escalation whose metadata
// carries the options the agent offered. The sidecar's ask_person tool writes
// it (internal/sidecar/ask_person_mcp.go); this file is the read side. The
// escalation stays the single source of truth: the same row answers the chat
// card, the Inbox item and the agent, and the answer is still one string in
// escalations.resolution, so every existing reader keeps working.
//
// The bounds below are repeated in the sidecar on purpose. The sidecar refuses
// a bad call so the agent can fix it; this side refuses to PROJECT anything
// outside them, so a row written by an older or foreign writer degrades to the
// plain free-text question rather than to a broken card.

const (
	askPersonMetadataKind = "ask_person"
	askPersonMinOptions   = 2
	askPersonMaxOptions   = 6
	askPersonLabelMax     = 80
	askPersonDescMax      = 200
)

type askPersonOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

type askPersonSpec struct {
	Kind       string            `json:"kind"`
	Version    int               `json:"version"`
	Options    []askPersonOption `json:"options"`
	AllowOther bool              `json:"allow_other"`
}

// parseAskPersonMetadata returns the options of a question-with-options
// escalation, or ok=false for every other metadata (including none).
func parseAskPersonMetadata(raw string) (askPersonSpec, bool) {
	var spec askPersonSpec
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &spec) != nil {
		return askPersonSpec{}, false
	}
	if spec.Kind != askPersonMetadataKind || spec.Version != 1 || len(spec.Options) < askPersonMinOptions || len(spec.Options) > askPersonMaxOptions {
		return askPersonSpec{}, false
	}
	seen := map[string]bool{}
	recommended := 0
	for _, option := range spec.Options {
		if strings.TrimSpace(option.Label) != option.Label || !cardText(option.Label, 1, askPersonLabelMax) ||
			!cardText(option.Description, 0, askPersonDescMax) || seen[option.Label] ||
			inbox.RedactSecrets(option.Label) != option.Label || inbox.RedactSecrets(option.Description) != option.Description {
			return askPersonSpec{}, false
		}
		seen[option.Label] = true
		if option.Recommended {
			recommended++
		}
	}
	if recommended > 1 {
		return askPersonSpec{}, false
	}
	return spec, true
}

// field is the single answer field the chat card renders: a choice whose
// option value is the label the person sees, so the stored resolution reads
// the same in the Inbox, the journal and the agent's next turn.
func (spec askPersonSpec) field() chatentities.DecisionField {
	options := make([]chatentities.DecisionOption, 0, len(spec.Options))
	for _, option := range spec.Options {
		options = append(options, chatentities.DecisionOption{Value: option.Label, Label: option.Label, Description: option.Description, Recommended: option.Recommended})
	}
	return chatentities.DecisionField{ID: "answer", Type: "choice", Label: "Answer", Required: true, Options: options, AllowOther: spec.AllowOther}
}

// accepts reports whether answer is a valid reply to this question: one of the
// offered labels, or any non-empty text when the agent allowed another answer.
func (spec askPersonSpec) accepts(answer string) bool {
	if spec.AllowOther {
		return strings.TrimSpace(answer) != ""
	}
	for _, option := range spec.Options {
		if option.Label == answer {
			return true
		}
	}
	return false
}
