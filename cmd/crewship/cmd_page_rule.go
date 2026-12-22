package main

// cmd_page_rule.go — `crewship page rule list|approve`: the rules of a page that
// wait for somebody to allow them (docs/specs/pages.md §7.1d).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type pageRuleOnHoldJSON struct {
	Panel         string `json:"panel" yaml:"panel"`
	PanelTitle    string `json:"panel_title,omitempty" yaml:"panel_title,omitempty"`
	Rule          string `json:"rule" yaml:"rule"`
	Hash          string `json:"hash" yaml:"hash"`
	Effect        string `json:"effect" yaml:"effect"`
	Reason        string `json:"reason" yaml:"reason"`
	CanApprove    bool   `json:"can_approve" yaml:"can_approve"`
	WhoCanApprove string `json:"who_can_approve" yaml:"who_can_approve"`
}

type pageRulesOnHoldJSON struct {
	Page  string               `json:"page" yaml:"page"`
	Rules []pageRuleOnHoldJSON `json:"rules_on_hold" yaml:"rules_on_hold"`
}

// pageRuleApprovalJSON names one rule by the content it was listed with.
type pageRuleApprovalJSON struct {
	Panel string `json:"panel" yaml:"panel"`
	Rule  string `json:"rule" yaml:"rule"`
	Hash  string `json:"hash" yaml:"hash"`
}

var pageRuleCmd = &cobra.Command{
	Use:   "rule",
	Short: "List the rules of a page that are on hold, and allow one",
	Long: `A panel's refresh, wake and on_failure rules, and public: true, act for the
person who set them. A rule nobody with the right stands behind is on hold:
one an agent or a routine saved, one brought back by a rollback, or one whose
author lost the right.

  crewship page rule list flotila
  crewship page rule approve flotila --panel sluzby --hash 5f0c...

Saving the page does not allow a rule. Only naming it here, or choosing Allow
in the page editor, does.`,
}

// pageRulesOnHold reads the list off the page itself.
func pageRulesOnHold(client *cli.Client, slug string) (pageRulesOnHoldJSON, error) {
	out := pageRulesOnHoldJSON{Page: slug, Rules: []pageRuleOnHoldJSON{}}
	resp, err := client.Get("/api/v1/pages/" + pagePathEscape(slug))
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if err := pageCheckError(resp); err != nil {
		return out, err
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return out, fmt.Errorf("read response: %w", err)
	}
	var page struct {
		Authored bool                 `json:"authored" yaml:"authored"`
		Rules    []pageRuleOnHoldJSON `json:"rules_on_hold" yaml:"rules_on_hold"`
		Missing  bool                 `json:"rules_on_hold_unavailable" yaml:"rules_on_hold_unavailable"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return out, fmt.Errorf("decode response: %w", err)
	}
	if !page.Authored {
		return out, cli.WithExitCode(fmt.Errorf("only somebody who can edit page %s can see its rules", slug), cli.ExitAuth)
	}
	if page.Missing {
		return out, fmt.Errorf("the server could not list the rules on hold of page %s; try again later", slug)
	}
	if page.Rules != nil {
		out.Rules = page.Rules
	}
	return out, nil
}

var pageRuleListCmd = &cobra.Command{
	Use:   "list <slug>",
	Short: "List the rules that are on hold: what each would do, why it waits, and who can allow it",
	Long: `List the page's rules that are on hold. A rule on a panel you cannot open is
not listed.

  crewship page rule list flotila

The hash stands for the rule as it is listed. Pass it to
"crewship page rule approve"; if the rule changes in between, the approval is
refused.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := pageClient()
		if err != nil {
			return err
		}
		out, err := pageRulesOnHold(client, args[0])
		if err != nil {
			return err
		}
		f := newFormatter()
		switch f.Format {
		case "json", "yaml", "ndjson":
			raw, err := json.Marshal(out)
			if err != nil {
				return err
			}
			return pageEmitMachine(f, raw, `{"rules_on_hold":[]}`)
		}
		if len(out.Rules) == 0 {
			if f.Format != "quiet" {
				fmt.Printf("Page %s has no rules on hold.\n", args[0])
			}
			return nil
		}
		rows := make([][]string, 0, len(out.Rules))
		for _, r := range out.Rules {
			who := "you"
			if !r.CanApprove {
				who = r.WhoCanApprove
			}
			rows = append(rows, []string{r.Panel, r.Rule, r.Effect, r.Reason, who, r.Hash})
		}
		f.Table([]string{"PANEL", "RULE", "WHAT IT DOES", "WHY IT WAITS", "WHO CAN ALLOW IT", "HASH"}, rows)
		return nil
	},
}

