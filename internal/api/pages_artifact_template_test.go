package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/glb"
)

const templateURL = "/api/v1/pages/artifacts"

func TestArtifactTemplateMakesAWholePrivateApp(t *testing.T) {
	m, _ := filesMatrix(t)
	for lang, offer := range map[string]string{"en": "docs/offer.pdf", "cs": "docs/cenova-nabidka.pdf"} {
		slug := "garden-" + lang
		rr := m.do("wsowner", "POST", templateURL, `{"slug":"`+slug+`","name":"Novák","template":"garden","language":"`+lang+`","time_zone":"Europe/Prague"}`)
		var made struct {
			PageID   string `json:"page_id"`
			Version  int64
			Warnings []any
		}
		if rr.Code != 201 || json.Unmarshal(rr.Body.Bytes(), &made) != nil || made.Version != 1 || len(made.Warnings) != 0 {
			t.Fatalf("%s: %d %s", lang, rr.Code, rr.Body)
		}
		page := "/api/v1/pages/" + slug + "/artifact"
		if rr = m.do("wsowner", "GET", page, ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), `Novák`) || !strings.Contains(rr.Body.String(), `\"lang\": \"`+lang+`\"`) {
			t.Errorf("%s: %d %.400s", lang, rr.Code, rr.Body)
		}
		if rr = m.do("reader", "GET", page, ""); rr.Code != 404 {
			t.Errorf("%s is not private: %d", lang, rr.Code)
		}
		files := filesOf(t, m.do("wsowner", "GET", page+"/files", ""))
		types := map[string]string{}
		for _, f := range files.Files {
			types[f.Path] = f.MediaType
			got := m.do("wsowner", "GET", page+"/files/"+f.SHA256, "")
			if got.Code != 200 || int64(got.Body.Len()) != f.Size || f.Inline != (f.MediaType != glb.MediaType) {
				t.Errorf("%s: %d, %d of %d bytes, inline %v", f.Path, got.Code, got.Body.Len(), f.Size, f.Inline)
			}
		}
		if len(types) != 9 || types[offer] != "application/pdf" || types["models/garden.glb"] != glb.MediaType || types["brand/logo.png"] != "image/png" {
			t.Errorf("%s: %v", lang, types)
		}
		for collection, rows := range map[string]int{"tasks": 5, "tasks-done": 2, "diary": 2} {
			if n := m.count(`SELECT count(*) FROM artifact_data_documents WHERE page_id=? AND collection=? AND version=1`, made.PageID, collection); n != rows {
				t.Errorf("%s: %d rows of %s", lang, n, collection)
			}
		}
		today := time.Now().UTC().Format(time.DateOnly)
		if n := m.count(`SELECT count(*) FROM artifact_data_documents WHERE page_id=? AND collection='diary' AND json_extract(value_json,'$.sent_at')<?`, made.PageID, today); n != 2 {
			t.Errorf("%s: the diary is ahead of today", lang)
		}
		if n := m.count(`SELECT count(*) FROM artifact_data_documents WHERE page_id=? AND collection='tasks' AND id IN ('trees','beds','handover') AND json_extract(value_json,'$.due')>?`, made.PageID, today); n != 3 {
			t.Errorf("%s: open tasks are over", lang)
		}
	}
}

