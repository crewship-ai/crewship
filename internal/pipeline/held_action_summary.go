package pipeline

import (
	"encoding/json"
	"fmt"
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
	heldRunMarker  = " will run "
	heldArgsMarker = " with these arguments once approved:\n\n"
)

// DescribeHeldAction parses a held crewship approval's prompt. ok is false
// for any other waitpoint prompt.
func DescribeHeldAction(prompt string) (HeldAction, bool) {
	i := strings.LastIndex(prompt, heldRunMarker)
	if i < 0 {
		return HeldAction{}, false
	}
	rest := prompt[i+len(heldRunMarker):]
	j := strings.Index(rest, heldArgsMarker)
	if j <= 0 {
		return HeldAction{}, false
	}
	verb := rest[:j]
	if _, known := crewshipVerbs[verb]; !known {
		return HeldAction{}, false
	}
	shown := rest[j+len(heldArgsMarker):]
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
	if json.Unmarshal([]byte(raw), &args) != nil {
		// Truncated arguments: the verb is still certain.
		args = nil
	}
	h := HeldAction{Verb: verb, Summary: heldSummary(verb, args), Preview: raw}
	if text := heldPreviewText(verb, args); text != "" {
		h.Preview = text
	}
	return h, true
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