var pageRuleApproveCmd = &cobra.Command{
	Use:   "approve <slug>",
	Short: "Allow one rule on hold, which then acts with your rights",
	Long: `Allow one rule that is on hold. From then on it acts with your rights, and it
stops if you lose them.

  crewship page rule list flotila
  crewship page rule approve flotila --panel sluzby --hash 5f0c...

You need the right to do yourself what the rule does. --hash is the one the
list printed: if the rule has changed since, nothing is approved. Nothing else
on the page changes.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		panel, hash := strings.TrimSpace(mustFlagString(cmd, "panel")), strings.TrimSpace(mustFlagString(cmd, "hash"))
		if panel == "" || hash == "" {
			return cli.WithExitCode(errors.New(
				"--panel and --hash are required: run `crewship page rule list "+args[0]+"` to see the rules on hold"),
				cli.ExitValidation)
		}
		client, err := pageClient()
		if err != nil {
			return err
		}
		listed, err := pageRulesOnHold(client, args[0])
		if err != nil {
			return err
		}
		var rule *pageRuleOnHoldJSON
		for i := range listed.Rules {
			if listed.Rules[i].Panel == panel && listed.Rules[i].Hash == hash {
				rule = &listed.Rules[i]
			}
		}
		if rule == nil {
			return cli.WithExitCode(fmt.Errorf(
				"panel %q has no rule on hold with that hash: it has changed or is no longer on hold; run `crewship page rule list %s` again", panel, args[0]),
				cli.ExitConflict)
		}
		if err := confirmAction(cmd, fmt.Sprintf(
			"Allow the %s rule on panel %s? %s Now %s. It will act with your rights.", rule.Rule, panel, rule.Effect, rule.Reason)); err != nil {
			return err
		}
		resp, err := client.Patch("/api/v1/pages/"+pagePathEscape(args[0]),
			map[string]any{"approve_rules": []pageRuleApprovalJSON{{Panel: panel, Rule: rule.Rule, Hash: hash}}})
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("read response: %w", err)
		}
		f := newFormatter()
		switch f.Format {
		case "json", "yaml", "ndjson":
			return pageEmitMachine(f, raw, "{}")
		}
		fmt.Printf("Allowed the %s rule on %s/%s. It acts with your rights.\n", rule.Rule, args[0], panel)
		return nil
	},
}

// pagePrintRulesOnHold says after a save that it allowed nothing.
func pagePrintRulesOnHold(page pageJSON) {
	if page.RulesOnHoldUnavailable {
		fmt.Printf("The server could not list the rules on hold. See: crewship page rule list %s\n", page.Slug)
	}
	if n := len(page.RulesOnHold); n > 0 {
		fmt.Printf("%d rule(s) on hold; saving approved nothing. See: crewship page rule list %s\n", n, page.Slug)
	}
}

// pageRuleApprovalsFrom reads --approve-rule of a publication.
func pageRuleApprovalsFrom(cmd *cobra.Command) ([]pageRuleApprovalJSON, error) {
	values, _ := cmd.Flags().GetStringArray("approve-rule")
	out := make([]pageRuleApprovalJSON, 0, len(values))
	for _, value := range values {
		parts := strings.Split(value, "/")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return nil, fmt.Errorf("--approve-rule expects panel/rule/hash from `crewship page project review`, got %q", value)
		}
		out = append(out, pageRuleApprovalJSON{Panel: parts[0], Rule: parts[1], Hash: parts[2]})
	}
	return out, nil
}

// pageWithApprovals adds the approvals to a publish request. An empty list stays
// out, so a server that does not know the field still accepts the request.
func pageWithApprovals(body map[string]any, approvals []pageRuleApprovalJSON) map[string]any {
	if len(approvals) > 0 {
		body["approve_rules"] = approvals
	}
	return body
}

func pageAddApproveRuleFlag(cmd *cobra.Command) {
	cmd.Flags().StringArray("approve-rule", nil,
		"Allow a rule the review lists in rules_on_hold, as panel/rule/hash; repeatable. It acts with your rights. Rules not named are published on hold")
}

func init() {
	pageRuleApproveCmd.Flags().String("panel", "", "The panel the rule is on")
	pageRuleApproveCmd.Flags().String("hash", "", "The rule's hash, from `crewship page rule list <slug>`")
	pageRuleApproveCmd.Flags().BoolP("yes", "y", false, "Skip the interactive confirmation prompt")
	pageRuleCmd.AddCommand(pageRuleListCmd)
	pageRuleCmd.AddCommand(pageRuleApproveCmd)
	pageCmd.AddCommand(pageRuleCmd)
}
