package api

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// sweepOpen is a route TestCrossWorkspaceEveryRoute could not prove: what the
// owner got, and what came of the ids of another workspace.
type sweepOpen struct {
	owner   int
	unsent  bool
	refused bool // every request with another workspace's id got 403 or 404
}

// sweepDecisions says for every such route why, and which test or proven route
// shows its boundary. A new route lands here or in the proven ones; there is no
// third way. owner is the answer the reason stands on, 0 where it does not
// matter.
var sweepDecisions = []struct {
	routes string // regular expression over "METHOD path"
	owner  int
	why    string
	by     string // a test of this package, a route proven in the same run, or refusesBoth
}{
	{`^\S+ (admin/(instance|keeper/aux|rate-limits)/|instance/settings/|notification-providers/|feature-flags/\{key\}$)`, 403, "for instance administrators only, the owner of a workspace is refused too", refusesBoth},
	{`^POST admin/keeper/review/\{slot\}/run$`, 400, "the slot is one of four fixed names, the crew comes in the body", "TestAdminKeeperReview_RefusesACrewFromAnotherWorkspace"},
	{`^(GET|DELETE) admin/users/\{userId\}/data$`, 0, "names a person, and answers only about the caller's own workspace", "TestGDPROutsiderIsNobody"},
	{`^\S+ pages/\{slug\}/craft/(document|lease|proposals|events|sessions)(/|$)`, 403, "needs an open editor session, which a token is refused", "TestEditorWorkInAnotherWorkspace"},
	{`^\S+ client/\{id\}/`, 0, "the link of a client is its own access, no workspace is asked", "TestClientLinksOfAnotherWorkspace"},
	{`^(POST page-webhooks|\S+ public/pages|GET shared-chats|POST waitpoint-tokens|POST webhooks)/`, 0, "the secret in the address is the access, no workspace is asked; a page with a password wants that too", "TestSecretLinksOfAnotherWorkspace"},
	{`^\S+ (agents/\{agentId\}/restricted-cli-chats|chats/\{chatId\}/(restricted-|project-input-options)|workspaces/\{workspaceId\}/(restricted-(issues|projects|routine-library|routine-runs)/|issues/\{issueId\}/private-preflight$))`, 0, "made for guests, a full member is refused", "TestCrossWorkspaceGuestRoutes"},
	{`^POST crews/\{crewId\}/(provision|rebuild|restart-agents)$`, 503, "answers before it looks while there is no container engine", "TestProvisioningOfAnotherWorkspacesCrew"},
	{`^GET chats/\{chatId\}/stream$`, 503, "answers before it looks while there is no stream", "TestRunStream_CrossTenantChatIsIndistinguishableFromMissing"},
	{`^GET chats/\{chatId\}/document-access$`, 503, "answers before it looks while there is no editor", "TestDocumentAccessOfAnotherWorkspacesChat"},
	{`^\S+ chats/\{chatId\}/decisions/`, 404, "the chat has no card here; there it has one", "TestExistingRecordsOfAnotherWorkspace"},
	{`^GET chats/\{chatId\}/proposals/`, 404, "the chat has no card here; there it has one", "TestExistingRecordsOfAnotherWorkspace"},
	{`^DELETE agents/\{agentId\}/chats/\{chatId\}/attachments/\{attachmentId\}$`, 204, "removing what is not in the own chat answers as if it was gone; there the file exists and stays", "TestExistingRecordsOfAnotherWorkspace"},
	{`^POST agents/\{agentId\}/chats/\{chatId\}/attachments/\{attachmentId\}/document/share$`, 404, "the file is no document here; there it is one", "TestExistingRecordsOfAnotherWorkspace"},
	{`^PATCH agents/\{agentId\}/peers/\{userId\}$`, 404, "no preference is stored here; there one is", "TestExistingRecordsOfAnotherWorkspace"},
	{`^DELETE conversations/\{conversationId\}/agents/\{agentId\}$`, 400, "agents join channels only, this is a group; there it is a channel with the agent in it", "TestExistingRecordsOfAnotherWorkspace"},
	{`^POST credentials/\{credentialId\}/reveal$`, 403, "a token never reveals, only a signed-in person", "TestReveal_CrossTenantIsNotFound"},
	{`^PUT crews/\{crewId\}/issues/\{identifier\}/review-policy$`, 409, "work on the issue has started; the rows of the other workspace are compared here", "GET crews/{crewId}/issues/{identifier}"},
	{`^\S+ integrations/composio/accounts/\{accountId\}(/|$)`, 502, "the account is asked for with the workspace's own key", "TestComposioAccountOfAnotherWorkspace"},
	{`^DELETE integrations/composio/agents/\{agentId\}/bind$`, 200, "removing nothing is no error; the rows of the other workspace are compared here", "TestComposio_BindAgent_RejectsForeignAgent"},
	{`^GET provider-logins/device/\{deviceId\}$`, 404, "a sign-in in progress belongs to the person who started it", "TestDeviceLogin_StatusIsOwnerOnly"},
	{`^POST memory/versions/\{sha\}/restore$`, 400, "wants a path of the memory folder first; there it gets one", "TestExistingRecordsOfAnotherWorkspace"},
	{`^\S+ pages/\{slug\}/craft/import(/|$)`, 0, "no file is being read in here; there one is", "TestExistingRecordsOfAnotherWorkspace"},
	{`^\S+ pages/\{slug\}/craft/tasks(/|$)`, 503, "answers before it looks while there is no editor", "TestCraftNativeAgentStatusRejectsOtherPageAndWorkspaceAfterPositiveWriteCalibration"},
	{`^PUT pages/\{slug\}/craft/agent-access$`, 403, "only in the browser; there a signed-in person asks", "TestExistingRecordsOfAnotherWorkspace"},
	{`^POST pages/\{slug\}/design/(restore|share)$`, 404, "the drawing has no version here; there it has two", "TestExistingRecordsOfAnotherWorkspace"},
	{`^\S+ pages/\{slug\}/document/`, 0, "needs the document engine; there a stand-in answers", "TestExistingRecordsOfAnotherWorkspace"},
	{`^\S+ pages/\{slug\}/artifact/(data/\{collection\}/\{document\}/photos/|proposals/|files/|tasks/)`, 0, "there is no such photo, proposal, file or task here; there they exist", "TestExistingRecordsOfAnotherWorkspace"},
	{`^\S+ pages/\{slug\}/(panels/\{panelId\}/actions|application/actions/)`, 404, "the panel has no action here; there it has one", "TestExistingRecordsOfAnotherWorkspace"},
	{`^GET users/\{id\}/avatar$`, 404, "pictures of people are readable to everyone signed in, on purpose", "TestPictureOfAPersonIsOpenToOtherWorkspaces"},
	{`^GET crews/\{crewId\}/access/me$`, 404, "only for guests, and answers about the caller", "GET crews/{crewId}"},
	{`^GET artifact-kind-guides/|^\S+ connectors/|^\S+ recipes/`, 404, "a catalogue that comes with the program", ""},
	{`^\S+ me/preferences/`, 0, "a name among the caller's own settings", "TestOwnSettingsLeaveTheOthersAlone"},
	{`^DELETE users/me/user-model/facts/`, 0, "the name of a fact kept about the caller", "TestForgottenFactIsOnlyOnesOwn"},
	{`^\S+ feature-flags/\{key\}/override$`, 404, "the flag is the program's, the setting the caller's workspace's", "TestOwnSettingsLeaveTheOthersAlone"},
	{`^DELETE cache/images/\{tag\}$`, 503, "needs an image store, which this test has not", "TestCacheDeleteStaysInTheWorkspace"},
}

