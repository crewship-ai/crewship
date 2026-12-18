-- What a Word document's import left out (markup in namespaces the file
-- marks ignorable that the Word engine doesn't keep), recorded once, when the
-- document is created from the file. It is the page's, not the document's:
-- an editor or engine that doesn't know the document's own importDropped
-- field drops it with the first save, and this record keeps the agent tools
-- refusing to write the document and the editor saying why.
CREATE TABLE IF NOT EXISTS craft_native_import_losses (
    page_id      TEXT NOT NULL PRIMARY KEY REFERENCES pages(id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL,
    record_json  TEXT NOT NULL CHECK (json_valid(record_json) AND json_type(record_json) = 'array' AND json_array_length(record_json) > 0),
    created_at   TEXT NOT NULL
);
