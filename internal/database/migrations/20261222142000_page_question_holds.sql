-- Questions about a page whose chat message is gone.
--
-- While an agent answers a question about a page, and while work handed on from
-- the answer runs, the page is not written. craft_agent_message_documents says
-- which message asked, and its row goes with the message and the chat. The run
-- does not, so what the rule needs is kept here when the message is deleted:
-- ids only, no text and no person. A message that also attached the page to be
-- worked on is not such a question and leaves nothing.
--
-- No foreign key to the message or the chat, which is the point. Rows go with
-- their page.
CREATE TABLE IF NOT EXISTS page_question_holds (
    message_id   TEXT NOT NULL,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    chat_id      TEXT NOT NULL,
    page_id      TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    source       TEXT NOT NULL,
    PRIMARY KEY (message_id, workspace_id)
);
CREATE INDEX IF NOT EXISTS page_question_holds_page ON page_question_holds(page_id);
CREATE INDEX IF NOT EXISTS page_question_holds_workspace ON page_question_holds(workspace_id);

CREATE TRIGGER IF NOT EXISTS page_question_holds_message BEFORE DELETE ON conversation_messages
BEGIN
    INSERT INTO page_question_holds(message_id, workspace_id, chat_id, page_id, source)
    SELECT d.message_id, d.workspace_id, d.chat_id, d.page_id, d.source
      FROM craft_agent_message_documents d
      JOIN workspaces w ON w.id = d.workspace_id
      JOIN pages p ON p.id = d.page_id
     WHERE d.message_id = OLD.id AND d.source = 'open_document'
       AND NOT EXISTS (SELECT 1 FROM artifact_message_refs r WHERE r.message_id = d.message_id AND r.workspace_id = d.workspace_id AND r.page_id = d.page_id)
    ON CONFLICT(message_id, workspace_id) DO NOTHING;
END;
CREATE TRIGGER IF NOT EXISTS page_question_holds_chat BEFORE DELETE ON chats
BEGIN
    INSERT INTO page_question_holds(message_id, workspace_id, chat_id, page_id, source)
    SELECT d.message_id, d.workspace_id, d.chat_id, d.page_id, d.source
      FROM craft_agent_message_documents d
      JOIN workspaces w ON w.id = d.workspace_id
      JOIN pages p ON p.id = d.page_id
     WHERE d.chat_id = OLD.id AND d.source = 'open_document'
       AND NOT EXISTS (SELECT 1 FROM artifact_message_refs r WHERE r.message_id = d.message_id AND r.workspace_id = d.workspace_id AND r.page_id = d.page_id)
    ON CONFLICT(message_id, workspace_id) DO NOTHING;
END;
