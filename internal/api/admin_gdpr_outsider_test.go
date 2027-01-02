package api

import (
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

// gdprStored is every row of every table but gdpr_actions, and every file.
func (r *gdprTestRig) gdprStored(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	rows, err := r.db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND sql NOT LIKE 'CREATE VIRTUAL%' AND name NOT LIKE 'sqlite_%' AND name<>'gdpr_actions'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	_ = rows.Close()
	for _, table := range tables {
		rows, err := r.db.Query(`SELECT * FROM "` + table + `"`)
		if err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		cols, _ := rows.Columns()
		var all []string
		for rows.Next() {
			vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("%s: %v", table, err)
			}
			all = append(all, fmt.Sprintf("%s", vals))
		}
		_ = rows.Close()
		sort.Strings(all)
		out["table "+table] = strings.Join(all, "\n")
	}
	if err := filepath.WalkDir(r.output, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			raw, readErr := os.ReadFile(path)
			out["file "+path] = string(raw)
			return readErr
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestGDPROutsiderIsNobody: a person of the instance who was never in this
// workspace gets the same answer as an id that does not exist, and an erasure
// asked for here touches nothing of theirs: no account, row or file.
func TestGDPROutsiderIsNobody(t *testing.T) {
	r := gdprTestSetup(t)
	r.seedAll(t)
	r.seedInboxItemReads(t)
	const outsider, nobody = "outsid", "nobody"
	for _, q := range []string{
		`INSERT INTO users (id,email,full_name) VALUES ('outsid','outsider-mail@y','Outsider Name')`,
		`INSERT INTO workspaces (id,name,slug) VALUES ('ws2','Second','second')`,
		`INSERT INTO workspace_members (id,workspace_id,user_id,role) VALUES ('wm2','ws2','outsid','OWNER')`,
		`INSERT INTO crews (id,workspace_id,name,slug) VALUES ('crew2','ws2','C2','c2')`,
		`INSERT INTO agents (id,workspace_id,crew_id,slug,name,agent_role) VALUES ('a2','ws2','crew2','bob','Bob','AGENT')`,
		`INSERT INTO peer_cards (id,workspace_id,agent_id,user_id,user_slug,path,bytes) VALUES ('pc2','ws2','a2','outsid','slug-out','/peers/slug-out.md',1)`,
		`INSERT INTO memory_versions (id,workspace_id,path,tier,sha256,bytes,payload_ref,data_subject_id) VALUES ('mv-out','ws2','/p/out','peer','sha-out',1,'/blob/out','outsid')`,
		`INSERT INTO inbox_items (id,workspace_id,kind,source_id,title,data_subject_id) VALUES ('ib-out','ws2','message','msg-out','about the outsider','outsid')`,
		`INSERT INTO inbox_item_reads (inbox_item_id,user_id,read_at) VALUES ('ib-out','outsid','2026-08-01T00:00:00.000Z')`,
		`INSERT INTO approvals_queue (id,workspace_id,requested_by,kind,reason,status) VALUES ('ap-out','ws2','outsid','tool_call','because','pending')`,
	} {
		if _, err := r.db.Exec(q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	paths := memory.UserModelPaths{SharedDir: filepath.Join(r.output, "crews", "crew2", "shared", ".memory")}
	if err := memory.WriteUserModel(paths, outsider, "ws2", "likes short answers"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`INSERT INTO user_models (id,workspace_id,user_id,user_slug,crew_id,path,bytes) VALUES ('um2','ws2','outsid',?,'crew2',?,1)`,
		memory.UserSlug(outsider, "ws2"), paths.ModelPath(memory.UserSlug(outsider, "ws2"))); err != nil {
		t.Fatal(err)
	}

	varies := regexp.MustCompile(`"(action_id|exported_at)":"[^"]*"`)
	before := r.gdprStored(t)
	for _, call := range []struct {
		name string
		do   func(http.ResponseWriter, *http.Request)
		verb string
		body string
	}{
		{"export", r.h.ExportUserData, http.MethodGet, ""},
		{"erasure", r.h.DeleteUserData, http.MethodDelete, `{"reason":"asked for"}`},
	} {
		answers := map[string]string{}
		for _, person := range []string{outsider, nobody} {
			rec := httptest.NewRecorder()
			call.do(rec, r.adminReq(t, call.verb, call.body, person, "ADMIN"))
			body := rec.Body.String()
			for _, private := range []string{"outsider-mail", "Outsider Name", "ws2", "slug-out", "crew2"} {
				if strings.Contains(body, private) {
					t.Errorf("%s of %s shows %q: %s", call.name, person, private, body)
				}
			}
			answers[person] = fmt.Sprint(rec.Code, varies.ReplaceAllString(strings.ReplaceAll(body, person, "PERSON"), `"$1":"-"`))
		}
		if answers[outsider] != answers[nobody] {
			t.Errorf("%s tells a person of the instance from an id nobody has\n%s\n%s", call.name, answers[outsider], answers[nobody])
		}
		after := r.gdprStored(t)
		for what := range before {
			if before[what] != after[what] {
				t.Errorf("%s changed %s\n- %s\n+ %s", call.name, what, before[what], after[what])
			}
		}
		if len(before) != len(after) {
			t.Errorf("%s: %d tables and files before, %d after", call.name, len(before), len(after))
		}
	}

	// The same erasure of somebody with data here does change what is stored.
	rec := httptest.NewRecorder()
	r.h.DeleteUserData(rec, r.adminReq(t, http.MethodDelete, `{"reason":"asked for"}`, r.targetID, "ADMIN"))
	if after := r.gdprStored(t); rec.Code != http.StatusAccepted || after["table peer_cards"] == before["table peer_cards"] {
		t.Errorf("erasing the subject: %d, peer cards %q", rec.Code, after["table peer_cards"])
	}
}
