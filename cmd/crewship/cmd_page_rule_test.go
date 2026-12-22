package main

// cmd_page_rule_test.go — `crewship page rule list|approve` and --approve-rule
// (docs/specs/pages.md §7.1d).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

const (
	pageRuleRoute = "/api/v1/pages/flotila"
	pageRuleHeld  = `"rules_on_hold":[{"panel":"sluzby","rule":"wake","hash":"abc123","effect":"Creates an issue for crew/devops when this is true: value > 1.",
		"reason":"nobody approved it","can_approve":true,"who_can_approve":"a workspace admin"},
		{"panel":"incident","rule":"public","hash":"def456","effect":"Shows this panel's data.","reason":"nobody","can_approve":false,"who_can_approve":"the page's owner"}]`
)

func runPageRuleCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	pageRuleApproveCmd.Flags().VisitAll(func(f *pflag.Flag) {
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	})
	return runPageCLI(t, "", args...)
}

func pageRuleStub(t *testing.T, body string) *clitest.StubServer {
	t.Helper()
	stub := pageStub(t)
	answer := func(_ *http.Request, _ []byte) (int, []byte, string) {
		return http.StatusOK, []byte(`{"slug":"flotila","name":"Flotila",` + body + `}`), "application/json"
	}
	stub.OnGet(pageRuleRoute, answer)
	stub.OnPatch(pageRuleRoute, answer)
	return stub
}

func TestPageCLI_RuleList(t *testing.T) {
	pageRuleStub(t, `"can_edit":true,`+pageRuleHeld)
	out, err := runPageRuleCLI(t, "page", "rule", "list", "flotila")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"sluzby", "wake", "Creates an issue for crew/devops", "abc123", "the page's owner", "nobody approved it"} {
		if !strings.Contains(out, want) {
			t.Errorf("the list lacks %q:\n%s", want, out)
		}
	}
	pageRuleStub(t, `"authored":true,"can_edit":false,"panels":[]`)
	if out, err := runPageRuleCLI(t, "page", "rule", "list", "flotila"); err == nil || !strings.Contains(err.Error(), "can edit page flotila") {
		t.Fatalf("a reader is told %v:\n%s", err, out)
	}
}

// A list the server could not read is not an empty one.
func TestPageCLI_RuleListUnavailable(t *testing.T) {
	stub := pageRuleStub(t, `"can_edit":true,"rules_on_hold_unavailable":true`)
	for _, args := range [][]string{{"list", "flotila"}, {"approve", "flotila", "--panel", "sluzby", "--hash", "abc123", "--yes"}} {
		out, err := runPageRuleCLI(t, append([]string{"page", "rule"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "could not list") || strings.Contains(out, "no rules on hold") {
			t.Fatalf("%s: %v:\n%s", args[0], err, out)
		}
	}
	if n := len(stub.CallsFor("PATCH", pageRuleRoute)); n != 0 {
		t.Fatalf("%d approvals were sent", n)
	}
}

func TestPageCLI_RuleApprove(t *testing.T) {
	stub := pageRuleStub(t, `"can_edit":true,`+pageRuleHeld)
	if _, err := runPageRuleCLI(t, "page", "rule", "approve", "flotila", "--panel", "sluzby", "--yes"); err == nil || !strings.Contains(err.Error(), "--hash") {
		t.Fatalf("without --hash: %v", err)
	}
	if _, err := runPageRuleCLI(t, "page", "rule", "approve", "flotila", "--panel", "sluzby", "--hash", "old", "--yes"); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("with a hash that is not listed: %v", err)
	}
	if n := len(stub.CallsFor("PATCH", pageRuleRoute)); n != 0 {
		t.Fatalf("%d approvals were sent", n)
	}
	if out, err := runPageRuleCLI(t, "page", "rule", "approve", "flotila", "--panel", "sluzby", "--hash", "abc123", "--yes"); err != nil || !strings.Contains(out, "acts with your rights") {
		t.Fatalf("%v:\n%s", err, out)
	}
	calls := stub.CallsFor("PATCH", pageRuleRoute)
	if len(calls) != 1 {
		t.Fatalf("approvals sent = %d", len(calls))
	}
	var body map[string]any
	if err := json.Unmarshal(calls[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(body)
	if string(raw) != `{"approve_rules":[{"hash":"abc123","panel":"sluzby","rule":"wake"}]}` {
		t.Fatalf("body = %s", raw)
	}
}

func TestPageRuleApprovalsFrom(t *testing.T) {
	cmd := newPageProjectCommand()
	publish := findSubcommand(cmd.Commands(), "publish")
	if got, err := pageRuleApprovalsFrom(publish); err != nil || pageWithApprovals(map[string]any{}, got)["approve_rules"] != nil {
		t.Fatalf("nothing named: %v, %v", got, err)
	}
	_ = publish.Flags().Set("approve-rule", "p1/wake")
	if _, err := pageRuleApprovalsFrom(publish); err == nil {
		t.Fatal("a rule without its hash was accepted")
	}
	rollback := findSubcommand(cmd.Commands(), "rollback")
	_ = rollback.Flags().Set("approve-rule", "p1/wake/abc")
	got, err := pageRuleApprovalsFrom(rollback)
	if err != nil || len(got) != 1 || got[0] != (pageRuleApprovalJSON{Panel: "p1", Rule: "wake", Hash: "abc"}) {
		t.Fatalf("%v, %v", got, err)
	}
}
