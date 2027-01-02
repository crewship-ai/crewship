-- Work an agent hands over with start_issue is a delegation. Its round keeps
-- where it stands in the tree, so the depth and fan-out caps of a direct
-- delegation also hold when the hand-over goes through an issue. Depth 0 is a
-- round that a person or a plan started.
ALTER TABLE issue_executions ADD COLUMN delegation_depth INTEGER NOT NULL DEFAULT 0 CHECK (delegation_depth >= 0);
ALTER TABLE issue_executions ADD COLUMN delegated_by_agent_id TEXT NOT NULL DEFAULT '';
ALTER TABLE issue_executions ADD COLUMN delegated_chat_id TEXT NOT NULL DEFAULT '';
ALTER TABLE issue_executions ADD COLUMN delegated_parent_id TEXT NOT NULL DEFAULT '';
CREATE INDEX issue_execution_delegated_parent ON issue_executions(delegated_parent_id) WHERE delegated_parent_id <> '';
CREATE INDEX issue_execution_delegated_root ON issue_executions(delegated_by_agent_id, delegated_chat_id, stage) WHERE delegated_by_agent_id <> '';
