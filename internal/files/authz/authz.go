// Package authz decides what a person or an agent may do with a crew file.
//
// One decision, Decide(principal, action, place), answers every door: the web
// API, the CLI (which goes through the API) and the crew runtime. It is pure:
// the caller loads who the principal is (workspace role, crew membership,
// token limits, grants) and what the object is (its place, and for chat
// attachments and run records whether the principal is in the chat's
// audience), and this package applies the rules.
//
// Fixed boundaries come first and nothing inside them can widen them: the
// workspace role's ceiling, a token's ceiling, the kind of place (run records
// are the runtime's, generated configuration is never served) and the
// audience of a chat. Inside the boundaries, crew membership or an explicit
// grant on the item gives a level — Viewer, Editor or Manager — and the level
// allows the actions of the matrix in docs/specs/crew-files.md.
package authz

import (
	"path"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// Action is one operation on a file or folder.
type Action string

const (
	// Read is to see, open, download and add to a chat.
	Read Action = "read"
	// Write is to upload, create a folder and edit.
	Write Action = "write"
	// Organize is to rename, move and move to the trash.
	Organize Action = "organize"
	// Restore is to restore from the trash or an earlier version.
	Restore Action = "restore"
	// Share is to grant access and change roles.
	Share Action = "share"
	// Purge is to delete for good.
	Purge Action = "purge"
)

// Actions is every action, in the order the matrix lists them.
var Actions = []Action{Read, Write, Organize, Restore, Share, Purge}

// Level is what membership or a grant gives a person over an item.
type Level int

const (
	None Level = iota
	Viewer
	Editor
	Manager
)

func (l Level) String() string {
	switch l {
	case Viewer:
		return "viewer"
	case Editor:
		return "editor"
	case Manager:
		return "manager"
	}
	return "none"
}

// ParseLevel reads a level name ("viewer", "editor", "manager"), in any case.
func ParseLevel(s string) Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "viewer":
		return Viewer
	case "editor":
		return Editor
	case "manager":
		return Manager
	}
	return None
}

// Kind is who is acting.
type Kind int

const (
	Person Kind = iota
	Agent
)

// Principal is who asks, as the caller loaded it.
type Principal struct {
	Kind Kind

	// WorkspaceRole is the person's role in the workspace (OWNER, ADMIN,
	// MANAGER, MEMBER, VIEWER). An empty or unknown role reaches nothing.
	WorkspaceRole string
	// CrewMember reports enrolment in the crew (crew_members).
	CrewMember bool
	// CrewRole is the per-crew role override (crew_members.role), or "".
	CrewRole string
	// Grant is the level an explicit grant gives on this item (the item
	// itself or a folder above it), or None.
	Grant Level
	// TokenCeiling caps everything when the request carries a restricted
	// token (a CLI token limited to reading, for example). None means no cap.
	TokenCeiling Level

	// AgentSlug is the acting agent, for Kind Agent.
	AgentSlug string
}

// PlaceKind is the kind of place an item is in.
type PlaceKind string

const (
	// AgentHome is an agent's working outputs: <crew>/<slug>/… outside
	// attachments/ and runs/.
	AgentHome PlaceKind = "agent_home"
	// ChatAttachments is a chat's attachments: <crew>/<slug>/attachments/<chat>/….
	ChatAttachments PlaceKind = "chat"
	// Runs is an agent's run records: <crew>/<slug>/runs/<run>/….
	Runs PlaceKind = "runs"
	// CrewShared is crews/<crew>/shared/….
	CrewShared PlaceKind = "crew_shared"
	// CrewRoot is the crew's output root and its own loose files.
	CrewRoot PlaceKind = "crew_root"
	// Trash holds what was moved to the trash.
	Trash PlaceKind = "trash"
	// Protected is generated agent configuration: never served or written.
	Protected PlaceKind = "protected"
	// Outside is anything that is not this crew's.
	Outside PlaceKind = "outside"
)

