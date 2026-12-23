package api

import (
	"fmt"
	"net/http"
	"testing"
)

func tasksApp(base int, done string) string {
	app := fmt.Sprintf(`{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[{"id":"todo","type":"tasks","title":"To do","source":{"collection":"sales"},"fields":{"title":"name"},"done":%q}]}]}`, done)
	return fmt.Sprintf(`{"base_version":%d,"entrypoint":"app.json","files":[{"path":"app.json","media_type":"application/json","content":%q},{"path":"dashboard.json","media_type":"application/json","content":"{\"schema_version\":1,\"collections\":[\"sales\",\"ticks\",\"later\"]}"}]}`, base, app)
}

const taskPath = "/api/v1/pages/matrix/artifact/tasks/todo/"

// newTaskMatrix: v4 is shared and keeps the state in ticks, v5 is the latest
// and keeps it in later. The only task is plant.
func newTaskMatrix(t *testing.T) *rbacMatrix {
	t.Helper()
	m := newRBACMatrix(t, true)
	for _, step := range [][2]string{
		{"versions", tasksApp(3, "ticks")}, {"share", `{"base_version":4,"version":4}`}, {"versions", tasksApp(4, "later")},
		{"data/sales", `{"base_version":5,"documents":[{"id":"plant","ifVersion":0,"value":{"name":"Plant the hedge"}}]}`},
	} {
		if w := m.do("author", "POST", "/api/v1/pages/matrix/artifact/"+step[0], step[1]); w.Code != 200 {
			t.Fatalf("%s: %d %s", step[0], w.Code, w.Body)
		}
	}
	return m
}

func (m *rbacMatrix) tick(user, task string, version int, done bool) (int, string) {
	m.f.t.Helper()
	w := m.do(user, http.MethodPut, taskPath+task, fmt.Sprintf(`{"version":%d,"done":%t}`, version, done))
	return w.Code, w.Body.String()
}

func (m *rbacMatrix) ticked(collection string) int {
	m.f.t.Helper()
	return m.count(`SELECT count(*) FROM artifact_data_documents WHERE page_id=? AND collection=? AND id='plant' AND json_extract(value_json,'$.done')=1`, m.page, collection)
}

func TestArtifactTaskIsSetByOwnerAndEditorOnly(t *testing.T) {
	m := newTaskMatrix(t)
	before := m.rows()
	for _, user := range []string{"reader", "commenter", "member", "guest", "guestadmin", "wsadmin", "wsowner"} {
		if code, body := m.tick(user, "plant", 4, true); code != 403 && code != 404 {
			t.Errorf("%s: %d %s", user, code, body)
		}
	}
	if m.rows() != before {
		t.Fatal("a refused request left a row")
	}
	for _, step := range []struct {
		user    string
		done    bool
		changed bool
	}{{"author", true, true}, {"editor", true, false}, {"editor", false, true}, {"author", false, false}, {"editor", true, true}} {
		code, body := m.tick(step.user, "plant", 4, step.done)
		if want := fmt.Sprintf(`"changed":%t`, step.changed); code != 200 || !containsAll(body, want, fmt.Sprintf(`"done":%t`, step.done)) {
			t.Errorf("%+v: %d %s", step, code, body)
		}
	}
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionArtifactTaskSet); n != 3 {
		t.Errorf("%d audit entries for 3 changes", n)
	}
	// The row of the task itself is as its author left it.
	if n := m.count(`SELECT count(*) FROM artifact_data_documents WHERE page_id=? AND collection='sales' AND id='plant' AND version=1`, m.page); n != 1 || m.ticked("ticks") != 1 {
		t.Error("the task was changed or its state is missing")
	}
	mustExec(t, m.f.db, `DELETE FROM page_grants WHERE page_id=? AND subject_id='editor'`, m.page)
	if code, body := m.tick("editor", "plant", 4, false); code != 403 && code != 404 || m.ticked("ticks") != 1 {
		t.Errorf("after the right was taken away: %d %s", code, body)
	}
}

func TestArtifactTaskFollowsTheVersionOnScreen(t *testing.T) {
	m := newTaskMatrix(t)
	if code, body := m.tick("author", "plant", 4, true); code != 200 || m.ticked("ticks") != 1 || m.ticked("later") != 0 {
		t.Fatalf("shared: %d %s", code, body)
	}
	if code, body := m.tick("author", "plant", 5, true); code != 200 || m.ticked("later") != 1 {
		t.Fatalf("latest: %d %s", code, body)
	}
	// Writing the list again keeps what was ticked.
	if w := m.do("author", "POST", "/api/v1/pages/matrix/artifact/data/sales", `{"base_version":5,"documents":[{"id":"plant","ifVersion":1,"value":{"name":"Plant two hedges"}}]}`); w.Code != 200 || m.ticked("later") != 1 {
		t.Fatalf("the list again: %d %s", w.Code, w.Body)
	}
	before := m.rows()
	for _, version := range []int{3, 6} {
		if code, body := m.tick("author", "plant", version, false); code != 409 || !containsAll(body, "task_changed") {
			t.Errorf("version %d: %d %s", version, code, body)
		}
	}
	if code, body := m.tick("author", "absent", 5, true); code != 404 {
		t.Errorf("a task that is not there: %d %s", code, body)
	}
	for path, body := range map[string]string{
		"todo/plant?":  `{"version":5}`,
		"todo/plant?a": `{"version":5,"done":"yes"}`,
		"todo/plant?b": `{"version":0,"done":true}`,
		"todo/plant?c": `{"version":5,"done":true,"collection":"sales"}`,
	} {
		if w := m.do("author", http.MethodPut, "/api/v1/pages/matrix/artifact/tasks/"+path, body); w.Code != 400 {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := m.do("author", http.MethodPut, "/api/v1/pages/matrix/artifact/tasks/other/plant", `{"version":5,"done":true}`); w.Code != 404 {
		t.Errorf("a block that is not there: %d %s", w.Code, w.Body)
	}
	if m.rows() != before {
		t.Error("a refused request left a row")
	}
}
