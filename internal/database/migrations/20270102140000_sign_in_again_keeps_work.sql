-- Signing in again in the same browser ends its previous session. replaced_by
-- names the session of the same person that took its place, so that agents
-- started from the previous one can go on until the new one is signed out.
ALTER TABLE user_sessions ADD COLUMN replaced_by TEXT;
