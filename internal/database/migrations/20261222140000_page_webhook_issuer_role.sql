-- Whether a page webhook may rest on its issuer's workspace role.
--
-- A workspace ADMIN or OWNER reads other people's pages and does not write
-- them, so a webhook now needs what its issuer needs to push the panel by hand:
-- to own the page, or a produce grant. Webhooks issued before this rule keep
-- the role arm, so that a customer's senders do not stop with the update.
--
-- The default marks every row that exists now, and every row a restore brings
-- from an older bundle; the server writes 0 for each webhook it issues.
ALTER TABLE page_webhooks ADD COLUMN issuer_role_counts INTEGER NOT NULL DEFAULT 1 CHECK (issuer_role_counts IN (0, 1));
