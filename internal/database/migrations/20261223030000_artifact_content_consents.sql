-- An App's owner lets one agent add content to that one App
-- (artifact_content_consents). The permission covers rows of the collections
-- the App showed as a diary when the owner allowed it, and no later one;
-- never its design, versions or sharing, and it only narrows what the agent
-- does for the owner: every use checks the owner's own rights again.
--
-- A permission ends for good. The triggers below end it when the owner hands
-- the App over or loses their place in the workspace, and when the agent is
-- removed or moves to another crew; a restore ends them all. Whoever ends it, the audit entry is written here, in the same
-- transaction. Coming back does not revive it.
CREATE TABLE artifact_content_consents (
    id                 TEXT NOT NULL PRIMARY KEY,
    workspace_id       TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    page_id            TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    agent_id           TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    granted_by_user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    granted_at         TEXT NOT NULL,
    collections_json   TEXT NOT NULL CHECK (json_valid(collections_json) AND json_type(collections_json) = 'array' AND json_array_length(collections_json) > 0),
    ended_at           TEXT,
    -- replaced: the owner allowed the same agent again, for other collections.
    end_reason         TEXT CHECK (end_reason IN ('withdrawn', 'replaced', 'owner_changed', 'owner_left', 'agent_removed', 'agent_moved', 'restored')),
    ended_by_user_id   TEXT REFERENCES users(id) ON DELETE SET NULL,
    CHECK ((ended_at IS NULL) = (end_reason IS NULL))
);
CREATE UNIQUE INDEX idx_artifact_content_consents_live ON artifact_content_consents(page_id, agent_id) WHERE ended_at IS NULL;
CREATE INDEX idx_artifact_content_consents_page ON artifact_content_consents(page_id);
CREATE INDEX idx_artifact_content_consents_agent ON artifact_content_consents(agent_id);
CREATE INDEX idx_artifact_content_consents_granted_by ON artifact_content_consents(granted_by_user_id);
CREATE INDEX idx_artifact_content_consents_ended_by ON artifact_content_consents(ended_by_user_id);
CREATE INDEX idx_artifact_content_consents_workspace ON artifact_content_consents(workspace_id);

-- What an agent asked for in a person's chat. The card in the chat reads it;
-- it grants nothing by itself. A run asks at most once.
CREATE TABLE artifact_content_requests (
    id            TEXT NOT NULL PRIMARY KEY,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    chat_id       TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    agent_id      TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    human_user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    run_id        TEXT NOT NULL UNIQUE,
    state         TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'allowed', 'declined')),
    page_id       TEXT REFERENCES pages(id) ON DELETE SET NULL,
    created_at    TEXT NOT NULL,
    answered_at   TEXT,
    CHECK ((state = 'pending') = (answered_at IS NULL))
);
CREATE INDEX idx_artifact_content_requests_chat ON artifact_content_requests(chat_id);
CREATE INDEX idx_artifact_content_requests_agent ON artifact_content_requests(agent_id);
CREATE INDEX idx_artifact_content_requests_human ON artifact_content_requests(human_user_id);
CREATE INDEX idx_artifact_content_requests_page ON artifact_content_requests(page_id);
CREATE INDEX idx_artifact_content_requests_workspace ON artifact_content_requests(workspace_id);

-- An ended permission stays ended, and a live one never changes what it is for.
CREATE TRIGGER artifact_content_consent_fixed BEFORE UPDATE OF workspace_id, page_id, agent_id, granted_by_user_id, granted_at, collections_json, ended_at, end_reason ON artifact_content_consents
WHEN OLD.ended_at IS NOT NULL OR NEW.workspace_id IS NOT OLD.workspace_id OR NEW.page_id IS NOT OLD.page_id OR NEW.agent_id IS NOT OLD.agent_id
  OR NEW.granted_by_user_id IS NOT OLD.granted_by_user_id OR NEW.granted_at IS NOT OLD.granted_at
  OR NEW.collections_json IS NOT OLD.collections_json
