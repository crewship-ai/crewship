-- The Craft document a person's chat message is about without "Allow agent
-- edits": the one open beside the chat when it was sent (open_document,
-- verified by the chat bridge) or, with no editor open, the chat file the
-- message names (named). It lets that message's run read the document
-- through the Craft agent tools; it never lets the run change it (that is
-- artifact_message_refs, the person's consent). A later message of the
-- person that had the document open without consent also ends a consent
-- carried to messages that only name the file (craft-native KONTRAKT 6b).
CREATE TABLE IF NOT EXISTS craft_agent_message_documents (
    message_id    TEXT NOT NULL CHECK (length(message_id) BETWEEN 1 AND 128),
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    chat_id       TEXT NOT NULL,
    human_user_id TEXT NOT NULL,
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    source        TEXT NOT NULL CHECK (source IN ('open_document', 'named')),
    version       INTEGER,
    created_at    TEXT NOT NULL,
    PRIMARY KEY (message_id, workspace_id)
);
CREATE INDEX IF NOT EXISTS craft_agent_message_documents_chat ON craft_agent_message_documents(workspace_id, chat_id, page_id, created_at);

-- "Allow agent edits" is offered for every native Craft document, not only a
-- Sheet (KONTRAKT 6a): the consent revision may name the latest revision of
-- any native Craft document. Same rule otherwise.
DROP TRIGGER IF EXISTS artifact_message_refs_consent_is_the_head;
CREATE TRIGGER IF NOT EXISTS artifact_message_refs_consent_is_the_head BEFORE INSERT ON artifact_message_refs
WHEN NEW.consent_version IS NOT NULL AND NOT EXISTS(
 SELECT 1 FROM artifact_version_heads h
 WHERE h.workspace_id=NEW.workspace_id AND h.page_id=NEW.page_id AND h.content_type GLOB '[a-z]*craft' AND h.latest_version=NEW.consent_version)
BEGIN SELECT RAISE(ABORT,'artifact message consent must name the latest revision of a native Craft document'); END;
