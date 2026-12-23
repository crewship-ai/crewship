-- When an agent first read, in this chat, what clients of an App wrote. The
-- text stays in the conversation, so from then on whatever an agent writes in
-- the chat into an App that clients can open waits for the App's owner.
-- Nothing takes it back; it leaves with the chat.
ALTER TABLE chats ADD COLUMN client_text_read_at TEXT;
