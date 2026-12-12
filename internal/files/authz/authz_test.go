package authz

import (
	"fmt"
	"strings"
	"testing"
)

// The matrix of docs/specs/crew-files.md, one row per action, for a working
// place (an agent's home or Crew shared). "✓" allows; any other text is the
// denial code expected.
var matrix = map[Action]map[string]string{
	//                 Viewer          Editor   Manager          own home  foreign home
	Read:     {"viewer": "✓", "editor": "✓", "manager": "✓", "own": "✓", "foreign": "✓"},
	Write:    {"viewer": CodeReadOnly, "editor": "✓", "manager": "✓", "own": "✓", "foreign": CodeAgentScope},
	Organize: {"viewer": CodeReadOnly, "editor": "✓", "manager": "✓", "own": "✓", "foreign": CodeAgentScope},
	Restore:  {"viewer": CodeReadOnly, "editor": "✓", "manager": "✓", "own": "✓", "foreign": CodeAgentScope},
	Share:    {"viewer": CodeManagerOnly, "editor": CodeManagerOnly, "manager": "✓", "own": CodeManagerOnly, "foreign": CodeAgentScope},
	Purge:    {"viewer": CodeManagerOnly, "editor": CodeManagerOnly, "manager": "✓", "own": CodeManagerOnly, "foreign": CodeAgentScope},
}

var (
	viewer  = Principal{WorkspaceRole: "VIEWER", CrewMember: true}
	editor  = Principal{WorkspaceRole: "MEMBER", CrewMember: true}
	manager = Principal{WorkspaceRole: "MANAGER", CrewMember: true}
	alex    = Principal{Kind: Agent, AgentSlug: "alex"}
)

func check(t *testing.T, who string, p Principal, a Action, pl Place, want string) {
	t.Helper()
	d := Decide(p, a, pl)
	got := "✓"
	if !d.Allow {
		got = d.Code
		if d.Reason == "" {
			t.Errorf("%s %s %s: denial %q has no reason", who, a, pl.Kind, d.Code)
		}
	}
	if got != want {
		t.Errorf("%s %s on %+v = %s, want %s", who, a, pl, got, want)
	}
}

func TestDecide_MatrixInWorkingPlaces(t *testing.T) {
	for _, place := range []Place{
		{Kind: AgentHome, Agent: "alex"},
		{Kind: CrewShared},
	} {
		for _, a := range Actions {
			row := matrix[a]
			check(t, "viewer", viewer, a, place, row["viewer"])
			check(t, "editor", editor, a, place, row["editor"])
			check(t, "manager", manager, a, place, row["manager"])
			if place.Kind == AgentHome {
				check(t, "alex", alex, a, place, row["own"])
				check(t, "sam", Principal{Kind: Agent, AgentSlug: "sam"}, a, place, row["foreign"])
			} else {
				// Every agent of the crew works in its shared tree.
				check(t, "alex", alex, a, place, row["own"])
			}
		}
	}
}

