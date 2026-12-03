-- A local sample can be published or retired after a Harbor decision.
-- Its approval ID is reserved before requesting review, making retries safe.
CREATE TABLE demo_release_samples (
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    scenario TEXT NOT NULL CHECK (scenario IN ('destructive_op','cost_threshold','target_environment','custom')),
    version INTEGER NOT NULL,
    approval_id TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL DEFAULT 'draft' CHECK (state IN ('draft','published','retired','rejected')),
    PRIMARY KEY(workspace_id, scenario, version)
);
CREATE TRIGGER decide_demo_release_sample AFTER UPDATE OF status ON approvals_queue
WHEN OLD.status='pending' AND NEW.status IN ('approved','denied')
BEGIN
    UPDATE demo_release_samples
       SET state=CASE WHEN NEW.status='denied' THEN 'rejected'
                      WHEN scenario='destructive_op' THEN 'retired' ELSE 'published' END
     WHERE approval_id=NEW.id AND workspace_id=NEW.workspace_id AND scenario=NEW.kind AND state='draft';
END;
