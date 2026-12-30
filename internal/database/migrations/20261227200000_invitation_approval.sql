-- An invitation is accepted with the code that was mailed to the invited
-- address, or, where no mail is sent, after an instance administrator has
-- checked the person. The approval belongs to this row: its workspace, address
-- and role never change.
ALTER TABLE workspace_invitations ADD COLUMN approved_at TEXT;
ALTER TABLE workspace_invitations ADD COLUMN approved_by TEXT;

-- Until now the people who run a workspace were handed these links and codes.
-- A setup link chooses the password of an account that may belong to other
-- workspaces too, so none of the unused ones may survive the upgrade. An
-- instance administrator issues new links; invitations are sent again.
DELETE FROM verification_tokens WHERE purpose = 'account_setup';
UPDATE workspace_invitations SET token = CASE WHEN token LIKE 'revoked:%' THEN token ELSE 'revoked:upgrade:' || id END, expires_at='1970-01-01T00:00:00Z'
WHERE accepted_at IS NULL;
