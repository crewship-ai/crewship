package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// heldPrompt builds the prompt exactly as awaitCrewshipApproval does.
func heldPrompt(t *testing.T, verb string, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	binding := CrewshipApprovalBinding("op", verb, args)
	return fmt.Sprintf("The crew's autonomy level (%s) requires approval for %s. Step %q will run %s with these arguments once approved:\n\n%s", "supervised", "issue_write", "notify", verb, argsForPrompt(raw, binding))
}

func TestDescribeHeldAction(t *testing.T) {
	cases := []struct {
		verb          string
		args          map[string]any
		summary, prev string
	}{
		{"issue.comment", map[string]any{"identifier": "CRE-12", "body": "Weekly scan · 3 loans moved"}, "comment on CRE-12", "Weekly scan · 3 loans moved"},
		{"issue.create", map[string]any{"title": "Overdue loans", "description": "Three loans"}, "create the issue “Overdue loans”", "Overdue loans\n\nThree loans"},
		{"assignment.create", map[string]any{"target_slug": "scout", "task": "Check the ledger", "chat_id": "c"}, "assign work to scout", "Check the ledger"},
		{"page.write", map[string]any{"page": "pg_1", "panel": "p", "data": map[string]any{"x": 1}}, "write to the page pg_1", `{"data":{"x":1},"page":"pg_1","panel":"p"}`},
	}
	for _, tc := range cases {
		t.Run(tc.verb, func(t *testing.T) {
			got, ok := DescribeHeldAction(heldPrompt(t, tc.verb, tc.args))
			if !ok || got.Verb != tc.verb || got.Summary != tc.summary || got.Preview != tc.prev {
				t.Fatalf("DescribeHeldAction = %+v, %v; want summary %q preview %q", got, ok, tc.summary, tc.prev)
			}
		})
	}
	t.Run("truncated arguments keep the verb", func(t *testing.T) {
		got, ok := DescribeHeldAction(heldPrompt(t, "issue.comment", map[string]any{"identifier": "CRE-1", "body": strings.Repeat("x", approvalArgsShown)}))
		if !ok || got.Summary != "comment on an issue" || got.Preview == "" {
			t.Fatalf("DescribeHeldAction = %+v, %v", got, ok)
		}
	})
	for _, prompt := range []string{"", "Approve the weekly post", "Step \"x\" will run rm -rf with these arguments once approved:\n\n```json\n{}\n```"} {
		if _, ok := DescribeHeldAction(prompt); ok {
			t.Fatalf("a plain approval prompt parsed as a held action: %q", prompt)
		}
	}
}
