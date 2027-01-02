package pipeline

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// HeldAction is what a held crewship call's approval asks about, read back
// from the waitpoint prompt awaitCrewshipApproval wrote (Chat v5 K3): the
// verb, a phrase completing "Allow <agent> to …?" and the payload a person
// should see before deciding.
type HeldAction struct {
	Verb    string
	Summary string
	// Preview is the call's main text (a comment body, an issue title, a
	// task) when it has one, otherwise the arguments as shown on the card.
	Preview string
}

const (
	heldPromptPrefix = "The crew's autonomy level ("
	heldStepMarker   = ". Step "
	heldRunMarker    = " will run "
	heldArgsMarker   = " with these arguments once approved:\n\n"
)

// DescribeHeldAction parses a held crewship approval's prompt, anchored on
// the exact shape awaitCrewshipApproval writes: the fixed prefix, the quoted
// step id, the verb (one token) and the fenced arguments. Text inside the
// arguments can therefore never move the anchors. ok is false for any other
// waitpoint prompt.
func DescribeHeldAction(prompt string) (HeldAction, bool) {
	if !strings.HasPrefix(prompt, heldPromptPrefix) {
		return HeldAction{}, false
	}
	i := strings.Index(prompt, heldStepMarker)
	if i < 0 {
		return HeldAction{}, false
	}
	rest := prompt[i+len(heldStepMarker):]
	step, err := strconv.QuotedPrefix(rest)
	if err != nil {
		return HeldAction{}, false
	}
	rest = rest[len(step):]
	if !strings.HasPrefix(rest, heldRunMarker) {
		return HeldAction{}, false
	}
	rest = rest[len(heldRunMarker):]
	sp := strings.IndexByte(rest, ' ')
	if sp <= 0 || !strings.HasPrefix(rest[sp:], heldArgsMarker) {
		return HeldAction{}, false
	}
	verb := rest[:sp]
	if _, known := crewshipVerbs[verb]; !known {
		return HeldAction{}, false
	}
	shown := rest[sp+len(heldArgsMarker):]
	fence := shown[:len(shown)-len(strings.TrimLeft(shown, "`"))]
	if len(fence) < 3 || !strings.HasPrefix(shown[len(fence):], "json\n") {
		return HeldAction{}, false
	}
	body := shown[len(fence)+len("json\n"):]
	end := strings.Index(body, "\n"+fence)
	if end < 0 {
		return HeldAction{}, false
	}
	raw := body[:end]
	var args map[string]any
	preview := ""
	if json.Unmarshal([]byte(raw), &args) != nil {
		// Truncated arguments: the verb is still certain, the preview is
		// the shown text with secret-named values masked.
		args = nil
		preview = redactSecretJSONText(raw)
	} else if redacted, err := json.Marshal(redactSecretArgs(args)); err == nil {
		preview = string(redacted)
	}
	h := HeldAction{Verb: verb, Summary: heldSummary(verb, args), Preview: preview}
	if text := heldPreviewText(verb, args); text != "" {
		h.Preview = text
	}
	return h, true
}

// RedactedValue replaces the value of a secret-named argument.
const RedactedValue = "••••"

var (
	secretArgName = regexp.MustCompile(`(?i)(^key$|password|passwd|secret|token|api[_-]?key|private[_-]?key|^auth$|authorization|credential|cookie|session)`)
	// A quoted key whose name looks secret, and its value: a string (closed
	// or cut off by truncation) or a bare scalar.
	secretJSONPair = regexp.MustCompile(`("(?:[^"\\]|\\.)*"\s*:\s*)("(?:[^"\\]|\\.)*(?:"|$)|[^,}\]\s{\["]+)`)
)

// redactSecretArgs masks, recursively through maps and arrays, every value
// whose key names a secret.
func redactSecretArgs(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if secretArgName.MatchString(k) {
				out[k] = RedactedValue
				continue
			}
			out[k] = redactSecretArgs(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redactSecretArgs(val)
		}
		return out
	}
	return v
}

// redactSecretJSONText masks secret-named values in JSON text that does not
// parse (cut off by the approval card's length bound).
func redactSecretJSONText(s string) string {
	return secretJSONPair.ReplaceAllStringFunc(s, func(pair string) string {
		m := secretJSONPair.FindStringSubmatch(pair)
		name, err := strconv.Unquote(strings.TrimRight(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m[1]), ":")), " "))
		if err != nil || !secretArgName.MatchString(name) {
			return pair
		}
		return m[1] + `"` + RedactedValue + `"`
	})
}

func argText(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return strings.TrimSpace(v)
}

func heldSummary(verb string, args map[string]any) string {
	quote := func(s string) string {
		if len([]rune(s)) > 80 {
			s = string([]rune(s)[:79]) + "…"
		}
		return "“" + s + "”"
	}
	switch verb {
	case "issue.create":
		if t := argText(args, "title"); t != "" {
			return "create the issue " + quote(t)
		}
		return "create an issue"
	case "issue.update":
		if id := argText(args, "identifier"); id != "" {
			return "update " + id
		}
		return "update an issue"
	case "issue.comment":
		if id := argText(args, "identifier"); id != "" {
			return "comment on " + id
		}
		return "comment on an issue"
	case "issue.link":
		if a, b := argText(args, "identifier"), argText(args, "target_identifier"); a != "" && b != "" {
			return fmt.Sprintf("link %s to %s", a, b)
		}
		return "link two issues"
	case "assignment.create":
		if s := argText(args, "target_slug"); s != "" {
			return "assign work to " + s
		}
		return "assign work to another agent"
	case "escalation.create":
		return "ask a person for help"
	case "page.create":
		if n := argText(args, "name"); n != "" {
			return "create the page " + quote(n)
		}
		return "create a page"
	case "page.write":
		if p := argText(args, "page"); p != "" {
			return "write to the page " + p
		}
		return "write to a page"
	}
	return "run " + verb
}

func heldPreviewText(verb string, args map[string]any) string {
	switch verb {
	case "issue.comment":
		return argText(args, "body")
	case "issue.create":
		t, d := argText(args, "title"), argText(args, "description")
		if d != "" {
			return t + "\n\n" + d
		}
		return t
	case "assignment.create":
		return argText(args, "task")
	case "escalation.create":
		return argText(args, "reason")
	}
	return ""
}
