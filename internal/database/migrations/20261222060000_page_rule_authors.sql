-- Who set each panel rule that acts outside its page: `refresh:` (runs a
-- routine), `wake:` and `on_failure:` (create an issue in a crew), and
-- `public: true` (shows the panel on public links).
--
-- One row per rule of the page's current spec, written with the save.
-- fingerprint identifies the rule's content, so a changed rule is a new row
-- with a new author, and an unrelated edit keeps the old one. set_by_user_id
-- is the person who set the rule. set_by_agent_id is only for a rule an agent
-- saved before this table existed: it acts while the agent is in the crew that
-- owns the page. target_crew_id is the crew the rule named when it was set, NULL
-- for a refresh: the spec has only its slug, which another crew can get. Both authors NULL
-- means nobody with the right has approved the rule, as for every rule an agent
-- or a routine saves. A rule with no row predates this table: its author is read from
-- page_versions until the next save.
--
-- Additive. An older binary refuses to open a database with this migration.
CREATE TABLE IF NOT EXISTS page_rule_authors (
    page_id         TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    panel_id        TEXT NOT NULL,
    kind            TEXT NOT NULL CHECK (kind IN ('refresh', 'wake', 'on_failure', 'public')),
    fingerprint     TEXT NOT NULL,
    set_by_user_id  TEXT REFERENCES users(id) ON DELETE SET NULL,
    set_by_agent_id TEXT REFERENCES agents(id) ON DELETE SET NULL,
    target_crew_id  TEXT REFERENCES crews(id) ON DELETE SET NULL,
    set_at          TEXT NOT NULL,
    PRIMARY KEY (page_id, panel_id, kind, fingerprint),
    CHECK (set_by_user_id IS NULL OR set_by_agent_id IS NULL)
);
CREATE INDEX IF NOT EXISTS idx_page_rule_authors_user ON page_rule_authors(set_by_user_id);
CREATE INDEX IF NOT EXISTS idx_page_rule_authors_agent ON page_rule_authors(set_by_agent_id);
CREATE INDEX IF NOT EXISTS idx_page_rule_authors_target_crew ON page_rule_authors(target_crew_id);
