-- Craft agent tools (internal/craftagent, craft-native KONTRAKT).
--
-- One workspace flag per Craft application turns its agent tools on. Off for
-- every workspace until an administrator turns it on (instance default or a
-- per-workspace override: "crewship feature-flag ..."). GridCraft keeps its
-- pilots as well.
INSERT OR IGNORE INTO feature_flags (id, key, description, enabled, percentage) VALUES
 ('ff_craft_agent_tools_gridcraft', 'craft_agent_tools_gridcraft', 'Agents use GridCraft''s native tools on a chat Sheet (craft_tools, craft_call).', 0, 100),
 ('ff_craft_agent_tools_wordcraft', 'craft_agent_tools_wordcraft', 'Agents use WordCraft''s native tools on a chat Word document.', 0, 100),
 ('ff_craft_agent_tools_cadcraft', 'craft_agent_tools_cadcraft', 'Agents use CadCraft''s native tools on a chat drawing.', 0, 100),
 ('ff_craft_agent_tools_figcraft', 'craft_agent_tools_figcraft', 'Agents use FigCraft''s native tools on a chat design.', 0, 100),
 ('ff_craft_agent_tools_pdfcraft', 'craft_agent_tools_pdfcraft', 'Agents use PdfCraft''s native tools on a chat PDF.', 0, 100);

-- The idempotency ledger of agent writes through craftagent: one row per
-- (document, run, request_id). A row is 'pending' while its call runs (until
-- claim_until, unix seconds) and becomes 'done' in the same transaction that
-- saves the agent's version, so a request id never applies twice, across a
-- restart too. outcome is the answer replayed for a repeated request id: tool,
-- versions and change list, never document content. Rows older than the
-- retention (internal/api/craft_agent_ledger.go) are deleted as new ones come.
CREATE TABLE IF NOT EXISTS craft_agent_requests (
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    run_id        TEXT NOT NULL CHECK (length(run_id) BETWEEN 1 AND 128),
    request_id    TEXT NOT NULL CHECK (length(request_id) BETWEEN 1 AND 128),
    agent_id      TEXT NOT NULL,
    tool          TEXT NOT NULL CHECK (length(tool) BETWEEN 1 AND 64),
    call_sha256   TEXT NOT NULL CHECK (length(call_sha256) = 64),
    state         TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'done')),
    claim_until   INTEGER NOT NULL,
    base_version  INTEGER,
    version       INTEGER,
    undo_of       INTEGER,
    outcome       TEXT CHECK (outcome IS NULL OR (json_valid(outcome) AND length(CAST(outcome AS BLOB)) <= 65536)),
    created_at    INTEGER NOT NULL DEFAULT (unixepoch()),
    PRIMARY KEY (workspace_id, page_id, run_id, request_id)
);
CREATE INDEX IF NOT EXISTS idx_craft_agent_requests_version ON craft_agent_requests(workspace_id, page_id, agent_id, version) WHERE state = 'done' AND version IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_craft_agent_requests_created ON craft_agent_requests(created_at);

-- The person's answers to agent writes that change a document's original
-- content (a policy tool with "confirm"). One row per question: exactly one
-- call (tool, call_sha256 of params and base version) on one document, for one
-- run and the person whose message started it. pending -> confirmed|declined
-- by that person in the chat, confirmed -> used once by the agent's repeated
-- call; expires_at (unix seconds) bounds both. Expired rows are deleted after a
-- day as new questions come. summary is shown to the person; never content.
CREATE TABLE IF NOT EXISTS craft_agent_confirmations (
    id            TEXT NOT NULL PRIMARY KEY CHECK (length(id) BETWEEN 8 AND 64),
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    chat_id       TEXT NOT NULL,
    run_id        TEXT NOT NULL,
    user_id       TEXT NOT NULL,
    agent_id      TEXT NOT NULL,
    app           TEXT NOT NULL,
    tool          TEXT NOT NULL CHECK (length(tool) BETWEEN 1 AND 64),
    call_sha256   TEXT NOT NULL CHECK (length(call_sha256) = 64),
    base_version  INTEGER NOT NULL,
    summary       TEXT NOT NULL CHECK (length(summary) BETWEEN 1 AND 500),
    state         TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'confirmed', 'declined', 'used')),
    expires_at    INTEGER NOT NULL,
    created_at    INTEGER NOT NULL DEFAULT (unixepoch()),
    decided_at    INTEGER
);
CREATE INDEX IF NOT EXISTS idx_craft_agent_confirmations_chat ON craft_agent_confirmations(chat_id, workspace_id);
CREATE INDEX IF NOT EXISTS idx_craft_agent_confirmations_expires ON craft_agent_confirmations(expires_at);