func TestPersonLevel_Boundaries(t *testing.T) {
	cases := []struct {
		name string
		p    Principal
		want Level
	}{
		{"owner outside the crew is a manager", Principal{WorkspaceRole: "OWNER"}, Manager},
		{"admin outside the crew is a manager", Principal{WorkspaceRole: "ADMIN"}, Manager},
		{"crew member defaults to editor", Principal{WorkspaceRole: "MEMBER", CrewMember: true}, Editor},
		{"workspace manager in the crew", Principal{WorkspaceRole: "MANAGER", CrewMember: true}, Manager},
		{"crew role raises a member to manager", Principal{WorkspaceRole: "MEMBER", CrewMember: true, CrewRole: "MANAGER"}, Manager},
		{"a lower crew role does not lower", Principal{WorkspaceRole: "MEMBER", CrewMember: true, CrewRole: "VIEWER"}, Editor},
		{"workspace viewer in the crew is a viewer", Principal{WorkspaceRole: "VIEWER", CrewMember: true}, Viewer},
		{"a crew role cannot lift a workspace viewer", Principal{WorkspaceRole: "VIEWER", CrewMember: true, CrewRole: "MANAGER"}, Viewer},
		{"an editor grant cannot lift a workspace viewer", Principal{WorkspaceRole: "VIEWER", Grant: Editor}, Viewer},
		{"workspace manager outside the crew reaches nothing", Principal{WorkspaceRole: "MANAGER"}, None},
		{"member outside the crew reaches nothing", Principal{WorkspaceRole: "MEMBER"}, None},
		{"a grant gives its level outside the crew", Principal{WorkspaceRole: "MEMBER", Grant: Editor}, Editor},
		{"a viewer grant outside the crew", Principal{WorkspaceRole: "MEMBER", Grant: Viewer}, Viewer},
		{"a grant above the membership level wins", Principal{WorkspaceRole: "MEMBER", CrewMember: true, Grant: Manager}, Manager},
		{"a read-only token caps an owner", Principal{WorkspaceRole: "OWNER", TokenCeiling: Viewer}, Viewer},
		{"an editor token cannot manage", Principal{WorkspaceRole: "ADMIN", TokenCeiling: Editor}, Editor},
		{"a token never raises", Principal{WorkspaceRole: "MEMBER", CrewMember: true, TokenCeiling: Manager}, Editor},
		{"no role reaches nothing", Principal{CrewMember: true}, None},
		{"an unknown role reaches nothing", Principal{WorkspaceRole: "GUEST", CrewMember: true, Grant: Manager}, None},
	}
	for _, c := range cases {
		if got := PersonLevel(c.p); got != c.want {
			t.Errorf("%s: level %s, want %s", c.name, got, c.want)
		}
	}
}

