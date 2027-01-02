-- Chat v5 N4: a private channel is seen and read only by its members.
-- Existing rows stay public; groups and direct rooms are member-only by kind.
ALTER TABLE workspace_conversations ADD COLUMN visibility TEXT NOT NULL DEFAULT 'public' CHECK (visibility IN ('public', 'private'));
