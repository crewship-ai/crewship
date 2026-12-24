package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chatbridge"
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
		flagDefaultOn        = "instance default on"
		attached, unattached = true, false
	)
	for name, tc := range map[string]struct {
		// agents: on by default (no stored choice, as a fresh install since
		// 16 Dec 2026); stored: an administrator turned them on; adminOff:
		// on by default but an administrator turned them off.
		agents, stored, adminOff bool
		flag                     string
		policy                   string
		attach                   bool
		reason                   string // "" means the agent may change the Sheet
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
		"agents turned on by an administrator":       {stored: true, flag: flagNoOverride, policy: policyNone, attach: attached},
		// With agents off the workspace's own choice does not reopen the
		// attachment either: it is refused with the message.
		// The flag's instance default never overrules an administrator who turned agents off.
		"administrator off, flag on by default, saved policy": {agents: true, adminOff: true, flag: flagDefaultOn, policy: policyWithCrew, attach: attached, reason: CraftSheetReasonFeatureOff},
		"administrator off, flag on by default, no policy":    {agents: true, adminOff: true, flag: flagDefaultOn, policy: policyNone, attach: attached, reason: CraftSheetReasonFeatureOff},
		"agents on, flag on by default":                       {agents: true, flag: flagDefaultOn, policy: policyNone, attach: attached},
		"agents on by default, administrator off":             {agents: true, adminOff: true, flag: flagNoOverride, policy: policyNone, attach: attached, reason: CraftSheetReasonFeatureOff},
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
			defaultOn := 0
			if tc.flag == flagDefaultOn {
				defaultOn = 1
			}
			mustExec(t, db, `UPDATE feature_flags SET enabled=? WHERE key='artifact_agent_access_modes'`, defaultOn)
			if tc.flag == flagWorkspaceOff {
				mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('switch-flag-off','ff_artifact_agent_access_modes',?,0)`, workspace)
			}
			policy := &craftapps.Policy{}
			if tc.agents {
				policy.DefaultOn = map[string]bool{craftapps.Agents: true}
			}
			for desired, set := range map[craftapps.Desired]bool{craftapps.Enabled: tc.stored, craftapps.Disabled: tc.adminOff} {
				if !set {
					continue
				}
				if _, _, err := policy.Set(t.Context(), db, craftapps.Agents, desired, "admin", 0); err != nil {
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
			err := s.trySend("Change the number in Data A1 to 25", pages...)
			if tc.flag == flagDefaultOn && tc.adminOff || tc.flag == flagWorkspaceOn && !tc.agents && !tc.stored {
				// The attachment is refused with the message, before any run.
				if !errors.Is(err, chatbridge.ErrArtifactRefUnavailable) {
					t.Fatalf("a Sheet attached with agents off: %v", err)
				}
				if err := s.trySend("No attachment"); !errors.Is(err, errScenarioModel) {
					t.Fatalf("a plain message with agents off: %v", err)
				}
				return
			}
			if !errors.Is(err, errScenarioModel) {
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

// enableInstanceAgents turns on agents in Word and Sheet in db and wires the
// policy into h, as the router does.
func enableInstanceAgents(t *testing.T, db *sql.DB, h *PageHandler) *craftapps.Policy {
	t.Helper()
	policy := &craftapps.Policy{}
	if _, _, err := policy.Set(t.Context(), db, craftapps.Agents, craftapps.Enabled, "admin", 0); err != nil {
		t.Fatal(err)
	}
	h.SetInstanceAgents(policy)
	return policy
}

// With Word tools explicitly disabled, unversioned references including
// a Word document are ignored as before: nothing is recorded,
// the run starts the ordinary way and its agent reaches no Sheet.
func TestChatRunSheetScenarioSwitchIgnoresOtherArtifacts(t *testing.T) {
	for name, refs := range map[string][]string{
		"a Word document":             {"doc-own"},
		"a Sheet and a Word document": {"sheet-own", "doc-own"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newChatRunScenario(t, false)
			db, workspace := s.f.rig.db, s.f.a.WorkspaceID
			mustExec(t, db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, workspace)
			mustExec(t, db, `DELETE FROM workspace_artifact_creation_policy WHERE workspace_id=?`, workspace)
			mustExec(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,private_audience) VALUES('doc-own',?,'doc-own','doc-own',?,'{}',1)`, workspace, s.f.a.HumanUserID)
			mustExec(t, db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) VALUES('doc-own',?,'wordcraft',?,?,?)`, workspace, strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64))
			mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('word-off','ff_craft_agent_tools_wordcraft',?,0)`, workspace)
			policy := enableInstanceAgents(t, db, s.f.pages)
			s.resolver.internal.instanceAgents = policy
			if err := s.trySend("Change the number in Data A1 to 25", refs...); !errors.Is(err, errScenarioModel) {
				t.Fatalf("the message did not reach a run: %v", err)
			}
			var recorded, scoped int
			if err := db.QueryRow(`SELECT (SELECT count(*) FROM artifact_message_refs),(SELECT count(*) FROM artifact_run_scope)`).Scan(&recorded, &scoped); err != nil || recorded != 0 || scoped != 0 {
				t.Fatalf("references recorded %d, run scope %d: %v", recorded, scoped, err)
			}
			text, isError, _ := s.agent()("tools/call", map[string]any{"name": "craft_sheet_acquire", "arguments": map[string]any{}})
			if !isError || !strings.Contains(text, CraftSheetReasonNotAttached) {
				t.Fatalf("acquire: error=%v %s, want %q", isError, text, CraftSheetReasonNotAttached)
			}
		})
	}
}

