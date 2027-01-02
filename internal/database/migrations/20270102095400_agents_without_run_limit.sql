-- Agents run without a time limit unless somebody gives them one.
--
-- timeout_seconds 0 now means "no limit". 1800 was written for every agent whose
-- creator chose nothing, and cannot be told from a chosen half an hour, so
-- exactly that value becomes 0. Any other value was chosen and stays. An older
-- version reads 0 as 30 minutes, so going back changes nothing for these agents.
UPDATE agents SET timeout_seconds = 0 WHERE timeout_seconds = 1800;
