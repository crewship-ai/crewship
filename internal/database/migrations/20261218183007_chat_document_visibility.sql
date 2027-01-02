-- Keep catalog visibility on the page even when chat deletion or retention
-- cascades through the attachment binding. Sharing never grants page access.
ALTER TABLE pages ADD COLUMN chat_document_hidden INTEGER NOT NULL DEFAULT 0 CHECK(chat_document_hidden IN (0,1));

UPDATE pages SET chat_document_hidden=1
 WHERE id IN (SELECT page_id FROM chat_attachment_documents WHERE shared_at IS NULL);

CREATE TRIGGER chat_document_hide AFTER INSERT ON chat_attachment_documents
WHEN NEW.shared_at IS NULL
BEGIN
    UPDATE pages SET chat_document_hidden=1 WHERE id=NEW.page_id AND workspace_id=NEW.workspace_id;
END;

CREATE TRIGGER chat_document_share AFTER UPDATE OF shared_at ON chat_attachment_documents
WHEN OLD.shared_at IS NULL AND NEW.shared_at IS NOT NULL AND NEW.state='ready'
BEGIN
    UPDATE pages SET chat_document_hidden=0 WHERE id=NEW.page_id AND workspace_id=NEW.workspace_id;
END;
