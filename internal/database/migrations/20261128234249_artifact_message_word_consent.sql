-- Consent for either native Craft application names its exact current revision.
DROP TRIGGER artifact_message_refs_consent_is_the_head;

CREATE TRIGGER artifact_message_refs_consent_is_the_head BEFORE INSERT ON artifact_message_refs
WHEN NEW.consent_version IS NOT NULL AND NOT EXISTS(
 SELECT 1 FROM artifact_version_heads h
 WHERE h.workspace_id=NEW.workspace_id AND h.page_id=NEW.page_id
 AND h.content_type IN ('gridcraft','wordcraft') AND h.latest_version=NEW.consent_version)
BEGIN SELECT RAISE(ABORT,'artifact message consent must name the latest revision of a native Craft document'); END;