BEGIN
 SELECT RAISE(ABORT, 'a content permission can only be ended, once');
END;

-- Written only while the workspace exists, so deleting one is never blocked.
CREATE TRIGGER artifact_content_consent_ended AFTER UPDATE OF ended_at ON artifact_content_consents
WHEN OLD.ended_at IS NULL AND NEW.ended_at IS NOT NULL
BEGIN
 INSERT INTO audit_logs(id, workspace_id, user_id, action, entity_type, entity_id, metadata, created_at)
  SELECT lower(hex(randomblob(16))), w.id, NEW.ended_by_user_id, 'artifact.content_access_ended', 'page', NEW.page_id,
         json_object('agent_id', NEW.agent_id, 'granted_by_user_id', NEW.granted_by_user_id, 'reason', NEW.end_reason), NEW.ended_at
  FROM workspaces w WHERE w.id = NEW.workspace_id;
END;

CREATE TRIGGER artifact_content_consent_page_owner AFTER UPDATE OF workspace_id, owner_user_id, owner_crew_id ON pages
WHEN OLD.workspace_id IS NOT NEW.workspace_id OR OLD.owner_user_id IS NOT NEW.owner_user_id OR OLD.owner_crew_id IS NOT NEW.owner_crew_id
BEGIN
 UPDATE artifact_content_consents SET ended_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), end_reason = 'owner_changed'
  WHERE page_id = NEW.id AND ended_at IS NULL;
END;

CREATE TRIGGER artifact_content_consent_member_delete AFTER DELETE ON workspace_members
BEGIN
 UPDATE artifact_content_consents SET ended_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), end_reason = 'owner_left'
  WHERE workspace_id = OLD.workspace_id AND granted_by_user_id = OLD.user_id AND ended_at IS NULL;
END;

-- A restricted membership anywhere stops a person's own access to artifacts
-- everywhere (liveContentHumanRole), so it ends all their permissions.
CREATE TRIGGER artifact_content_consent_member_update AFTER UPDATE OF workspace_id, user_id, access_mode ON workspace_members
WHEN OLD.workspace_id IS NOT NEW.workspace_id OR OLD.user_id IS NOT NEW.user_id OR NEW.access_mode = 'restricted'
BEGIN
 UPDATE artifact_content_consents SET ended_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), end_reason = 'owner_left'
  WHERE granted_by_user_id = OLD.user_id AND ended_at IS NULL AND (NEW.access_mode = 'restricted' OR workspace_id = OLD.workspace_id);
END;

CREATE TRIGGER artifact_content_consent_user_suspended AFTER UPDATE OF suspended_at ON users
WHEN NEW.suspended_at IS NOT NULL
BEGIN
 UPDATE artifact_content_consents SET ended_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), end_reason = 'owner_left'
  WHERE granted_by_user_id = NEW.id AND ended_at IS NULL;
END;

-- The workspace's policy names crews, so in another crew it is another agent.
CREATE TRIGGER artifact_content_consent_agent_removed AFTER UPDATE OF deleted_at, workspace_id, crew_id ON agents
WHEN NEW.deleted_at IS NOT NULL OR OLD.workspace_id IS NOT NEW.workspace_id OR OLD.crew_id IS NOT NEW.crew_id
BEGIN
 UPDATE artifact_content_consents SET ended_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
  end_reason = CASE WHEN NEW.deleted_at IS NOT NULL THEN 'agent_removed' ELSE 'agent_moved' END
  WHERE agent_id = NEW.id AND ended_at IS NULL;
END;

-- Every message a person writes in their own private chat now records its
-- sender with the run, so an agent can add content only for that person. A
-- run used to get such a record only when the person approved something for it,
-- and the approval had its own hour. approval_expires_at keeps that hour:
--   NULL  recorded for the run's own purpose, valid until expires_at
--   ''    a sender's record that nothing was approved with yet
--   time  the end of the hour that the person's first approval started
-- Adding content always ends at expires_at, whatever was approved.
ALTER TABLE artifact_run_principals ADD COLUMN approval_expires_at TEXT;