func TestDecide_Boundaries(t *testing.T) {
	home := Place{Kind: AgentHome, Agent: "alex"}
	cases := []struct {
		name string
		p    Principal
		a    Action
		pl   Place
		want string
	}{
		{"outsider is told it is the crew's", Principal{WorkspaceRole: "MEMBER"}, Read, home, CodeNotInCrew},
		{"read-only token names the token", Principal{WorkspaceRole: "OWNER", TokenCeiling: Viewer}, Write, home, CodeTokenScope},
		{"editor token cannot share", Principal{WorkspaceRole: "OWNER", TokenCeiling: Editor}, Share, home, CodeTokenScope},
		{"editor token still writes", Principal{WorkspaceRole: "OWNER", TokenCeiling: Editor}, Write, home, "✓"},
		{"grant holder reads the granted item", Principal{WorkspaceRole: "MEMBER", Grant: Viewer}, Read, home, "✓"},
		{"viewer grant does not write", Principal{WorkspaceRole: "MEMBER", Grant: Viewer}, Write, home, CodeReadOnly},
		{"workspace viewer with an editor grant reads only", Principal{WorkspaceRole: "VIEWER", Grant: Editor}, Write, home, CodeReadOnly},

		{"protected never read by an owner", Principal{WorkspaceRole: "OWNER"}, Read, Place{Kind: Protected, Agent: "alex"}, CodeProtected},
		{"protected never read by its agent", alex, Read, Place{Kind: Protected, Agent: "alex"}, CodeProtected},
		{"outside is nobody's", Principal{WorkspaceRole: "OWNER"}, Read, Place{Kind: Outside}, CodeOutside},
		{"unknown action", Principal{WorkspaceRole: "OWNER"}, Action("chmod"), home, CodeOutside},

		{"owner reads a run in the audience", Principal{WorkspaceRole: "OWNER"}, Read, Place{Kind: Runs, Agent: "alex", Run: "r", InAudience: true}, "✓"},
		{"owner never writes run records", Principal{WorkspaceRole: "OWNER"}, Write, Place{Kind: Runs, Agent: "alex", Run: "r", InAudience: true}, CodeRuntimeOnly},
		{"owner never trashes run records", Principal{WorkspaceRole: "OWNER"}, Organize, Place{Kind: Runs, Agent: "alex", Run: "r", InAudience: true}, CodeRuntimeOnly},
		{"owner never purges run records", Principal{WorkspaceRole: "OWNER"}, Purge, Place{Kind: Runs, Agent: "alex", Run: "r", InAudience: true}, CodeRuntimeOnly},
		{"a run outside the audience does not exist", editor, Read, Place{Kind: Runs, Agent: "alex", Run: "r"}, CodeNotFound},
		{"the runs folder itself is listed", editor, Read, Place{Kind: Runs, Agent: "alex", Root: true}, "✓"},
		{"the agent reads its own runs", alex, Read, Place{Kind: Runs, Agent: "alex", Run: "r"}, "✓"},
		{"the agent never writes run records through the API", alex, Write, Place{Kind: Runs, Agent: "alex", Run: "r"}, CodeRuntimeOnly},
		{"another agent's runs do not exist", alex, Read, Place{Kind: Runs, Agent: "sam", Run: "r"}, CodeNotFound},

		{"an attachment outside the audience does not exist", editor, Read, Place{Kind: ChatAttachments, Agent: "alex", Chat: "c"}, CodeNotFound},
		{"an attachment outside the audience is not deletable either", Principal{WorkspaceRole: "MANAGER", CrewMember: true}, Organize, Place{Kind: ChatAttachments, Agent: "alex", Chat: "c"}, CodeNotFound},
		{"the audience reads an attachment", editor, Read, Place{Kind: ChatAttachments, Agent: "alex", Chat: "c", InAudience: true}, "✓"},
		{"the audience cannot share an attachment", Principal{WorkspaceRole: "OWNER"}, Share, Place{Kind: ChatAttachments, Agent: "alex", Chat: "c", InAudience: true}, CodeChatOwned},
		{"the attachments folder is not renamed", Principal{WorkspaceRole: "OWNER"}, Organize, Place{Kind: ChatAttachments, Agent: "alex", Root: true}, CodePlaceRoot},
		{"an agent reads its own attachments", alex, Read, Place{Kind: ChatAttachments, Agent: "alex", Chat: "c"}, "✓"},
		{"an agent does not change attachments", alex, Write, Place{Kind: ChatAttachments, Agent: "alex", Chat: "c"}, CodeChatOwned},
		{"another agent's attachments do not exist", alex, Read, Place{Kind: ChatAttachments, Agent: "sam", Chat: "c"}, CodeNotFound},

		{"an agent's home is not renamed", Principal{WorkspaceRole: "OWNER"}, Organize, Place{Kind: AgentHome, Agent: "alex", Root: true}, CodePlaceRoot},
		{"a crew manager does not purge an agent's home", Principal{WorkspaceRole: "MANAGER", CrewMember: true}, Purge, Place{Kind: AgentHome, Agent: "alex", Root: true}, CodePlaceRoot},
		{"the owner clears an agent's home", Principal{WorkspaceRole: "OWNER"}, Purge, Place{Kind: AgentHome, Agent: "alex", Root: true}, "✓"},
		{"the owner on a capped token does not", Principal{WorkspaceRole: "OWNER", TokenCeiling: Manager}, Purge, Place{Kind: AgentHome, Agent: "alex", Root: true}, CodePlaceRoot},
		{"an agent does not rename its own home", alex, Organize, Place{Kind: AgentHome, Agent: "alex", Root: true}, CodePlaceRoot},
		{"files go into an agent's home", editor, Write, Place{Kind: AgentHome, Agent: "alex", Root: true}, "✓"},
		{"the shared root is not renamed", Principal{WorkspaceRole: "OWNER"}, Organize, Place{Kind: CrewShared, Root: true}, CodePlaceRoot},
		{"the crew root is listed", editor, Read, Place{Kind: CrewRoot, Root: true}, "✓"},
		{"nothing is written at the crew root", Principal{WorkspaceRole: "OWNER"}, Write, Place{Kind: CrewRoot, Root: true}, CodePlaceRoot},
		{"an agent does not write onto the crew root folder", alex, Write, Place{Kind: CrewRoot, Root: true}, CodePlaceRoot},
		{"an agent writes a loose file in its working directory", alex, Write, Place{Kind: CrewRoot}, "✓"},
		{"a viewer does not write a loose crew-root file", Principal{WorkspaceRole: "VIEWER", CrewMember: true}, Write, Place{Kind: CrewRoot}, CodeReadOnly},
		{"an editor writes a loose crew-root file", editor, Write, Place{Kind: CrewRoot}, "✓"},

		{"trash is read by a viewer", viewer, Read, Place{Kind: Trash}, "✓"},
		{"an editor restores", editor, Restore, Place{Kind: Trash}, "✓"},
		{"a viewer does not restore", viewer, Restore, Place{Kind: Trash}, CodeReadOnly},
		{"an editor does not purge", editor, Purge, Place{Kind: Trash}, CodeManagerOnly},
		{"a manager purges", manager, Purge, Place{Kind: Trash}, "✓"},
		{"nothing is written into the trash", Principal{WorkspaceRole: "OWNER"}, Write, Place{Kind: Trash}, CodeOutside},
		{"an agent restores its own", alex, Restore, Place{Kind: Trash, Agent: "alex"}, "✓"},
		{"an agent does not restore another's", alex, Restore, Place{Kind: Trash, Agent: "sam"}, CodeAgentScope},
		{"an agent without a slug reaches nothing", Principal{Kind: Agent}, Read, home, CodeAgentScope},
	}
	for _, c := range cases {
		check(t, c.name, c.p, c.a, c.pl, c.want)
	}
}

