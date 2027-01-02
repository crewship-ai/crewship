-- The endpoint is observed by the server; a UI surface is supplied by its client.
ALTER TABLE crew_network_requests RENAME COLUMN approved_source TO client_reported_surface;
ALTER TABLE crew_network_requests ADD COLUMN approved_source TEXT;
UPDATE crew_network_requests SET approved_source = CASE client_reported_surface
    WHEN 'inbox' THEN 'request_approval' WHEN 'chat' THEN 'request_approval' ELSE 'crew_settings' END
WHERE approved_by IS NOT NULL;
ALTER TABLE crew_network_request_runs ADD COLUMN wait_closed_reason TEXT;
CREATE INDEX crew_network_wait_message ON crew_network_request_runs(queued_message_id)
WHERE queued_message_id IS NOT NULL;