// Place is where an item is.
type Place struct {
	Kind PlaceKind
	// Agent is the agent whose home, attachments or run records hold it.
	Agent string
	// Chat and Run name the chat or run that owns an attachment or a run
	// record, for the caller that resolves the audience.
	Chat string
	Run  string
	// Root marks the folder that is the place itself (an agent's home, the
	// shared root, the attachments or runs folder), which is never renamed,
	// moved or deleted.
	Root bool
	// InAudience is set by the caller for ChatAttachments and Runs: whether
	// the principal may read that chat (for a run, the run's chat; a run
	// without a chat is the crew's). Ignored for other places.
	InAudience bool
}

// Decision is the answer. Code is stable for clients; Reason is a sentence a
// person can act on. A denial never names a chat the principal may not see.
type Decision struct {
	Allow  bool
	Code   string
	Reason string
}

// NotFound reports whether the denial must look like a missing file (an item
// whose existence the principal may not learn).
func (d Decision) NotFound() bool { return !d.Allow && d.Code == CodeNotFound }

// Denial codes.
const (
	CodeNotFound    = "not_found"
	CodeNotInCrew   = "crew_members_only"
	CodeReadOnly    = "read_only"
	CodeManagerOnly = "manager_only"
	CodeRuntimeOnly = "runtime_only"
	CodeProtected   = "protected"
	CodeOutside     = "outside"
	CodePlaceRoot   = "place_root"
	CodeTokenScope  = "token_scope"
	CodeAgentScope  = "agent_scope"
	CodeChatOwned   = "chat_owned"
	CodeEncloses    = "encloses_guarded"
)

var reasons = map[string]string{
	CodeNotFound:    "File not found",
	CodeNotInCrew:   "Only members of this crew can open its files.",
	CodeReadOnly:    "You can view this but not change it. Ask a crew manager for edit access.",
	CodeManagerOnly: "Only a crew manager can do this.",
	CodeRuntimeOnly: "Run records are written by the runtime only.",
	CodeProtected:   "This file is generated by Crewship for the agent and is never served or changed.",
	CodeOutside:     "This path is not one of the crew's files.",
	CodePlaceRoot:   "This folder belongs to the crew's layout and can't be renamed, moved or deleted.",
	CodeTokenScope:  "This token can't do that. Use a token with write access.",
	CodeAgentScope:  "An agent can only read another agent's working outputs.",
	CodeChatOwned:   "Attachments follow their chat's audience. Copy the file to Crew shared to share it.",
	CodeEncloses:    "This folder holds chat attachments, run records or the agent's generated configuration, so it can't be copied, moved or trashed as a whole. Pick the files inside instead.",
}

func allow() Decision { return Decision{Allow: true} }

func deny(code string) Decision { return Decision{Code: code, Reason: reasons[code]} }

var roleRank = map[string]int{"VIEWER": 1, "MEMBER": 2, "MANAGER": 3, "ADMIN": 4, "OWNER": 5}

func roleLevel(role string) Level {
	switch strings.ToUpper(role) {
	case "OWNER", "ADMIN", "MANAGER":
		return Manager
	case "MEMBER":
		return Editor
	case "VIEWER":
		return Viewer
	}
	return None
}

// PersonLevel is the level a person has over an item inside the boundaries:
//
//   - workspace OWNER and ADMIN are Managers of every crew;
//   - a crew member is an Editor by default, a Manager with a MANAGER role in
//     the workspace or the crew, and a Viewer as a workspace VIEWER;
//   - anyone else has what an explicit grant on the item gives;
//   - the workspace role caps it (a VIEWER is a Viewer whatever a grant
//     says) and so does a restricted token.
func PersonLevel(p Principal) Level {
	wr := strings.ToUpper(p.WorkspaceRole)
	if _, known := roleRank[wr]; !known {
		return None
	}
	var level Level
	switch {
	case wr == "OWNER" || wr == "ADMIN":
		level = Manager
	case p.CrewMember:
		role := wr
		if cr := strings.ToUpper(p.CrewRole); roleRank[cr] > roleRank[role] {
			role = cr
		}
		level = roleLevel(role)
	}
	if p.Grant > level {
		level = p.Grant
	}
	if wr == "VIEWER" && level > Viewer {
		level = Viewer
	}
	if p.TokenCeiling != None && level > p.TokenCeiling {
		level = p.TokenCeiling
	}
	return level
}

