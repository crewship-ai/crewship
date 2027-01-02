package api

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Everything that changes who sees an App's content or may add to it is in the
// chained journal, in the transaction of the change: without the entry nothing
// changes.
func TestArtifactAccessChangesAreChained(t *testing.T) {
	g := newEntryPhotosRig(t)
	owner, db := g.f.a.HumanUserID, g.f.rig.db
	const day = "2026-12-22"
	version := func() (n int64) {
		if err := db.QueryRow(`SELECT version FROM artifact_data_documents WHERE id=?`, day).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	show := func(shown bool) *httptest.ResponseRecorder {
		return g.request(owner, "POST", "data/diary/"+day+"/photos/show", fmt.Sprintf(`{"version":%d,"shown":%v}`, version(), shown), true)
	}
	batch := func(user string, session bool) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"base_version":2,"documents":[{"id":%q,"ifVersion":%d,"value":{"title":"By %s","date":%q}}]}`, day, version(), user, day)
		return g.person(user, "POST", "/api/v1/pages/garden/artifact/data/diary", body, session, g.router.pages.BatchArtifactData)
	}
	byAgent := func(title, photos string) *httptest.ResponseRecorder {
		return g.add(day, title, int(version()), photos)
	}
	own := func() {
		mustExec(t, db, `UPDATE artifact_data_documents SET updated_by='agent:'||?||':run'`, g.f.a.AgentID)
	}
	shown := func() {
		if w := show(true); w.Code != 200 {
			t.Fatalf("show: %d %s", w.Code, w.Body)
		}
	}
	// Who may see and add what, and every row and record.
	state := func() string {
		var out string
		if err := db.QueryRow(`SELECT (SELECT COALESCE(group_concat(id||COALESCE(end_reason,'-')),'') FROM artifact_content_consents)||'|'||
			(SELECT COALESCE(group_concat(id||version||value_json||awaits_show||COALESCE(shown_at,'-')||updated_by),'') FROM artifact_data_documents)||'|'||
			(SELECT COALESCE(group_concat(sha256||position),'') FROM artifact_entry_photos)||'|'||
			(SELECT COALESCE(group_concat(id||state),'') FROM artifact_content_requests)||'|'||
			(SELECT COALESCE(group_concat(id),'') FROM artifact_entry_proposals)||'|'||
			(SELECT count(*) FROM audit_logs)||'|'||(SELECT count(*) FROM journal_entries WHERE entry_type LIKE 'artifact.%')`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	sha := func() (out string) {
		if err := db.QueryRow(`SELECT sha256 FROM artifact_entry_photos ORDER BY position LIMIT 1`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	request := g.ask(t)
	const content, client = string(journalArtifactContentAccess), string(journalArtifactClientAccess)
	for _, step := range []struct {
		name          string
		before        func()
		change        func() *httptest.ResponseRecorder
		entry, action string
		actor         journal.ActorType
	}{
		{"allowed in the chat", nil, func() *httptest.ResponseRecorder { return g.card(request, g.allowBody(g.page), true) },
			content, auditActionArtifactContentGranted, journal.ActorUser},
		{"withdrawn", nil, func() *httptest.ResponseRecorder {
			return g.person(owner, "DELETE", "/api/v1/pages/garden/artifact/content-access?agent_id="+g.f.a.AgentID, "", true, g.router.pages.DeleteArtifactContentAccess)
		}, content, auditActionArtifactContentEnded, journal.ActorUser},
		{"allowed in Share", nil, func() *httptest.ResponseRecorder {
			return g.access(owner, "PUT", `{"agent_id":"`+g.f.a.AgentID+`"}`, true)
		}, content, auditActionArtifactContentGranted, journal.ActorUser},
		{"the agent adds an entry with photos", nil, func() *httptest.ResponseRecorder { return g.add(day, "Beds", 0, bedsAndPond) }, "", "", ""},
		{"the owner shows one of its photos", nil, func() *httptest.ResponseRecorder {
			return g.decide(owner, g.proposals(t, owner).Proposals[0].ID, "show", true)
		}, client, auditActionArtifactEntryShown, journal.ActorUser},
		{"the owner hides the entry before showing it again", nil, func() *httptest.ResponseRecorder { return show(false) }, client, auditActionArtifactEntryHidden, journal.ActorUser},
		{"the owner shows it", nil, func() *httptest.ResponseRecorder { return show(true) }, client, auditActionArtifactEntryShown, journal.ActorUser},
		{"the owner hides it", nil, func() *httptest.ResponseRecorder { return show(false) }, client, auditActionArtifactEntryHidden, journal.ActorUser},
		{"the agent changes it", shown, func() *httptest.ResponseRecorder { return byAgent("New beds", "") }, "", "", ""},
		{"somebody with Edit changes it", func() { shown(); g.grant(t, g.page, "user", g.f.rig.adminID, "write") },
			func() *httptest.ResponseRecorder { return batch(g.f.rig.adminID, true) }, client, auditActionArtifactEntryHidden, journal.ActorUser},
		{"the owner's token changes it", shown, func() *httptest.ResponseRecorder { return batch(owner, false) }, client, auditActionArtifactEntryHidden, journal.ActorUser},
		{"somebody with Edit adds a photo", shown, func() *httptest.ResponseRecorder { return g.upload(g.f.rig.adminID, true, phonePhoto(t, 90, 60, 7)) },
			client, auditActionArtifactEntryHidden, journal.ActorUser},
		{"somebody with Edit removes a photo", shown, func() *httptest.ResponseRecorder { return g.remove(g.f.rig.adminID, true, sha(), version()) }, "", "", ""},
		// Only content: nobody sees more or less than before.
		{"the owner changes a shown entry", shown, func() *httptest.ResponseRecorder { return batch(owner, true) }, "", "", ""},
		{"the agent changes a waiting entry", func() { show(false); own() }, func() *httptest.ResponseRecorder { return byAgent("Waits", "") }, "", "", ""},
	} {
		if step.before != nil {
			step.before()
		}
		entries := func() int {
			return g.count(t, `SELECT count(*) FROM journal_entries WHERE entry_type IN (?,?)`, content, client)
		}
		before := entries()
		if step.entry != "" {
			was := state()
			mustExec(t, db, `CREATE TRIGGER no_journal BEFORE INSERT ON journal_entries BEGIN SELECT RAISE(ABORT,'journal is broken'); END`)
			w := step.change()
			mustExec(t, db, `DROP TRIGGER no_journal`)
			if w.Code < 500 || state() != was {
				t.Errorf("%s, without the journal: %d %s\nwas %s\nnow %s", step.name, w.Code, w.Body, was, state())
			}
		}
		if w := step.change(); w.Code != 200 {
			t.Fatalf("%s: %d %s", step.name, w.Code, w.Body)
		}
		if step.entry == "" {
			if n := entries(); n != before {
				t.Errorf("%s: %d entries", step.name, n-before)
			}
			continue
		}
		var entry, actor, actorID, payload string
		if err := db.QueryRow(`SELECT entry_type,actor_type,actor_id,payload FROM journal_entries WHERE entry_type IN (?,?) ORDER BY rowid DESC LIMIT 1`, content, client).Scan(&entry, &actor, &actorID, &payload); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if n := entries(); n != before+1 || entry != step.entry || actor != string(step.actor) || !strings.Contains(payload, `"change":"`+step.action+`"`) || !strings.Contains(payload, g.page) {
			t.Errorf("%s: %d entries, %s by %s %s", step.name, n-before, entry, actor, payload)
		}
		if step.actor == journal.ActorAgent && actorID != g.f.a.AgentID {
			t.Errorf("%s: by %q", step.name, actorID)
		}
		// Every member reads the journal.
		if strings.Contains(payload, "diary") || strings.Contains(payload, day) {
			t.Errorf("%s: %s", step.name, payload)
		}
		if n := g.count(t, `SELECT count(*) FROM audit_logs WHERE action=?`, step.action); n == 0 {
			t.Errorf("%s: no audit record", step.name)
		}
	}
}