// The switch opens nothing outside the chat Sheet path: with the stored flag
// off, every other reader of artifact_agent_access_modes answers as before.
func TestChatSheetSwitchKeepsOtherSurfacesOnTheStoredFlag(t *testing.T) {
	f := artifactRefsFixture(t, false)
	db, ws := f.rig.db, f.a.WorkspaceID
	seedScenarioSheet(t, f, "switch-sheet", f.a.HumanUserID)
	mustExec(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,private_audience) VALUES('switch-doc',?,'switch-doc','switch-doc',?,'{}',1)`, ws, f.a.HumanUserID)
	mustExec(t, db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) VALUES('switch-doc',?,'wordcraft',?,?,?)`, ws, strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64))
	mustExec(t, db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, ws)
	mustExec(t, db, `DELETE FROM workspace_artifact_creation_policy WHERE workspace_id=?`, ws)
	enableInstanceAgents(t, db, f.pages)
	ctx := t.Context()

	if !f.pages.chatSheetModesOn(ctx, ws, "switch-doc") {
		t.Fatal("Word should be available on upgrade without a workspace override")
	}
	// The workspace can still turn Word off without disabling Sheets.
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('word-off','ff_craft_agent_tools_wordcraft',?,0)`, ws)
	if f.pages.artifactRunModesOn(ctx, ws) {
		t.Fatal("the switch turned the workspace flag on")
	}
	if on, err := f.pages.ArtifactRefsEnabled(ctx, ws); err != nil || on {
		t.Fatalf("chat references enabled for every artifact: %v %v", on, err)
	}
	for name, tc := range map[string]struct {
		pages []string
		want  bool
	}{
		"a Sheet":                  {[]string{"switch-sheet"}, true},
		"a Word document":          {[]string{"switch-doc"}, false},
		"a Project artifact":       {[]string{"ref-own"}, false},
		"a Sheet and another kind": {[]string{"switch-sheet", "ref-own"}, false},
		"no reference":             {nil, false},
	} {
		if got, err := f.pages.ArtifactSheetRefsEnabled(ctx, ws, tc.pages); err != nil || got != tc.want {
			t.Errorf("%s: references open = %v (%v), want %v", name, got, err, tc.want)
		}
	}
	// A reference to anything but a Sheet is refused at the message, as with the flag off.
	for _, refs := range [][]string{{"ref-own"}, {"switch-doc"}, {"switch-sheet", "ref-own"}} {
		if err := f.pages.CheckArtifactRefs(ctx, f.receipt, refs); err == nil {
			t.Errorf("references %v admitted with the stored flag off", refs)
		}
	}
	// The agent-access answer: a Sheet passes the flag gate, any other page does not.
	if !f.pages.chatSheetModesOn(ctx, ws, "switch-sheet") || f.pages.chatSheetModesOn(ctx, ws, "switch-doc") || f.pages.chatSheetModesOn(ctx, ws, "ref-own") {
		t.Fatal("the chat Sheet gate does not follow the page's application")
	}
	// The policy API keeps the stored flag: no scoped default.
	if w := artifactPolicyCall(t, f.pages, ws, f.rig.adminID, "OWNER", "GET", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"scoped_default":false`) {
		t.Fatalf("policy read: %d %s", w.Code, w.Body)
	}
	// The general policy ceiling stays closed; only the chat Sheet path has the default.
	if f.pages.artifactAgentPolicyAllows(ctx, ws, f.a.CrewID) || f.pages.artifactScopedPolicyAllows(ctx, ws, f.a.CrewID) || !f.pages.artifactChatSheetPolicyAllows(ctx, ws, f.a.CrewID) {
		t.Fatal("policy ceilings do not match the narrow switch")
	}
	// A workspace override turning the flag off closes the Sheet too.
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('switch-off','ff_artifact_agent_access_modes',?,0)`, ws)
	if on, _ := f.pages.ArtifactSheetRefsEnabled(ctx, ws, []string{"switch-sheet"}); on || f.pages.chatSheetModesOn(ctx, ws, "switch-sheet") || f.pages.artifactChatSheetPolicyAllows(ctx, ws, f.a.CrewID) {
		t.Fatal("a workspace override off did not close the chat Sheet")
	}
}

// Folders keep the stored flag: with the switch on and the flag off, levels
// other than none are refused (409) and the agents row is not offered.
func TestChatSheetSwitchFolderAgentAccessKeepsTheStoredFlag(t *testing.T) {
	f := newFoldersFixture(t)
	agentModesDefaultOff(t, f.h.db)
	enableInstanceAgents(t, f.h.db, f.h)
	f.createFolder(t, "engine-ops", "Engine ops", "crew/engine")
	_, v := folderAgentAccessOf(t, f, "engine-ops")
	for _, level := range []string{"read", "propose"} {
		rr := f.call(t, "PUT", "/api/v1/page-folders/engine-ops/agent-access", "erin", "ADMIN", fmt.Sprintf(`{"level":%q,"acl_version":%d}`, level, v))
		expectStatus(t, rr, http.StatusConflict, "artifact_agent_access_modes")
	}
	rr := f.call(t, "GET", "/api/v1/page-folders/engine-ops/acl", "erin", "ADMIN", "")
	expectStatus(t, rr, http.StatusOK)
	if doc := decodeFoldersJSON(t, rr); doc["agent_access_available"] != false {
		t.Fatalf("the switch made folder agent access available: %v", doc)
	}
}

// The switch's policy default covers only a Sheet attached to the message. A
// Sheet given to the agent earlier (agent_files), with the stored flag on and
// no saved policy, keeps the strict policy and is refused.
func TestChatRunSheetSwitchKeepsAgentFilesOnTheSavedPolicy(t *testing.T) {
	s := newChatRunScenario(t, true)
	db, workspace := s.f.rig.db, s.f.a.WorkspaceID
	mustExec(t, db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, workspace)
	mustExec(t, db, `DELETE FROM workspace_artifact_creation_policy WHERE workspace_id=?`, workspace)
	mustExec(t, db, `INSERT INTO agent_files(agent_id,page_id,workspace_id,added_by,added_at) VALUES(?,'sheet-own',?,?,'2026-11-26T00:00:00Z')`, s.f.a.AgentID, workspace, s.f.a.HumanUserID)
	policy := enableInstanceAgents(t, db, s.f.pages)
	s.resolver.internal.instanceAgents = policy
	if err := s.trySend("What is in Data A1?"); !errors.Is(err, errScenarioModel) {
		t.Fatalf("the message did not reach a run: %v", err)
	}
	text, isError, _ := s.agent()("tools/call", map[string]any{"name": "craft_sheet_acquire", "arguments": map[string]any{}})
	var answer struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal([]byte(text), &answer) != nil || !isError || answer.Reason != CraftSheetReasonAgentPolicy {
		t.Fatalf("acquire through agent_files: error=%v %s, want reason %q", isError, text, CraftSheetReasonAgentPolicy)
	}
}

// A Sheet given to the agent earlier stays closed without a saved policy, but
// the agent may still make documents in a new chat. Its first question there
// is often the list, which answers empty instead of "not allowed". A policy
// that keeps the crew out still refuses the list.
func TestCraftDocumentsOfANewChatListPastAnEarlierAgentFile(t *testing.T) {
	for name, tc := range map[string]struct{ policy, want string }{
		"no saved policy":   {`DELETE FROM workspace_artifact_creation_policy`, `"documents":[]`},
		"crew kept out":     {``, `"reason":"agent_policy"`},
		"policy turned off": {`UPDATE workspace_artifact_creation_policy SET enabled=0`, `"reason":"agent_policy"`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newChatRunScenario(t, true)
			db, workspace := s.f.rig.db, s.f.a.WorkspaceID
			mustExec(t, db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, workspace)
			if tc.policy != "" {
				mustExec(t, db, tc.policy)
			}
			mustExec(t, db, `INSERT INTO agent_files(agent_id,page_id,workspace_id,added_by,added_at) VALUES(?,'sheet-own',?,?,'2026-11-26T00:00:00Z')`, s.f.a.AgentID, workspace, s.f.a.HumanUserID)
			s.resolver.internal.instanceAgents = enableInstanceAgents(t, db, s.f.pages)
			if err := s.trySend("Create a spreadsheet"); !errors.Is(err, errScenarioModel) {
				t.Fatalf("the message did not reach a run: %v", err)
			}
			ask := func(body string) string {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/craft-native/agent-tools", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(s.f.pages.artifactMasterToken, workspace, s.f.a.CrewID), workspace, s.f.a.AgentID, s.resolver.runID))
				ctx := context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, workspace), ctxInternalTokenCrew, s.f.a.CrewID)
				w := httptest.NewRecorder()
				s.m.craftAgentTools(w, req.WithContext(ctx))
				return w.Body.String()
			}
			if text := ask(`{"op":"documents"}`); !strings.Contains(text, tc.want) || strings.Contains(text, "sheet-own") {
				t.Fatalf("craft_documents: %s, want %s", text, tc.want)
			}
			// What the agent made here is listed; what it made for the same
			// person in another chat is not, and the earlier Sheet stays shut.
			mustExec(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('chat-elsewhere',?,?,?,'private')`, workspace, s.f.a.AgentID, s.f.a.HumanUserID)
			versions := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
			for page, chat := range map[string]string{"made-here": s.f.a.ChatID, "made-elsewhere": "chat-elsewhere"} {
				s.seedSheet(page, s.f.a.HumanUserID)
				if _, err := versions.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: workspace, PageID: page}, artifacts.VersionRequest{EntryPoint: "document.json", Files: map[string]artifacts.VersionFile{"document.json": {MediaType: "application/json", Content: scenarioSheetBytes("10")}}}, func(context.Context, *sql.Tx) (string, error) { return "agent:" + s.f.a.AgentID, nil }); err != nil {
					t.Fatal(err)
				}
				mustExec(t, db, `INSERT INTO artifact_project_origins(page_id,workspace_id,human_user_id,chat_id,agent_id,message_id,created_at) VALUES(?,?,?,?,?,'m1','2026-12-23T10:00:00.000Z')`, page, workspace, s.f.a.HumanUserID, chat, s.f.a.AgentID)
				mustExec(t, db, `INSERT INTO craft_agent_created_documents(page_id,workspace_id,run_id,request_id,params_sha256,application,state,created_at) VALUES(?,?,'run-earlier',?,?,'gridcraft','ready','2026-12-23T10:00:00.000Z')`, page, workspace, page, strings.Repeat("a", 64))
			}
			allowed := tc.want == `"documents":[]`
			if text := ask(`{"op":"documents"}`); strings.Contains(text, "made-here") != allowed || strings.Contains(text, "made-elsewhere") || strings.Contains(text, "sheet-own") {
				t.Fatalf("with documents made in two chats: %s", text)
			}
			for _, page := range []string{"sheet-own", "made-elsewhere"} {
				for _, body := range []string{`{"op":"tools","doc":"%s"}`, `{"op":"call","doc":"%s","tool":"inspect","params":{}}`, `{"op":"undo","doc":"%s","request_id":"back"}`} {
					if text := ask(fmt.Sprintf(body, page)); !strings.Contains(text, `"refusal"`) {
						t.Fatalf("%s opened: %s", page, text)
					}
				}
			}
		})
	}
}

func TestCraftVersionedConsentNeverSilentlyDowngraded(t *testing.T) {
	s := newChatRunScenario(t, false)
	s.f.pages.SetInstanceAgents(&craftapps.Policy{})
	if err, _ := s.sendSeen("1"); !errors.Is(err, chatbridge.ErrArtifactRefUnavailable) {
		t.Fatalf("disabled edit request reached the read-only path: %v", err)
	}
}