// need is the level each action needs in a working place.
var need = map[Action]Level{
	Read:     Viewer,
	Write:    Editor,
	Organize: Editor,
	Restore:  Editor,
	Share:    Manager,
	Purge:    Manager,
}

// Decide answers whether principal may do action on an item in place.
func Decide(p Principal, a Action, pl Place) Decision {
	if _, ok := need[a]; !ok {
		return deny(CodeOutside)
	}
	switch pl.Kind {
	case Protected:
		return deny(CodeProtected)
	case Outside, "":
		return deny(CodeOutside)
	}
	if p.Kind == Agent {
		return decideAgent(p, a, pl)
	}
	return decidePerson(p, a, pl)
}

func decidePerson(p Principal, a Action, pl Place) Decision {
	level := PersonLevel(p)
	if level == None {
		if p.CrewMember || p.Grant != None || strings.ToUpper(p.WorkspaceRole) == "OWNER" || strings.ToUpper(p.WorkspaceRole) == "ADMIN" {
			// Reachable, but a restricted token or unknown role leaves nothing.
			return deny(CodeTokenScope)
		}
		return deny(CodeNotInCrew)
	}
	// What a person reaches through a chat is that chat's: outside its
	// audience the item does not exist for them.
	// The attachments or runs folder itself belongs to no single chat.
	if (pl.Kind == ChatAttachments || pl.Kind == Runs) && !pl.Root && !pl.InAudience {
		return deny(CodeNotFound)
	}
	switch pl.Kind {
	case Runs:
		if a != Read {
			return deny(CodeRuntimeOnly)
		}
	case ChatAttachments:
		if a == Share {
			return deny(CodeChatOwned)
		}
	case Trash:
		if a == Write || a == Organize || a == Share {
			return deny(CodeOutside)
		}
	case CrewRoot:
		// The root holds the agents' homes; only its loose files (what an
		// agent saved to its working directory) are worked on.
		if pl.Root && a != Read {
			return deny(CodePlaceRoot)
		}
	}
	// A place's own folder keeps its name and position. Only those who read
	// every chat (workspace OWNER and ADMIN) may clear one for good, since it
	// can hold other people's attachments.
	if pl.Root && (a == Organize || a == Purge && !readsEveryChat(p)) {
		return deny(CodePlaceRoot)
	}
	if level >= need[a] {
		return allow()
	}
	return deny(levelDenial(p, a, level))
}

func readsEveryChat(p Principal) bool {
	wr := strings.ToUpper(p.WorkspaceRole)
	return (wr == "OWNER" || wr == "ADMIN") && p.TokenCeiling == None
}

// levelDenial names why the level fell short: the token, the workspace
// role, or the item's role.
func levelDenial(p Principal, a Action, level Level) string {
	if p.TokenCeiling != None && level == p.TokenCeiling {
		uncapped := p
		uncapped.TokenCeiling = None
		if PersonLevel(uncapped) >= need[a] {
			return CodeTokenScope
		}
	}
	if need[a] == Manager {
		return CodeManagerOnly
	}
	return CodeReadOnly
}

