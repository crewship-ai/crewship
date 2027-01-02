-- Joining a crew only adds rights, so it must not end a document somebody has
-- open or an agent is working on. Leaving a crew still moves the generations of
-- the person and of everybody they gave a grant to, so a right that was taken
-- away and given back does not revive what was open before.
DROP TRIGGER mooring_relevant_crew_member_insert;