func TestDecide_DenialNeverNamesAChat(t *testing.T) {
	secret := "chat-q4-layoffs"
	for _, p := range []Principal{editor, viewer, {WorkspaceRole: "MEMBER"}, alex} {
		for _, a := range Actions {
			d := Decide(p, a, Place{Kind: ChatAttachments, Agent: "sam", Chat: secret})
			if strings.Contains(d.Reason, secret) || strings.Contains(d.Code, secret) {
				t.Fatalf("%+v %s leaks the chat: %+v", p, a, d)
			}
		}
	}
}

func TestAllowed_ListsTheMatrixRow(t *testing.T) {
	got := fmt.Sprint(Allowed(editor, Place{Kind: AgentHome, Agent: "alex"}))
	if got != "[read write organize restore]" {
		t.Errorf("editor = %s", got)
	}
	if got := fmt.Sprint(Allowed(viewer, Place{Kind: CrewShared})); got != "[read]" {
		t.Errorf("viewer = %s", got)
	}
	if got := fmt.Sprint(Allowed(Principal{WorkspaceRole: "OWNER"}, Place{Kind: Runs, Agent: "alex", Run: "r", InAudience: true})); got != "[read]" {
		t.Errorf("owner on a run = %s", got)
	}
	if got := Allowed(Principal{WorkspaceRole: "MEMBER"}, Place{Kind: CrewShared}); len(got) != 0 {
		t.Errorf("outsider = %v", got)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		key  string
		want Place
	}{
		{"c1", Place{Kind: CrewRoot, Root: true}},
		{"c1/alex", Place{Kind: AgentHome, Agent: "alex", Root: true}},
		{"c1/alex/notes.md", Place{Kind: AgentHome, Agent: "alex"}},
		{"c1/alex/inputs/runs.csv", Place{Kind: AgentHome, Agent: "alex"}},
		{"c1/alex/attachments", Place{Kind: ChatAttachments, Agent: "alex", Root: true}},
		{"c1/alex/Attachments/chat1/a/x.png", Place{Kind: ChatAttachments, Agent: "alex", Chat: "chat1"}},
		{"c1/alex/runs", Place{Kind: Runs, Agent: "alex", Root: true}},
		{"c1/alex/RUNS/msg_1/out.txt", Place{Kind: Runs, Agent: "alex", Run: "msg_1"}},
		{"c1/alex/runs/r1/.factory/mcp.json", Place{Kind: Protected, Agent: "alex"}},
		{"c1/alex/RUNS/r1/opencode.json", Place{Kind: Protected, Agent: "alex"}},
		{"c1/alex/runs/r1/docs/opencode.json", Place{Kind: Runs, Agent: "alex", Run: "r1"}},
		{"c1/alex/.mcp.json", Place{Kind: Protected, Agent: "alex"}},
		{"c1/alex/.codex/auth.json", Place{Kind: Protected, Agent: "alex"}},
		{"c1/alex/.codex/skills/x.md", Place{Kind: AgentHome, Agent: "alex"}},
		{"crews/c1/shared", Place{Kind: CrewShared, Root: true}},
		{"crews/c1/shared/plan.md", Place{Kind: CrewShared}},
		{"crews/c2/shared/plan.md", Place{Kind: Outside}},
		{"c2/alex/x", Place{Kind: Outside}},
		{"c1/../c2/x", Place{Kind: Outside}},
		{"c1/.staged/x", Place{Kind: Outside}},
		{"", Place{Kind: Outside}},
	}
	for _, c := range cases {
		if got := Classify("c1", c.key); got != c.want {
			t.Errorf("Classify(%q) = %+v, want %+v", c.key, got, c.want)
		}
	}
	if got := Classify("a/b", "a/b/x"); got.Kind != Outside {
		t.Errorf("unsafe crew id classified as %+v", got)
	}
}