func decideAgent(p Principal, a Action, pl Place) Decision {
	if p.AgentSlug == "" {
		return deny(CodeAgentScope)
	}
	own := pl.Agent == p.AgentSlug
	switch pl.Kind {
	case AgentHome:
		if !own {
			if a == Read {
				return allow()
			}
			return deny(CodeAgentScope)
		}
	case CrewShared:
		// Agents of a crew work in its shared tree.
	case ChatAttachments:
		if own && a == Read {
			return allow()
		}
		if !own {
			return deny(CodeNotFound)
		}
		return deny(CodeChatOwned)
	case Runs:
		if !own {
			return deny(CodeNotFound)
		}
		if a == Read {
			return allow()
		}
		return deny(CodeRuntimeOnly)
	case Trash:
		if own && (a == Read || a == Restore) {
			return allow()
		}
		return deny(CodeAgentScope)
	case CrewRoot:
		if pl.Root && a != Read {
			return deny(CodePlaceRoot)
		}
	}
	if pl.Root && (a == Organize || a == Purge) {
		return deny(CodePlaceRoot)
	}
	switch a {
	case Read, Write, Organize, Restore:
		return allow()
	}
	return deny(CodeManagerOnly)
}

// Allowed lists the actions Decide allows, in matrix order. An item in an API
// answer carries this list, and a client offers exactly these.
func Allowed(p Principal, pl Place) []Action {
	out := make([]Action, 0, len(Actions))
	for _, a := range Actions {
		if Decide(p, a, pl).Allow {
			out = append(out, a)
		}
	}
	return out
}

// protectedConfig is the generated per-agent configuration, relative to an
// agent root or run output directory. Never serve these files.
var protectedConfig = map[string]bool{
	".mcp.json":             true,
	".cursor/mcp.json":      true,
	".factory/mcp.json":     true,
	".gemini/settings.json": true,
	"opencode.json":         true,
	".codex/config.toml":    true,
	// The Codex and Gemini logins (#2428): a short-lived access token each.
	".codex/auth.json":         true,
	".gemini/oauth_creds.json": true,
}

