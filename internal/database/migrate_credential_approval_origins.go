package database

const credentialApprovalOriginsVersion = 20261227193000

// Who may not approve a credential request, recorded when it is made.
//
// trigger_authors names who set up a schedule, a webhook or an automation and
// who last changed it. The copy in run_trigger_authors is taken in the same
// statement that accepts the work, so a later change of the trigger says
// nothing about a run that was already accepted. An unknown person is NULL and
// is never guessed: of what existed before this migration only the recorded
// creator is taken over, and the editor is unknown until somebody saves it again.
//
// credential_request_origins is what was proven about a request when it was
// made. A request without a row, and one whose person was erased since, can
// only be rejected.
const migrationCredentialApprovalOrigins = `
CREATE TABLE trigger_authors (
    kind            TEXT NOT NULL CHECK (kind IN ('agent_schedule','agent_webhook','routine_schedule','routine_webhook','routine_once','automation')),
    trigger_id      TEXT NOT NULL,
    workspace_id    TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    founder_user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    editor_user_id  TEXT REFERENCES users(id) ON DELETE SET NULL,
    updated_at      TEXT NOT NULL,
    PRIMARY KEY (kind, trigger_id)
);
CREATE INDEX idx_trigger_authors_workspace ON trigger_authors(workspace_id);
INSERT INTO trigger_authors (kind, trigger_id, workspace_id, founder_user_id, updated_at)
 SELECT 'agent_schedule', a.id, a.workspace_id, u.id, strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM agents a JOIN users u ON u.id = a.schedule_set_by_user_id
 UNION ALL SELECT 'agent_webhook', a.id, a.workspace_id, u.id, strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM agents a JOIN users u ON u.id = a.webhook_secret_set_by_user_id
 UNION ALL SELECT 'routine_schedule', s.id, s.workspace_id, u.id, strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM pipeline_schedules s JOIN users u ON u.id = s.creator_user_id
 UNION ALL SELECT 'automation', m.id, m.workspace_id, u.id, strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM automations m JOIN users u ON u.id = m.created_by;

CREATE TABLE run_trigger_authors (
    run_kind        TEXT NOT NULL CHECK (run_kind IN ('work','pending','routine')),
    run_ref         TEXT NOT NULL,
    workspace_id    TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL,
    trigger_id      TEXT NOT NULL,
    founder_user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    editor_user_id  TEXT REFERENCES users(id) ON DELETE SET NULL,
    PRIMARY KEY (run_kind, run_ref)
);
CREATE INDEX idx_run_trigger_authors_workspace ON run_trigger_authors(workspace_id);

CREATE TRIGGER trg_work_trigger_authors AFTER INSERT ON work_items
 WHEN NEW.domain_kind = 'agent_run' AND NEW.source IN ('schedule','webhook') AND NEW.replay_of IS NULL BEGIN
  INSERT INTO run_trigger_authors (run_kind, run_ref, workspace_id, kind, trigger_id, founder_user_id, editor_user_id)
  SELECT 'work', NEW.id, NEW.workspace_id, kind, trigger_id, founder_user_id, editor_user_id FROM trigger_authors
   WHERE kind = CASE NEW.source WHEN 'schedule' THEN 'agent_schedule' ELSE 'agent_webhook' END
     AND trigger_id = NEW.agent_id AND workspace_id = NEW.workspace_id;
 END;
CREATE TRIGGER trg_work_trigger_authors_gone AFTER DELETE ON work_items BEGIN
  DELETE FROM run_trigger_authors WHERE run_kind = 'work' AND run_ref = OLD.id;
 END;

CREATE TRIGGER trg_pending_trigger_authors AFTER INSERT ON pending_runs
 WHEN NEW.triggered_by_id IS NOT NULL BEGIN
  INSERT INTO run_trigger_authors (run_kind, run_ref, workspace_id, kind, trigger_id, founder_user_id, editor_user_id)
  SELECT 'pending', NEW.id, NEW.workspace_id, kind, trigger_id, founder_user_id, editor_user_id FROM trigger_authors
   WHERE trigger_id = NEW.triggered_by_id AND workspace_id = NEW.workspace_id
     AND ((NEW.triggered_via = 'webhook' AND kind = 'routine_webhook') OR (NEW.triggered_via = 'automation' AND kind = 'automation')
       OR (NEW.triggered_via = 'schedule' AND kind IN ('routine_schedule','routine_once')));
 END;
-- A later delivery that joins a waiting start brings its own inputs, so the
-- authors follow the inputs.
CREATE TRIGGER trg_pending_trigger_authors_joined AFTER UPDATE OF inputs_json ON pending_runs BEGIN
  DELETE FROM run_trigger_authors WHERE run_kind = 'pending' AND run_ref = NEW.id;
  INSERT INTO run_trigger_authors (run_kind, run_ref, workspace_id, kind, trigger_id, founder_user_id, editor_user_id)
  SELECT 'pending', NEW.id, NEW.workspace_id, kind, trigger_id, founder_user_id, editor_user_id FROM trigger_authors
   WHERE trigger_id = NEW.triggered_by_id AND workspace_id = NEW.workspace_id
     AND ((NEW.triggered_via = 'webhook' AND kind = 'routine_webhook') OR (NEW.triggered_via = 'automation' AND kind = 'automation')
       OR (NEW.triggered_via = 'schedule' AND kind IN ('routine_schedule','routine_once')));
 END;
CREATE TRIGGER trg_pending_trigger_authors_gone AFTER DELETE ON pending_runs BEGIN
  DELETE FROM run_trigger_authors WHERE run_kind = 'pending' AND run_ref = OLD.id;
 END;

CREATE TRIGGER trg_routine_trigger_authors AFTER INSERT ON pipeline_runs
 WHEN NEW.triggered_by_id IS NOT NULL AND COALESCE(NEW.replay_of,'') = '' BEGIN
  INSERT INTO run_trigger_authors (run_kind, run_ref, workspace_id, kind, trigger_id, founder_user_id, editor_user_id)
  SELECT 'routine', NEW.id, NEW.workspace_id, kind, trigger_id, founder_user_id, editor_user_id FROM trigger_authors
   WHERE trigger_id = NEW.triggered_by_id AND workspace_id = NEW.workspace_id
     AND ((NEW.triggered_via = 'webhook' AND kind = 'routine_webhook') OR (NEW.triggered_via = 'automation' AND kind = 'automation')
       OR (NEW.triggered_via = 'schedule' AND kind IN ('routine_schedule','routine_once')));
 END;
CREATE TRIGGER trg_routine_trigger_authors_gone AFTER DELETE ON pipeline_runs BEGIN
  DELETE FROM run_trigger_authors WHERE run_kind = 'routine' AND run_ref = OLD.id;
 END;

CREATE TABLE credential_request_origins (
    source            TEXT NOT NULL CHECK (source IN ('escalation','keeper')),
    request_id        TEXT NOT NULL,
    workspace_id      TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    agent_id          TEXT NOT NULL,
    requester_state   TEXT NOT NULL CHECK (requester_state IN ('person','none')),
    requester_user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    responsible_known INTEGER NOT NULL CHECK (responsible_known IN (0,1)),
    created_at        TEXT NOT NULL,
    PRIMARY KEY (source, request_id),
    CHECK (requester_state = 'person' OR requester_user_id IS NULL)
);
CREATE INDEX idx_credential_request_origins_workspace ON credential_request_origins(workspace_id);
CREATE TABLE credential_request_exclusions (
    source       TEXT NOT NULL,
    request_id   TEXT NOT NULL,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    reason       TEXT NOT NULL CHECK (reason IN ('requester','owner','responsible','trigger_founder','trigger_editor')),
    PRIMARY KEY (source, request_id, user_id, reason),
    FOREIGN KEY (source, request_id) REFERENCES credential_request_origins(source, request_id) ON DELETE CASCADE
);
CREATE INDEX idx_credential_request_exclusions_user ON credential_request_exclusions(user_id);
CREATE INDEX idx_credential_request_exclusions_workspace ON credential_request_exclusions(workspace_id);
CREATE TRIGGER trg_escalation_origin_gone AFTER DELETE ON escalations BEGIN
  DELETE FROM credential_request_origins WHERE source = 'escalation' AND request_id = OLD.id;
 END;
CREATE TRIGGER trg_keeper_origin_gone AFTER DELETE ON keeper_requests BEGIN
  DELETE FROM credential_request_origins WHERE source = 'keeper' AND request_id = OLD.id;
 END;

-- The person who answers for an agent nobody is recorded as having created.
-- It gives no right to the agent: it only says who may not approve for it.
-- Ended rows stay, because whoever changed it may not approve what waited.
CREATE TABLE agent_approval_owners (
    id               TEXT PRIMARY KEY,
    workspace_id     TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    agent_id         TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    user_id          TEXT REFERENCES users(id) ON DELETE SET NULL,
    set_by_user_id   TEXT REFERENCES users(id) ON DELETE SET NULL,
    set_at           TEXT NOT NULL,
    ended_by_user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    ended_at         TEXT
);
CREATE UNIQUE INDEX idx_agent_approval_owners_current ON agent_approval_owners(agent_id) WHERE ended_at IS NULL;
CREATE INDEX idx_agent_approval_owners_workspace ON agent_approval_owners(workspace_id);
`