// refusesBoth: this very run saw the owner refused, and with an id of another
// workspace, where the route takes one, everyone else too.
const refusesBoth = "refuses both"

// sweepDecide fails on a route without a decision, on a decision that no longer
// fits its route, and on one that leans on a test or a route that is not there.
func sweepDecide(t *testing.T, proven map[string]bool, open map[string]sweepOpen) {
	t.Helper()
	tests := map[string]bool{}
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		source, err := os.ReadFile(file) // #nosec G304 -- the package's own tests.
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`(?m)^func (Test\w+)\(`).FindAllStringSubmatch(string(source), -1) {
			tests[m[1]] = true
		}
	}
	decided := map[string]bool{}
	for _, d := range sweepDecisions {
		pattern, used := regexp.MustCompile(d.routes), 0
		for name, route := range open {
			if !pattern.MatchString(name) {
				continue
			}
			used++
			if decided[name] {
				t.Errorf("DECIDED TWICE %s", name)
			}
			decided[name] = true
			if d.owner != 0 && route.owner != d.owner {
				t.Errorf("REASON %s: the owner got %d, the reason stands on %d (%s)", name, route.owner, d.owner, d.why)
			}
			if d.by == refusesBoth && (route.owner != 403 || !route.refused && !route.unsent) {
				t.Errorf("REASON %s: the owner got %d and another workspace was not refused every time", name, route.owner)
			}
			if d.by == "" && !route.unsent {
				t.Errorf("REASON %s: takes the id of another workspace, so it needs a test (%s)", name, d.why)
			}
		}
		if used == 0 {
			t.Errorf("STALE decision %s", d.routes)
		}
		if strings.HasPrefix(d.by, "Test") && !tests[d.by] || d.by != refusesBoth && strings.Contains(d.by, " ") && !proven[d.by] {
			t.Errorf("EVIDENCE of %s is missing: %s", d.routes, d.by)
		}
	}
	for name, route := range open {
		if !decided[name] {
			t.Errorf("UNDECIDED %s (the owner got %d): prove it in this test or say in sweepDecisions why not", name, route.owner)
		}
	}
	// The run is only worth what these tests came to in the same run.
	for _, d := range sweepDecisions {
		if strings.HasPrefix(d.by, "Test") {
			t.Logf("LEANS ON %s", d.by)
		}
	}
	t.Logf("DECIDED proven=%d by reason=%d", len(proven), len(decided))
}
