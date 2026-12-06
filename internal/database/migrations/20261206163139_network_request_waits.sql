ALTER TABLE crew_network_request_runs ADD COLUMN wait_authority TEXT;
ALTER TABLE crew_network_request_runs ADD COLUMN queued_message_id TEXT;
CREATE INDEX crew_network_waiting_runs ON crew_network_request_runs(run_id)
WHERE wait_authority IS NOT NULL AND queued_message_id IS NULL;
