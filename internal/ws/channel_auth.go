package ws

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// DBChannelAuthorizer checks channel access against workspace membership in the DB.
type DBChannelAuthorizer struct {
	db *sql.DB
}

// NewDBChannelAuthorizer creates a channel authorizer backed by workspace
// membership queries against the given database.
//
// Panics if db is nil: a nil DB handle is a startup-time misconfiguration, and
// failing fast here gives the operator a loud signal instead of a delayed nil
// dereference the first time a client tries to subscribe. CanSubscribe also
// keeps a defensive nil check so a synthetically constructed zero value still
// fails closed rather than panicking on the auth path.
func NewDBChannelAuthorizer(db *sql.DB) *DBChannelAuthorizer {
	if db == nil {
		panic("ws: NewDBChannelAuthorizer called with nil *sql.DB")
	}
	return &DBChannelAuthorizer{db: db}
}

// CanDeliver rechecks queued frames immediately before socket delivery. An
// already-open socket cannot retain access after a policy/audience change.
// Empty-channel frames are protocol control messages; they still enforce the
// restricted-profile ceiling. Errors deny delivery rather than retain a cache.
func (a *DBChannelAuthorizer) CanDeliver(ctx context.Context, userID, channel string) (bool, error) {
	if channel != "" {
		return a.CanSubscribe(ctx, userID, channel)
	}
	if a == nil || a.db == nil || userID == "" {
		return false, nil
	}
	return a.trustedAccountActive(ctx, userID)
}

// CanSubscribe reports whether the user is allowed to subscribe to the given
// channel. Channel format: "type:id" (e.g., "workspace:abc123",
// "session:xyz456").
//
// The two return values distinguish a DEFINITIVE deny (false, nil — the
// membership row provably does not exist) from a FAILED CHECK (false,
// non-nil err — DB timeout, closed handle, momentary unavailability).
// Callers on the grant path (subscribe/resume/send) must treat both as
// deny — fail closed. The hub's periodic re-authorization sweep must only
// act on a definitive deny: revoking every live subscription because one
// tick's queries hit a transient DB hiccup would mass-disconnect clients
// that are still perfectly authorized (and the frontend does not
// re-subscribe without a reconnect).
//
// Structural denies (missing authorizer/DB/userID, malformed channel,
// unknown channel type) are definitive: they cannot heal on retry.
func (a *DBChannelAuthorizer) CanSubscribe(ctx context.Context, userID, channel string) (bool, error) {
	if a == nil || a.db == nil || userID == "" {
		return false, nil
	}
	// Parse "type:id" without allocating a []string — previously strings.SplitN
	// cost one slice header per subscription call.
	idx := strings.IndexByte(channel, ':')
	if idx <= 0 || idx == len(channel)-1 {
		return false, nil
	}
	chType, chID := channel[:idx], channel[idx+1:]

	// Token/replay frames dominate delivery checks. Resolve both the global
	// ceiling and exact audience in one indexed SQL snapshot, without a cache.
	if chType == "session" || chType == "chat-hints" {
		return a.isSessionOwner(ctx, userID, chID)
	}
	// Resource channels combine the live account/restricted ceiling and exact
	// membership in one snapshot. Protocol/global channels keep their existing
	// account check, and conversation channels keep the audience snapshot above.
	switch chType {
	case "workspace", "keeper", "journal", "crew", "files", "agent", "mission", "page":
	default:
		active, err := a.trustedAccountActive(ctx, userID)
		if err != nil || !active {
			return false, err
		}
	}

	switch chType {
	case "workspace":
		return a.isMemberOfWorkspace(ctx, userID, chID)
	case "crew":
		return a.isMemberOfCrewWorkspace(ctx, userID, chID)
	case "agent":
		return a.isMemberOfAgentWorkspace(ctx, userID, chID)
	case "keeper":
		// keeper:{workspaceId} — requests with their intent, command and the
		// Keeper's reason, for the people who read the Keeper log and rule on
		// escalations: the workspace's owners and admins.
		return a.isAdminOfWorkspace(ctx, userID, chID)
	case "journal":
		// journal:{workspaceId} — the opt-in realtime journal firehose (the
		// journal→WS bridge broadcasts `journal.entry` here). Gated on the
		// same workspace membership as the tenant's other channels; a client
		// must explicitly subscribe, so non-journal tabs never receive it.
		return a.isMemberOfWorkspace(ctx, userID, chID)
	case "files":
		// files:{crewId} — check crew's workspace membership
		return a.isMemberOfCrewWorkspace(ctx, userID, chID)
	case "mission":
		// mission:{missionId} — check mission's workspace membership
		return a.isMemberOfMissionWorkspace(ctx, userID, chID)
	case "page":
		// page:{pageId} — every open page subscribes to one channel and a
		// push broadcasts an invalidation on it (docs/specs/pages.md §10b.5b).
		//
		// Without this case the authorizer fell through to default:false and
		// no client could ever subscribe — the same failure the "user" case
		// below records as issue #614. It went unnoticed because Pages also
		// broadcasts to workspace:{id}, which the app subscribes to by
		// default, so live updates appeared to work while fanning every push
		// out to the whole workspace.
		//
		// Shared pages retain the workspace membership gate; panel content is
		// re-read through the normal authorised HTTP path. Private artifacts
		// additionally require the current page owner or live workspace OWNER.
		// Both audiences still require current membership and account eligibility,
		// checked together for every frame, including after ownership changes.
		return a.isMemberOfPageWorkspace(ctx, userID, chID)
	case "user":
		// user:{userId} — the identity-scoped channel. Only the user
		// themselves may subscribe; there is no workspace membership to
		// consult because the channel is scoped to the identity, not a
		// tenant. Without this case the authorizer fell through to
		// default:false, so no client could ever subscribe (issue #614).
		//
		// It carries inbox.updated for chat replies (internal/chatnotify) and
		// page.access_recheck, so nobody may subscribe to another user's channel.
		return userID == chID, nil
	case "providers":
		// global channel — any authenticated user
		return userID != "", nil
	default:
		return false, nil
	}
}

