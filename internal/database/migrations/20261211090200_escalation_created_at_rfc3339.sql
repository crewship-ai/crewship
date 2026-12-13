-- Auto-escalations from the confidence gate stored created_at as SQLite's
-- datetime('now') ('YYYY-MM-DD HH:MM:SS', UTC, no zone) while every other
-- escalation stores RFC 3339 ('YYYY-MM-DDTHH:MM:SSZ'). The column is compared
-- and sorted as text, so ' ' < 'T' at position 10 dropped these rows from the
-- standup window on its first day and sorted them below same-day escalations.
--
-- Rewrite the space form to the same instant in RFC 3339. The GLOB matches only
-- the exact datetime('now') shape, so a second run changes nothing.
UPDATE escalations
   SET created_at = replace(created_at, ' ', 'T') || 'Z'
 WHERE created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9]';
