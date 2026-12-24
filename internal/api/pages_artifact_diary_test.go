package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The name shown with an entry is the one of whoever wrote it, only when the
// form said that it would be, and nothing in the entry can change it.
func TestArtifactFormNamesTheAuthorOnlyWhenItSaidSo(t *testing.T) {
	m := newFormMatrix(t)
	m.send("editor", formBody(5, "quiet", `{"building":"Quiet"}`), 200)
	diary := strings.Replace(formApp(5, "building"), `\"collection\":\"sales\",`, `\"collection\":\"sales\",\"author\":true,`, 1)
	for _, step := range [][2]string{{"versions", diary}, {"share", `{"base_version":6,"version":6}`}} {
		if w := m.do("author", "POST", "/api/v1/pages/matrix/artifact/"+step[0], step[1]); w.Code != 200 {
			t.Fatalf("%s: %d %s", step[0], w.Code, w.Body)
		}
	}
	mustExec(t, m.f.db, `UPDATE users SET full_name=? WHERE id='editor'`, "Jana\u202e\nNová")
	named := m.send("editor", formBody(6, "named", `{"building":"Named"}`), 200)
	agent := m.send("editor", formBody(6, "agent", `{"building":"Agent"}`), 200)
	mustExec(t, m.f.db, `UPDATE artifact_data_documents SET updated_by='agent:a1' WHERE id=?`, agent.ID)

	authors := func(user string) map[string]*artifactDataAuthor {
		t.Helper()
		w := m.do(user, "GET", "/api/v1/pages/matrix/artifact/data/sales?version=6", "")
		var body artifactDataResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("%s reads: %d %s", user, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "agent:a1") || strings.Contains(w.Body.String(), "updated_by") {
			t.Errorf("%s sees who by ID: %s", user, w.Body)
		}
		out := map[string]*artifactDataAuthor{}
		for _, row := range body.Documents {
			var value map[string]any
			if err := json.Unmarshal(row.Value, &value); err != nil {
				t.Fatal(err)
			}
			if name, ok := value["building"].(string); ok {
				out[name] = row.Author
			}
			if strings.Contains(string(row.Value), "Nová") {
				t.Errorf("the name is stored: %s", row.Value)
			}
		}
		return out
	}
	for _, user := range []string{"author", "editor", "reader"} {
		got := authors(user)
		if len(got) != 3 || got["Quiet"] != nil || got["Named"] == nil || *got["Named"] != (artifactDataAuthor{Name: "Jana Nová", Kind: "member"}) ||
			got["Agent"] == nil || *got["Agent"] != (artifactDataAuthor{Kind: "agent"}) {
			t.Errorf("%s sees %v", user, got)
		}
	}
	if out := m.send("editor", formBody(6, "forged", `{"building":"X","show_author":false,"author":"Someone"}`), 400); len(out.Problems) != 2 {
		t.Errorf("a made up author: %+v", out)
	}
	mustExec(t, m.f.db, `UPDATE artifact_data_documents SET updated_by='erased' WHERE id=?`, named.ID)
	if got := authors("reader"); got["Named"] != nil {
		t.Errorf("an erased person is named: %v", got["Named"])
	}
}
