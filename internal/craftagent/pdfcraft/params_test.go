package pdfcraft

import (
	"encoding/json"
	"testing"
)

func TestBookmarkPathsAreDocumentIndexes(t *testing.T) {
	for _, tc := range []struct {
		tool, path string
		valid      bool
	}{
		{"bookmark_rename", "[1,2]", true},
		{"bookmark_delete", "[]", false},
		{"bookmark_delete", "[0]", false},
		{"bookmark_delete", "[1.2]", false},
		{"bookmark_delete", "[[1]]", false},
		{"bookmark_delete", `"file.pdf"`, false},
		{"page_delete", "[1]", false},
	} {
		_, err := toolParams(tc.tool, json.RawMessage(`{"path":`+tc.path+"}"))
		if (err == nil) != tc.valid {
			t.Errorf("%s %s: %v", tc.tool, tc.path, err)
		}
	}
}

func TestBoundInputHidesOnlyEngineDocument(t *testing.T) {
	got := boundInput(json.RawMessage(`{"properties":{"doc":{"type":"integer"},"page":{"type":"integer"}},"required":["doc","page"]}`))
	if string(got) != `{"properties":{"page":{"type":"integer"}},"required":["page"]}` {
		t.Fatalf("bound schema %s", got)
	}
}
