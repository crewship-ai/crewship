package pages

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// The kinds of rules a panel can have that act outside its page.
const (
	RuleRefresh   = "refresh"
	RuleWake      = "wake"
	RuleOnFailure = "on_failure"
	RulePublic    = "public"
)

// Rule is one declaration of a page that acts outside it.
type Rule struct {
	PanelID string
	Kind    string
	// Fingerprint identifies the content of the rule, so a changed rule is a new
	// one. The record of who set a rule is found by it.
	Fingerprint string
	// Target is the routine a refresh runs, the crew an issue goes to, or the
	// crew whose panel is public.
	Target string
	// Gate is the position of a wake gate.
	Gate int
	// PanelOwner is the panel's `crew/<slug>`; Effect says in plain English what
	// the rule does.
	PanelOwner, Effect string
}

func ruleFingerprint(parts ...string) string {
	raw, _ := json.Marshal(parts) // strings always marshal
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// RulesOf lists the rules of a validated document.
func RulesOf(doc *Document) []Rule {
	if doc == nil {
		return nil
	}
	var out []Rule
	owners := map[string]string{}
	for _, p := range doc.Spec.Panels {
		owners[p.ID] = p.Owner
		if p.Public {
			out = append(out, Rule{PanelID: p.ID, Kind: RulePublic, PanelOwner: p.Owner,
				Target:      strings.TrimPrefix(p.Owner, "crew/"),
				Effect:      "Shows this panel's data to anyone who has a public link to the page.",
				Fingerprint: ruleFingerprint(p.Owner, p.Producer, string(p.Schema))})
		}
		if gates, err := CompileWakeGates(p); err == nil {
			for _, g := range gates {
				when := g.When.String()
				if g.For > 0 {
					when += " for " + g.For.String()
				}
				effect := fmt.Sprintf("Creates an issue for crew/%s when this is true: %s.", g.CrewSlug, when)
				if g.Writes != "" {
					effect += fmt.Sprintf(" The issue asks the agent to write its answer to panel %q.", g.Writes)
				}
				out = append(out, Rule{PanelID: p.ID, Kind: RuleWake, Target: g.CrewSlug, Gate: g.Index, PanelOwner: p.Owner,
					Effect:      effect,
					Fingerprint: ruleFingerprint(p.Producer, g.When.String(), g.For.String(), g.CrewSlug, g.Writes)})
			}
		}
		if crew, err := OnFailureCrewSlug(p.OnFailure); err == nil && crew != "" {
			// The SLA is when this rule triggers; 5m and 300s are the same one.
			sla, _ := p.SLADuration()
			out = append(out, Rule{PanelID: p.ID, Kind: RuleOnFailure, Target: crew, PanelOwner: p.Owner,
				Effect:      fmt.Sprintf("Creates an issue for crew/%s when the panel fails or gets no new data for %s.", crew, sla),
				Fingerprint: ruleFingerprint(p.Producer, sla.String(), crew)})
		}
	}
	for _, t := range RefreshTriggers(doc) {
		when := "the page's panels change"
		if t.On == RefreshOnWake {
			when = "a wake rule on this page fires"
		}
		out = append(out, Rule{PanelID: t.PanelID, Kind: RuleRefresh, Target: t.RoutineSlug, PanelOwner: owners[t.PanelID],
			Effect:      fmt.Sprintf("Runs routine %q each time %s.", t.RoutineSlug, when),
			Fingerprint: ruleFingerprint(string(t.On), t.RoutineSlug)})
	}
	return out
}
