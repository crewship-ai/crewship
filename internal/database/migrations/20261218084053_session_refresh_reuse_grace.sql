-- Refresh-token reuse grace (session refresh race between tabs).
--
-- Two tabs (or a page replaced mid-refresh) share one refresh cookie. When
-- both present it at the same moment, the first rotates the chain and the
-- second carries the token just rotated away, which the reuse detection read
-- as theft and answered by revoking the whole session. These columns let the
-- refresh endpoint recognise that one benign case without weakening the
-- detection (internal/auth/sessions/store.go RotateRefreshJtiGrace):
--
--   previous_refresh_jti   the jti the last rotation consumed. Only this
--                          token, never an older one, can be in grace.
--   refresh_rotated_at_ms  when that rotation committed, Unix milliseconds.
--                          The grace window is measured from it.
--   refresh_rotated_client SHA-256 of the rotating request's user agent and
--                          address. A reuse from another client is theft.
--   refresh_grace_uses     how many reuses the current rotation has
--                          answered. Reset by every rotation, capped, and
--                          kept as the durable record of the grace path.
--
-- No data is rewritten: existing rows start with NULL / 0 and simply have no
-- grace until their next rotation. user_sessions never travels in a
-- workspace bundle, so there is nothing to replay on restore.
ALTER TABLE user_sessions ADD COLUMN previous_refresh_jti TEXT;
ALTER TABLE user_sessions ADD COLUMN refresh_rotated_at_ms INTEGER;
ALTER TABLE user_sessions ADD COLUMN refresh_rotated_client TEXT;
ALTER TABLE user_sessions ADD COLUMN refresh_grace_uses INTEGER NOT NULL DEFAULT 0;
