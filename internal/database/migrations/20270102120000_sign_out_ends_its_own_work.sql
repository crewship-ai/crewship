-- Signing out one device, or revoking one token, ends only what was started with
-- it: every check looks that sign-in or token up. It no longer moves the
-- person's counter, which ended the work started everywhere else. It still
-- moves the counter of their workspaces, so that everything open is checked
-- again. Giving a sign-in back, deleting it and any other change to it move the
-- person's counter as before.
DROP TRIGGER mooring_epoch_user_sessions_update_old;
CREATE TRIGGER mooring_epoch_user_sessions_update_old BEFORE UPDATE OF id,user_id,created_at,expires_at,revoked_at ON user_sessions
WHEN OLD.id IS NOT NEW.id OR OLD.user_id IS NOT NEW.user_id OR OLD.created_at IS NOT NEW.created_at OR OLD.expires_at IS NOT NEW.expires_at OR (OLD.revoked_at IS NOT NEW.revoked_at AND NEW.revoked_at IS NULL)
BEGIN
 UPDATE users SET authority_revision=authority_revision+1 WHERE id=OLD.user_id;
END;
CREATE TRIGGER mooring_epoch_user_sessions_revoked BEFORE UPDATE OF revoked_at ON user_sessions
WHEN OLD.revoked_at IS NOT NEW.revoked_at AND NEW.revoked_at IS NOT NULL AND OLD.id IS NEW.id AND OLD.user_id IS NEW.user_id AND OLD.created_at IS NEW.created_at AND OLD.expires_at IS NEW.expires_at
BEGIN
 UPDATE workspaces SET authority_revision=authority_revision+1
 WHERE id IN (SELECT workspace_id FROM workspace_members WHERE user_id=OLD.user_id);
END;
DROP TRIGGER mooring_epoch_cli_tokens_update_old;
CREATE TRIGGER mooring_epoch_cli_tokens_update_old BEFORE UPDATE OF id,user_id,created_at,token_hash,tier,expires_at,scopes,revoked_at ON cli_tokens
WHEN OLD.id IS NOT NEW.id OR OLD.user_id IS NOT NEW.user_id OR OLD.created_at IS NOT NEW.created_at OR OLD.token_hash IS NOT NEW.token_hash OR OLD.tier IS NOT NEW.tier OR OLD.expires_at IS NOT NEW.expires_at OR OLD.scopes IS NOT NEW.scopes OR (OLD.revoked_at IS NOT NEW.revoked_at AND NEW.revoked_at IS NULL)
BEGIN
 UPDATE users SET authority_revision=authority_revision+1 WHERE id=OLD.user_id;
END;
CREATE TRIGGER mooring_epoch_cli_tokens_revoked BEFORE UPDATE OF revoked_at ON cli_tokens
WHEN OLD.revoked_at IS NOT NEW.revoked_at AND NEW.revoked_at IS NOT NULL AND OLD.id IS NEW.id AND OLD.user_id IS NEW.user_id AND OLD.created_at IS NEW.created_at AND OLD.token_hash IS NEW.token_hash AND OLD.tier IS NEW.tier AND OLD.expires_at IS NEW.expires_at AND OLD.scopes IS NEW.scopes
BEGIN
 UPDATE workspaces SET authority_revision=authority_revision+1
 WHERE id IN (SELECT workspace_id FROM workspace_members WHERE user_id=OLD.user_id);
END;