// existsRow adapts a single-row EXISTS-style Scan result to the
// (allowed, error) contract: a row means allow, sql.ErrNoRows means a
// definitive deny, anything else is a failed check the caller must not
// interpret as "access removed".
func existsRow(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, err
}

// Same live-account and global restricted ceiling as trustedAccountActive,
// evaluated in the selected resource's statement, without caching any allow.
const trustedChannelMember = ` AND EXISTS(SELECT 1 FROM users u WHERE u.id=? AND u.suspended_at IS NULL AND NOT EXISTS(SELECT 1 FROM workspace_members restricted WHERE restricted.user_id=u.id AND restricted.access_mode='restricted'))`

func (a *DBChannelAuthorizer) isMemberOfWorkspace(ctx context.Context, userID, workspaceID string) (bool, error) {
	var exists int
	err := a.db.QueryRowContext(ctx, `SELECT 1 FROM workspace_members WHERE workspace_id=? AND user_id=?`+trustedChannelMember, workspaceID, userID, userID).Scan(&exists)
	return existsRow(err)
}

func (a *DBChannelAuthorizer) isAdminOfWorkspace(ctx context.Context, userID, workspaceID string) (bool, error) {
	var exists int
	err := a.db.QueryRowContext(ctx, `SELECT 1 FROM workspace_members WHERE workspace_id=? AND user_id=? AND role IN ('OWNER','ADMIN')`+trustedChannelMember, workspaceID, userID, userID).Scan(&exists)
	return existsRow(err)
}

func (a *DBChannelAuthorizer) isMemberOfCrewWorkspace(ctx context.Context, userID, crewID string) (bool, error) {
	var exists int
	err := a.db.QueryRowContext(ctx, `SELECT 1 FROM crews c JOIN workspace_members wm ON wm.workspace_id=c.workspace_id AND wm.user_id=? WHERE c.id=? AND c.deleted_at IS NULL`+trustedChannelMember, userID, crewID, userID).Scan(&exists)
	return existsRow(err)
}

func (a *DBChannelAuthorizer) isMemberOfAgentWorkspace(ctx context.Context, userID, agentID string) (bool, error) {
	var exists int
	err := a.db.QueryRowContext(ctx, `SELECT 1 FROM agents a JOIN workspace_members wm ON wm.workspace_id=a.workspace_id AND wm.user_id=? WHERE a.id=? AND a.deleted_at IS NULL`+trustedChannelMember, userID, agentID, userID).Scan(&exists)
	return existsRow(err)
}

