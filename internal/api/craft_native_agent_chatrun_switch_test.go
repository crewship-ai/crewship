package api

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// One instance switch (owner decision, 7 Dec 2026): with the instance
// administrator's agents in Word and Sheet on, an agent may change the Sheet
// attached to a message in the person's own private chat with no further
// setting. The workspace flag and the creation policy only narrow; with the
// switch off everything is as before. Measured on the real path, like
// TestChatRunSheetScenarioWhoMayChangeTheSheet: the access API, the message
// through the bridge and the agent's first call through the sidecar.
func TestChatRunSheetScenarioOneInstanceSwitch(t *testing.T) {
	const (
		policyNone           = "none"
		policyWithCrew       = "saved with the crew"
		policyWithoutCrew    = "saved without the crew"
		policyDisabled       = "saved disabled"
		flagNoOverride       = ""
		flagWorkspaceOn      = "on"
		flagWorkspaceOff     = "off"
		attached, unattached = true, false
	)
	for name, tc := range map[string]struct {
		agents bool
		flag   string
		policy string
		attach bool
		reason string // "" means the agent may change the Sheet
	}{
		"agents off, nothing configured":             {flag: flagNoOverride, policy: policyNone, attach: attached, reason: CraftSheetReasonFeatureOff},
		"agents off, flag on, no saved policy":       {flag: flagWorkspaceOn, policy: policyNone, attach: attached, reason: CraftSheetReasonAgentPolicy},
		"agents off, saved policy, flag not set":     {flag: flagNoOverride, policy: policyWithCrew, attach: attached, reason: CraftSheetReasonFeatureOff},
		"agents off, flag on and saved policy":       {flag: flagWorkspaceOn, policy: policyWithCrew, attach: attached},
		"agents on, nothing configured":              {agents: true, flag: flagNoOverride, policy: policyNone, attach: attached},
		"agents on, nothing configured, no chip":     {agents: true, flag: flagNoOverride, policy: policyNone, attach: unattached, reason: CraftSheetReasonNotAttached},
		"agents on, workspace flag override off":     {agents: true, flag: flagWorkspaceOff, policy: policyNone, attach: attached, reason: CraftSheetReasonFeatureOff},
		"agents on, saved policy without the crew":   {agents: true, flag: flagNoOverride, policy: policyWithoutCrew, attach: attached, reason: CraftSheetReasonAgentPolicy},
		"agents on, saved disabled policy":           {agents: true, flag: flagNoOverride, policy: policyDisabled, attach: attached, reason: CraftSheetReasonAgentPolicy},
		"agents on, saved policy with the crew":      {agents: true, flag: flagNoOverride, policy: policyWithCrew, attach: attached},
		"agents on, flag override off, saved policy": {agents: true, flag: flagWorkspaceOff, policy: policyWithCrew, attach: attached, reason: CraftSheetReasonFeatureOff},
	} {
		t.Run(name, func(t *testing.T) {
			s := newChatRunScenario(t, tc.flag == flagWorkspaceOn)
			db, workspace := s.f.rig.db, s.f.a.WorkspaceID
			switch tc.policy {
			case policyNone:
				mustExec(t, db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, workspace)
				mustExec(t, db, `DELETE FROM workspace_artifact_creation_policy WHERE workspace_id=?`, workspace)
			case policyWithoutCrew:
				mustExec(t, db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, workspace)
			case policyDisabled:
				mustExec(t, db, `UPDATE workspace_artifact_creation_policy SET enabled=0 WHERE workspace_id=?`, workspace)
			}
			if tc.flag == flagWorkspaceOff {
				mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('switch-flag-off','ff_artifact_agent_access_modes',?,0)`, workspace)
			}
			policy := &craftapps.Policy{}
			if tc.agents {
				if _, _, err := policy.Set(t.Context(), db, craftapps.Agents, craftapps.Enabled, "admin", 0); err != nil {
					t.Fatal(err)
				}
			}
			// The router wires the one policy into every handler on the path.
			s.f.pages.SetInstanceAgents(policy)
			s.resolver.internal.instanceAgents = policy

			var pages []string
			if tc.attach {
				// Asked before sending, the access API must say what the agent will be told.
				if got := s.access(); got.Reason != tc.reason || got.Allowed != (tc.reason == "") {
					t.Errorf("access API %+v, want reason %q", got, tc.reason)
				}
				pages = []string{"sheet-own"}
			}
			if err := s.trySend("Change the number in Data A1 to 25", pages...); !errors.Is(err, errScenarioModel) {
				t.Fatalf("the message did not reach a run: %v", err)
			}
			text, isError, _ := s.agent()("tools/call", map[string]any{"name": "craft_sheet_acquire", "arguments": map[string]any{}})
			var answer struct {
				Reason     string `json:"reason"`
				Generation string `json:"generation"`
			}
			if json.Unmarshal([]byte(text), &answer) != nil || answer.Reason != tc.reason || isError != (tc.reason != "") || (answer.Generation != "") != (tc.reason == "") {
				t.Fatalf("acquire: error=%v %s, want reason %q", isError, text, tc.reason)
			}
		})
	}
}
