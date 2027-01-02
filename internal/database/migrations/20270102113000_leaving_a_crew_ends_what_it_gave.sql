-- Leaving a crew, also because it is deleted, ended everything the person had
-- open and everything they had shared, in the whole workspace. It now ends only
-- the documents on which the crew gave something at that moment: to the person,
-- and to those the person shared a document of that crew with, because an
-- issuer's standing there can come from the membership. The (Page, recipient)
-- pair moves, so returning at once does not revive what was open before.
-- Joining a crew ends nothing, also when it is the other half of a move.
DROP TRIGGER mooring_relevant_crew_member_delete;
DROP TRIGGER mooring_relevant_crew_member_old;
DROP TRIGGER mooring_relevant_crew_member_new;

-- BEFORE: the crew's own grants still name the person. The workspace comes from
-- the Page, not from the crew, whose row may already be gone in a cascade.
CREATE TRIGGER mooring_relevant_crew_member_delete BEFORE DELETE ON crew_members
BEGIN
 UPDATE mooring_page_grant_generations SET revision=revision+1
  WHERE (workspace_id,page_id,principal_kind,principal_id) IN (
   SELECT p.workspace_id,p.id,'user',OLD.user_id FROM pages p WHERE p.id IN (
    SELECT id FROM pages WHERE owner_crew_id=OLD.crew_id
    UNION SELECT id FROM pages WHERE folder_id IN (
     SELECT id FROM page_folders WHERE owner_crew_id=OLD.crew_id
     UNION SELECT folder_id FROM page_folder_acl WHERE subject_type='crew' AND subject_id=OLD.crew_id)
    UNION SELECT page_id FROM page_grants WHERE subject_type='crew' AND subject_id=OLD.crew_id
    UNION SELECT page_id FROM page_panels WHERE owner_crew_id=OLD.crew_id
    UNION SELECT page_id FROM crew_shared_documents WHERE crew_id=OLD.crew_id));
 UPDATE mooring_page_grant_generations SET revision=revision+1
  WHERE (workspace_id,page_id,principal_kind,principal_id) IN (
   SELECT r.workspace_id,r.page_id,r.principal_kind,r.principal_id
   FROM mooring_generation_grant_recipients r JOIN pages p ON p.id=r.page_id
   WHERE r.issuer=OLD.user_id AND p.owner_crew_id=OLD.crew_id);
END;

CREATE TRIGGER mooring_relevant_crew_member_old BEFORE UPDATE OF id,crew_id,user_id ON crew_members
WHEN OLD.id IS NOT NEW.id OR OLD.crew_id IS NOT NEW.crew_id OR OLD.user_id IS NOT NEW.user_id
BEGIN
 UPDATE mooring_page_grant_generations SET revision=revision+1
  WHERE (workspace_id,page_id,principal_kind,principal_id) IN (
   SELECT p.workspace_id,p.id,'user',OLD.user_id FROM pages p WHERE p.id IN (
    SELECT id FROM pages WHERE owner_crew_id=OLD.crew_id
    UNION SELECT id FROM pages WHERE folder_id IN (
     SELECT id FROM page_folders WHERE owner_crew_id=OLD.crew_id
     UNION SELECT folder_id FROM page_folder_acl WHERE subject_type='crew' AND subject_id=OLD.crew_id)
    UNION SELECT page_id FROM page_grants WHERE subject_type='crew' AND subject_id=OLD.crew_id
    UNION SELECT page_id FROM page_panels WHERE owner_crew_id=OLD.crew_id
    UNION SELECT page_id FROM crew_shared_documents WHERE crew_id=OLD.crew_id));
 UPDATE mooring_page_grant_generations SET revision=revision+1
  WHERE (workspace_id,page_id,principal_kind,principal_id) IN (
   SELECT r.workspace_id,r.page_id,r.principal_kind,r.principal_id
   FROM mooring_generation_grant_recipients r JOIN pages p ON p.id=r.page_id
   WHERE r.issuer=OLD.user_id AND p.owner_crew_id=OLD.crew_id);
END;