func TestArtifactTemplateRefusals(t *testing.T) {
	m, _ := filesMatrix(t)
	pages := m.count(`SELECT count(*) FROM pages`)
	for _, c := range []struct {
		user, more string
		status     int
		code       string
	}{
		{"wsowner", `"template":"garden","files":[]`, 422, "artifact_template_invalid"},
		{"wsowner", `"template":"garden","entrypoint":"app.json"`, 422, "artifact_template_invalid"},
		{"wsowner", `"template":"garden","time_zone":"Moon/Base"`, 422, "artifact_template_invalid"},
		{"wsowner", `"template":"garden","time_zone":"Local"`, 422, "artifact_template_invalid"},
		{"wsowner", `"language":"cs"`, 422, "artifact_template_invalid"},
		{"wsowner", `"template":"house"`, 422, "artifact_template_unknown"},
		{"wsowner", `"template":"garden","language":"de"`, 422, "artifact_template_unknown"},
	} {
		wantRefusal(t, m.do(c.user, "POST", templateURL, `{"slug":"refused","name":"Refused",`+c.more+`}`), c.status, c.code)
	}
	if rr := m.do("reader", "POST", templateURL, `{"slug":"refused","name":"Refused","template":"garden"}`); rr.Code != 403 {
		t.Errorf("a member without the right to create: %d %s", rr.Code, rr.Body)
	}
	t.Setenv("CREWSHIP_ARTIFACT_DASHBOARD_DATA_ENABLED", "false")
	mustExec(t, m.f.db, `UPDATE feature_flags SET enabled=0 WHERE key='artifact_dashboard_data'`)
	mustExec(t, m.f.db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id='author'`)
	for user, next := range map[string]string{"wsowner": "crewship feature-flag enable artifact_dashboard_data --workspace " + rbacWS, "wsadmin": "crewship feature-flag enable artifact_dashboard_data --workspace " + rbacWS, "author": "Ask an owner or admin"} {
		rr := m.do(user, "POST", templateURL, `{"slug":"refused","name":"Refused","template":"garden"}`)
		if wantRefusal(t, rr, 403, "artifact_data_disabled"); !strings.Contains(rr.Body.String(), next) || user == "author" && strings.Contains(rr.Body.String(), "feature-flag") {
			t.Errorf("%s is not told what to do: %s", user, rr.Body)
		}
	}
	if n := m.count(`SELECT count(*) FROM pages`); n != pages {
		t.Errorf("%d pages, had %d", n, pages)
	}
}

// Rows are the last thing written, so their failure takes back everything.
func TestArtifactTemplateIsSavedWholeOrNotAtAll(t *testing.T) {
	m, _ := filesMatrix(t)
	mustExec(t, m.f.db, `CREATE TRIGGER refuse_tasks BEFORE INSERT ON artifact_data_documents WHEN NEW.collection='tasks' BEGIN SELECT raise(ABORT,'refused'); END`)
	body := `{"slug":"half","name":"Half","template":"garden"}`
	if rr := m.do("wsowner", "POST", templateURL, body); rr.Code != 500 {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	if n := m.count(`SELECT (SELECT count(*) FROM pages WHERE slug='half')+(SELECT count(*) FROM artifact_file_blobs)+(SELECT count(*) FROM artifact_data_collections WHERE name IN ('tasks','diary'))`); n != 0 {
		t.Errorf("%d leftovers", n)
	}
	mustExec(t, m.f.db, `DROP TRIGGER refuse_tasks`)
	if rr := m.do("wsowner", "POST", templateURL, body); rr.Code != 201 {
		t.Fatalf("again: %d %s", rr.Code, rr.Body)
	}
	if rr := m.do("wsowner", "POST", templateURL, body); rr.Code != 409 || !strings.Contains(rr.Body.String(), "artifact_slug_taken") {
		t.Errorf("a taken address: %d %s", rr.Code, rr.Body)
	}
}

func TestArtifactTemplateIsForPeople(t *testing.T) {
	m, _ := filesMatrix(t)
	r := httptest.NewRequest("POST", templateURL, nil)
	r = r.WithContext(context.WithValue(r.Context(), artifactRunKey{}, &artifactRunAuthority{AgentID: "a1"}))
	w := httptest.NewRecorder()
	if _, ok := m.f.r.pages.artifactTemplate(w, r, artifactProjectCreate{Name: "Garden", Template: "garden"}, artifacts.VersionKey{}); ok {
		t.Fatal("an agent started from a template")
	}
	wantRefusal(t, w, 403, "artifact_template_person")
}
