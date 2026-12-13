-- Mission Resume used to commit a transient RESUMING status before resetting
-- the tasks in a second transaction. A restart between the two left the
-- mission in RESUMING, which no route accepts, so it could not be resumed,
-- restarted or cancelled. Resume now does the whole change in one
-- transaction and never writes RESUMING. Put any mission still stuck there
-- back to FAILED so it can be resumed again. Running this twice is harmless.
UPDATE missions
SET status = 'FAILED', updated_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
WHERE status = 'RESUMING';
