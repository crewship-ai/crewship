-- The first formula that calls a function Crewship does not know, as a person
-- reads it: MYFUNC (Sheet1!F13). While it is set, the file cannot be saved from
-- an editor until its formulas of that kind show #NAME?.
ALTER TABLE sheet_recalculations ADD COLUMN unknown TEXT NOT NULL DEFAULT '';
