package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/chatbridge"
)

// AgentAccess is an agent as somebody deciding what to tell it has to know it.
type AgentAccess struct {
	ID, Name, CrewName string
	// Hash changes with what the agent can do and with who may read its work and
	// its notes. Secret values are not part of it.
	Hash string
}

// AgentAccessReader is an AgentRunner that can say whom a step would tell.
type AgentAccessReader interface {
	AgentAccess(ctx context.Context, workspaceID, crewID, slug string) (AgentAccess, error)
}

// ErrAgentAccessChanged: the agent is not the one that was agreed to any more.
// Nothing was handed to it.
var ErrAgentAccessChanged = errors.New("what the agent can do, or who can read its work, has changed")

func (r *OrchestratorRunner) AgentAccess(ctx context.Context, workspaceID, crewID, slug string) (AgentAccess, error) {
	id, err := r.resolveAgentID(ctx, workspaceID, crewID, slug)
	if err != nil {
		return AgentAccess{}, err
	}
	a := AgentAccess{ID: id}
	if err := r.db.QueryRowContext(ctx, `SELECT a.name,c.name FROM agents a JOIN crews c ON c.id=a.crew_id WHERE a.id=?`, id).Scan(&a.Name, &a.CrewName); err != nil {
		return AgentAccess{}, err
	}
	info, err := r.resolver.ResolveAgent(ctx, id, workspaceID)
	if err != nil {
		return AgentAccess{}, fmt.Errorf("resolve agent config: %w", err)
	}
	a.Hash, err = r.accessHash(ctx, info, workspaceID)
	return a, err
}

// stillAgreed compares what was agreed to with the agent about to be called and
// with the agent as it is set up now.
func (r *OrchestratorRunner) stillAgreed(ctx context.Context, req AgentStepRequest, info *chatbridge.ChatInfo) error {
	if req.StillAgreed == nil {
		return nil
	}
	agreed, err := req.StillAgreed(ctx)
	if err != nil {
		return err
	}
	now, err := r.resolver.ResolveAgent(ctx, info.AgentID, req.WorkspaceID)
	if err != nil {
		return fmt.Errorf("resolve agent config: %w", err)
	}
	for _, used := range []*chatbridge.ChatInfo{info, now} {
		if hash, err := r.accessHash(ctx, used, req.WorkspaceID); err != nil {
			return err
		} else if hash != agreed {
			return ErrAgentAccessChanged
		}
	}
	return nil
}

// routineUsedLine is the only line of the list that changes when a routine runs.
var routineUsedLine = regexp.MustCompile(`^  used: (not yet invoked|\d+ invocations · last status: [a-z_]+)$`)

const routineSlugLine = "- slug: "

// promptWithoutUsage is a system prompt that stays the same when a routine ran
// once more: the list of routines says how often each did and is ordered by it.
// Whole entries are put in the order of their slugs. Everything else keeps its
// words and its place, so a description or an input stays with its routine.
func promptWithoutUsage(prompt string) string {
	lines := strings.Split(prompt, "\n")
	start := len(lines) - 1
	for start >= 0 && lines[start] != "[AVAILABLE ROUTINES]" {
		start--
	}
	if start < 0 {
		return prompt
	}
	out, tail := slices.Clone(lines[:start]), []string{}
	var entries [][]string
	open := false
	for _, line := range lines[start:] {
		switch {
		case strings.HasPrefix(line, routineSlugLine):
			entries, open = append(entries, []string{line}), true
		case open && routineUsedLine.MatchString(line):
		case open:
			entries[len(entries)-1] = append(entries[len(entries)-1], line)
			open = line != ""
		case len(entries) == 0:
			out = append(out, line)
		default:
			tail = append(tail, line)
		}
	}
	slices.SortStableFunc(entries, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
	for _, entry := range entries {
		out = append(out, entry...)
	}
	return strings.Join(append(out, tail...), "\n")
}

func (r *OrchestratorRunner) accessHash(ctx context.Context, info *chatbridge.ChatInfo, workspaceID string) (string, error) {
	var list []string
	add := func(kind string, values ...any) {
		raw, _ := json.Marshal(append([]any{kind}, values...))
		list = append(list, string(raw))
	}
	add("agent", info.AgentID, info.CrewID, info.AgentRole, info.CLIAdapter, info.LLMModel, info.LLMProvider, info.LocalModelBaseURL,
		info.ToolProfile, info.MemoryEnabled, info.ApprovalMode, info.NetworkMode, info.AllowedDomains, info.AllowPrivateEndpoints, info.PrivilegedAllowed)
	add("prompt", sha256.Sum256([]byte(promptWithoutUsage(info.SystemPrompt))))
	add("servers", info.CrewMCPConfigJSON, info.AgentMCPConfigJSON)
	for _, c := range info.Credentials {
		add("credential", c.ID, c.EnvVarName, c.Type, c.Provider, c.BaseURL, c.HandleOnly, c.Sensitivity)
	}
	for _, s := range info.MCPServers {
		add("server", s.ID, s.Name, s.Endpoint, s.Command, s.Args, s.DisabledTools)
	}
	for _, s := range info.InstalledSkills {
		add("skill", s.Vendor, s.Slug, sha256.Sum256([]byte(s.Content)))
	}
	for _, m := range info.CrewMembers {
		add("colleague", m.ID)
	}
	for _, c := range info.ConnectedCrews {
		add("crew", c.Slug, c.Direction)
	}
	// Whoever talks to the agent later may get something out of its notes, and
	// a role decides who reads its work.
	rows, err := r.db.QueryContext(ctx, `SELECT 'member',wm.id,wm.role,wm.access_mode FROM workspace_members wm WHERE wm.workspace_id=?
 UNION ALL SELECT 'grant',g.member_id,g.operation,g.resource_kind FROM live_access_grants g JOIN workspace_members wm ON wm.id=g.member_id AND wm.workspace_id=? WHERE g.agent_id=?`, workspaceID, workspaceID, info.AgentID)
	if err != nil {
		return "", fmt.Errorf("who reads the work of the agent: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id, what, how string
		if err := rows.Scan(&kind, &id, &what, &how); err != nil {
			return "", err
		}
		add(kind, id, what, how)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	sort.Strings(list)
	raw, err := json.Marshal(list)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