func TestEnclosesGuardedAndLandsInGuarded(t *testing.T) {
	const c = "crew1"
	for key, want := range map[string]bool{
		c:                                      true, // the crew root
		c + "/alex":                            true, // an agent's whole home
		c + "/alex/attachments":                true,
		c + "/alex/Attachments":                true,
		c + "/alex/runs":                       true,
		c + "/alex/.codex":                     true,
		c + "/alex/.CODEX":                     true,
		c + "/alex/.gemini":                    true,
		c + "/alex/.cursor":                    true,
		c + "/alex/.factory":                   true,
		c + "/alex/.codex/auth.json":           true, // protected itself
		c + "/alex/.mcp.json":                  true,
		c + "/../x":                            true,  // outside
		c + "/alex/attachments/chat1":          false, // one chat's audience
		c + "/alex/attachments/chat1/a1/f.pdf": false,
		c + "/alex/runs/r1":                    true, // the run can contain generated files
		c + "/alex/runs/r1/.factory":           true,
		c + "/alex/runs/r1/docs":               false,
		c + "/alex/reports":                    false,
		c + "/alex/.codex-notes":               false,
		"crews/" + c + "/shared/brief":         false,
		"crews/" + c + "/shared":               false,
	} {
		if got := EnclosesGuarded(c, key); got != want {
			t.Errorf("EnclosesGuarded(%q) = %v, want %v", key, got, want)
		}
	}
	for key, want := range map[string]bool{
		c + "/alex/.codex":                true,
		c + "/alex/runs/r1/.factory":      true,
		c + "/alex/runs/r1/docs":          false,
		c + "/alex/.codex/x.txt":          true,
		c + "/alex/.Gemini/sub/x":         true,
		c + "/alex/.cursor/y":             true,
		c + "/alex/reports/x":             false,
		c + "/alex/.codex-notes/x":        false,
		"crews/" + c + "/shared/.codex/x": false,
	} {
		if got := LandsInGuarded(c, key); got != want {
			t.Errorf("LandsInGuarded(%q) = %v, want %v", key, got, want)
		}
	}
}