func (a *DBChannelAuthorizer) isMemberOfMissionWorkspace(ctx context.Context, userID, missionID string) (bool, error) {
	var exists int
	err := a.db.QueryRowContext(ctx, `SELECT 1 FROM missions m JOIN crews c ON c.id=m.crew_id JOIN workspace_members wm ON wm.workspace_id=c.workspace_id AND wm.user_id=? WHERE m.id=?`+trustedChannelMember, userID, missionID, userID).Scan(&exists)
	return existsRow(err)
}

func (a *DBChannelAuthorizer) isMemberOfPageWorkspace(ctx context.Context, userID, pageID string) (bool, error) {
	var exists int
	// A published workbook keeps its content audience on the channel: the
	// owner, the workspace OWNER and the editors the owner named (a user write
	// grant issued by the owner), never every member of the workspace.
	err := a.db.QueryRowContext(ctx, `SELECT 1 FROM pages p JOIN workspace_members wm ON wm.workspace_id=p.workspace_id AND wm.user_id=? WHERE p.id=? AND (
 (p.private_audience=0 AND NOT EXISTS(SELECT 1 FROM gridcraft_heads h WHERE h.page_id=p.id))
 OR p.owner_user_id=? OR wm.role='OWNER'
 OR (p.private_audience=0 AND EXISTS(SELECT 1 FROM page_grants g WHERE g.page_id=p.id AND g.subject_type='user' AND g.subject_id=wm.user_id AND g.level='write' AND g.granted_by_user_id=p.owner_user_id AND g.retired_at IS NULL)))`+trustedChannelMember, userID, pageID, userID, userID).Scan(&exists)
	return existsRow(err)
}

func (a *DBChannelAuthorizer) isSessionOwner(ctx context.Context, userID, chatID string) (bool, error) {
	return chataudience.ReadConversation(ctx, a.db, chatID, userID, "", chataudience.SurfaceLive, true)
}

// CanAct reports whether the user may write in a chat: send, queue, or run an
// answer again. Watching it because of a role is not enough.
func (a *DBChannelAuthorizer) CanAct(ctx context.Context, userID, chatID string) (bool, error) {
	if a == nil || a.db == nil || userID == "" {
		return false, nil
	}
	return chataudience.CanReadArtifactConversation(ctx, a.db, chatID, userID, "", true)
}

// Broad and protocol channels require a live account behind the trusted account
// ceiling. Resolve both conditions in one snapshot; conversation channels use
// their existing audience snapshot instead.
func (a *DBChannelAuthorizer) trustedAccountActive(ctx context.Context, userID string) (bool, error) {
	var active bool
	err := a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users u
 WHERE u.id=? AND u.suspended_at IS NULL
 AND NOT EXISTS(SELECT 1 FROM workspace_members m WHERE m.user_id=u.id AND m.access_mode='restricted'))`, userID).Scan(&active)
	return active, err
}

// CanReadCosts reports whether userID may read money amounts on channel
// (#3590): OWNER or ADMIN of the workspace the channel belongs to. Frames the
// writer cannot clear this way are sent with the costvis fields removed, so
// every failure here means "redact", never "drop the user" or "send as is".
func (a *DBChannelAuthorizer) CanReadCosts(ctx context.Context, userID, channel string) (bool, error) {
	if a == nil || a.db == nil || userID == "" {
		return false, nil
	}
	idx := strings.IndexByte(channel, ':')
	if idx <= 0 || idx == len(channel)-1 {
		return false, nil
	}
	chType, chID := channel[:idx], channel[idx+1:]
	var lookup string
	switch chType {
	case "workspace", "journal", "keeper":
		lookup = `SELECT ?`
	case "crew", "files":
		lookup = `SELECT workspace_id FROM crews WHERE id = ?`
	case "agent":
		lookup = `SELECT workspace_id FROM agents WHERE id = ?`
	case "mission":
		lookup = `SELECT c.workspace_id FROM missions m JOIN crews c ON c.id = m.crew_id WHERE m.id = ?`
	case "session", "chat-hints":
		lookup = `SELECT workspace_id FROM chats WHERE id = ?`
	case "page":
		lookup = `SELECT workspace_id FROM pages WHERE id = ?`
	default:
		return false, nil
	}
	var role string
	err := a.db.QueryRowContext(ctx,
		`SELECT m.role FROM workspace_members m WHERE m.user_id = ? AND m.workspace_id = (`+lookup+`)`,
		userID, chID).Scan(&role)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return role == "OWNER" || role == "ADMIN", nil
}