// ProtectedConfigPaths lists the generated per-agent files, sorted by name.
func ProtectedConfigPaths() []string {
	out := make([]string, 0, len(protectedConfig))
	for p := range protectedConfig {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// IsProtectedConfig reports whether an agent-relative path is generated
// configuration. Exact matching keeps user documents in subfolders readable.
func IsProtectedConfig(rel string) bool {
	return protectedConfig[configRelativePath(rel)]
}

// A run root can contain the same generated names as the legacy agent root.
func configRelativePath(rel string) string {
	segment, rest, ok := strings.Cut(rel, "/")
	if !ok || !strings.EqualFold(segment, safepath.CrewRunOutputSegment) {
		return rel
	}
	run, name, _ := strings.Cut(rest, "/")
	if run == "" {
		return rel
	}
	return name
}

// Classify returns the place of a storage key of crewID:
//
//	<crew>                                  crew root (Root)
//	<crew>/<file>                           crew root
//	<crew>/<slug>                           agent home (Root)
//	<crew>/<slug>/attachments[/<chat>/…]    chat attachments
//	<crew>/<slug>/runs[/<run>/…]            run records
//	<crew>/<slug>/<generated config>        protected
//	<crew>/<slug>/…                         agent home
//	crews/<crew>/shared[/…]                 crew shared
//
// The attachments and runs folders match in any letter case, as a
// case-insensitive host file system would resolve them. Dot-segments and
// another crew's keys are Outside.
func Classify(crewID, storageKey string) Place {
	key := strings.ReplaceAll(storageKey, "\\", "/")
	key = strings.Trim(key, "/")
	if crewID == "" || strings.ContainsAny(crewID, "/\\") || key == "" || path.Clean(key) != key || key == ".." || strings.HasPrefix(key, "../") {
		return Place{Kind: Outside}
	}
	sharedRoot := "crews/" + crewID + "/shared"
	if key == sharedRoot {
		return Place{Kind: CrewShared, Root: true}
	}
	if strings.HasPrefix(key, sharedRoot+"/") {
		return Place{Kind: CrewShared}
	}
	if key == crewID {
		return Place{Kind: CrewRoot, Root: true}
	}
	rest, ok := strings.CutPrefix(key, crewID+"/")
	if !ok {
		return Place{Kind: Outside}
	}
	seg := strings.Split(rest, "/")
	if len(seg) == 1 {
		// A loose file at the crew root, or an agent's home folder. The
		// caller knows which from the listing (is_dir); a home is the usual
		// case for a folder and a loose file is read-only either way.
		return Place{Kind: AgentHome, Agent: seg[0], Root: true}
	}
	slug := seg[0]
	if strings.HasPrefix(slug, ".") {
		return Place{Kind: Outside}
	}
	rel := strings.Join(seg[1:], "/")
	if IsProtectedConfig(rel) {
		return Place{Kind: Protected, Agent: slug}
	}
	switch {
	case strings.EqualFold(seg[1], "attachments"):
		pl := Place{Kind: ChatAttachments, Agent: slug, Root: len(seg) == 2}
		if len(seg) >= 3 {
			pl.Chat = seg[2]
		}
		return pl
	case strings.EqualFold(seg[1], safepath.CrewRunOutputSegment):
		pl := Place{Kind: Runs, Agent: slug, Root: len(seg) == 2}
		if len(seg) >= 3 {
			pl.Run = seg[2]
		}
		return pl
	}
	return Place{Kind: AgentHome, Agent: slug}
}

// CrewRootFile is Classify for a loose file directly under the crew root,
// which the caller tells from an agent's home by the listing's is_dir.
func CrewRootFile() Place { return Place{Kind: CrewRoot} }

// guardedDirs are the folders of an agent's home that hold generated
// configuration (".codex" for ".codex/auth.json"), lower-cased.
var guardedDirs = func() map[string]bool {
	out := map[string]bool{}
	for p := range protectedConfig {
		if dir := path.Dir(p); dir != "." {
			out[strings.ToLower(dir)] = true
		}
	}
	return out
}()

// homeRel splits a key inside an agent's home into its slug and the path
// relative to the home; ok is false for any other key.
func homeRel(crewID, key string) (rel string, ok bool) {
	key = strings.Trim(strings.ReplaceAll(key, "\\", "/"), "/")
	rest, found := strings.CutPrefix(key, crewID+"/")
	if !found {
		return "", false
	}
	slug, rel, found := strings.Cut(rest, "/")
	if !found || slug == "" {
		return "", false
	}
	return rel, true
}

// EnclosesGuarded reports whether key, taken as a folder, is or contains a
// place that one decision on the folder does not cover: the crew root, an
// agent's home, an attachments or runs folder (each chat and run has its own
// audience), or a folder holding generated configuration. Copying, moving or
// trashing such a folder would carry out items its own decision never saw, so
// a caller refuses it whatever the folder's own decision says.
func EnclosesGuarded(crewID, key string) bool {
	pl := Classify(crewID, key)
	switch {
	case pl.Kind == Outside:
		return true
	case pl.Kind == CrewRoot, pl.Kind == AgentHome && pl.Root:
		return true
	case (pl.Kind == ChatAttachments || pl.Kind == Runs) && pl.Root:
		return true
	case pl.Kind == Protected:
		return true
	}
	if rel, ok := homeRel(crewID, key); ok {
		lower := strings.ToLower(configRelativePath(rel))
		for dir := range guardedDirs {
			if lower == "" || lower == dir || strings.HasPrefix(dir, lower+"/") {
				return true
			}
		}
	}
	return false
}

// LandsInGuarded reports whether key, as the place an item is moved, copied
// or restored to, is or lies inside a folder that holds generated
// configuration, so a folder can't be renamed into one. Saving a single
// non-generated file there stays allowed.
func LandsInGuarded(crewID, key string) bool {
	rel, ok := homeRel(crewID, key)
	if !ok {
		return false
	}
	lower := strings.ToLower(configRelativePath(rel))
	for dir := range guardedDirs {
		if lower == dir || strings.HasPrefix(lower, dir+"/") {
			return true
		}
	}
	return false
}

// ReasonFor is the sentence for a denial code.
func ReasonFor(code string) string { return reasons[code] }
