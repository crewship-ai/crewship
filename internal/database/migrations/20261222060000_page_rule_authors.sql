-- Who set each panel rule that acts outside its page: `refresh:` (runs a
-- routine), `wake:` and `on_failure:` (create an issue in a crew), and
-- `public: true` (shows the panel on public links).
--
-- One row per rule of the page's current spec, written with the save.
-- fingerprint identifies the rule's content, so a changed rule is a new row
-- with a new author, and an unrelated edit keeps the old one. set_by_user_id
-- is the person who set the rule; set_by_crew_id is the crew whose agent set
-- it without a person. Both NULL means nobody with the right has approved the
-- rule. A rule with no row predates this table: its author is read from
-- page_versions until the next save.
--
-- Additive: an older binary ignores the table.
CREATE TABLE IF NOT EXISTS page_rule_authors (
    page_id        TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    panel_id       TEXT NOT NULL,
    kind           TEXT NOT NULL CHECK (kind IN ('refresh', 'wake', 'on_failure', 'public')),
    fingerprint    TEXT NOT NULL,
    set_by_user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    set_by_crew_id TEXT REFERENCES crews(id) ON DELETE SET NULL,
    set_at         TEXT NOT NULL,
    PRIMARY KEY (page_id, panel_id, kind, fingerprint),
    CHECK (set_by_user_id IS NULL OR set_by_crew_id IS NULL)
);
CREATE INDEX IF NOT EXISTS idx_page_rule_authors_user ON page_rule_authors(set_by_user_id);
CREATE INDEX IF NOT EXISTS idx_page_rule_authors_crew ON page_rule_authors(set_by_crew_id);
