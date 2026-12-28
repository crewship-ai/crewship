package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/chatentities"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// existingRecord is one request about a record that exists in both workspaces.
// {name} in the path and $name in the body stand for an id of whoever owns the
// record; $NAME is read from the database when the request is sent.
type existingRecord struct {
	method, path, body string
	quiet              bool // answers a missing record as if it was removed
	engine             bool // the document engine, not this server, knows the record
}

var existingRecords = []existingRecord{
	{method: "GET", path: "pages/{garden}/artifact/data/diary/2026-12-22/photos/{photo}?version=$LATEST"},
	{method: "POST", path: "pages/{garden}/artifact/data/diary/2026-12-22/photos/show", body: `{"version":$ENTRY}`},
	{method: "POST", path: "pages/{garden}/artifact/data/diary/2026-12-22/photos/add", body: "photo:77"},
	{method: "DELETE", path: "pages/{garden}/artifact/data/diary/2026-12-22/photos/{photo}?row_version=$ENTRY"},
	{method: "GET", path: "pages/{garden}/artifact/files/{file}?version=$LATEST"},
	{method: "GET", path: "pages/{garden}/artifact/proposals/{photoProposal}/photos/{proposedPhoto}?version=$LATEST"},
	{method: "POST", path: "pages/{garden}/artifact/proposals/{textProposal}", body: `{"decision":"discard"}`},
	{method: "PUT", path: "pages/{garden}/artifact/tasks/todo/{task}", body: `{"version":$LATEST,"done":true}`},
	{method: "POST", path: "pages/{drawing}/design/share", body: `{"version":$DRAWN}`},
	{method: "POST", path: "pages/{drawing}/design/restore", body: `{"version":1}`},
	{method: "GET", path: "pages/{board}/panels/{boardPanel}/actions"},
	{method: "POST", path: "pages/{board}/panels/{boardPanel}/actions/{action}", body: `{"inputs":{"reason":"now"}}`},
	{method: "GET", path: "pages/{board}/application/actions/{pressed}"},
	{method: "GET", path: "chats/{talk}/decisions/escalation/{question}"},
	{method: "POST", path: "chats/{talk}/decisions/escalation/{question}/answer", body: `{"source_id":"$question","expected_version":"$QUESTION","action":"answer","values":{"answer":"Tomorrow"}}`},
	{method: "GET", path: "chats/{talk}/proposals/{plan}"},
	{method: "POST", path: "agents/{agentId}/chats/{chatId}/attachments/{chatFile}/document/share", body: `{}`},
	{method: "DELETE", path: "agents/{agentId}/chats/{chatId}/attachments/{chatFile}", quiet: true},
	{method: "PATCH", path: "agents/{agentId}/peers/{user}", body: `{"entry_id":"$PREFERENCE","revision":1,"reason":"Next time, start with the conclusion."}`},
	{method: "DELETE", path: "conversations/{conversation}/agents/{agentId}"},
	{method: "POST", path: "memory/versions/{memory}/restore", body: `{"path":"$memoryPath","canonical_path":"$memoryFile","tier":"learned"}`},
	{method: "PUT", path: "pages/{made}/craft/agent-access", body: `{"chat_id":"$chatId","allowed":false}`},
	{method: "GET", path: "pages/{letter}/document/export?format=markdown"},
	{method: "GET", path: "pages/{letter}/document/proposals/{letterProposal}", engine: true},
	{method: "POST", path: "pages/{letter}/document/proposals/{letterProposal}/accept", body: `{"request_id":"decision-1","expected_rev":3}`, engine: true},
	{method: "POST", path: "pages/{letter}/document/proposals/{letterProposal}/reject", body: `{"request_id":"decision-2","expected_rev":3}`, engine: true},
	{method: "POST", path: "pages/{second}/craft/import", body: "PK"},
	{method: "GET", path: "pages/{sheet}/craft/import/{import}"},
	{method: "GET", path: "pages/{sheet}/craft/import/{import}/document"},
	{method: "POST", path: "pages/{sheet}/craft/import/{import}/initialize"},
}

// Each of these records exists. A person of another workspace is refused with
// its address in every combination and changes nothing; then its owner, with
// the same request, succeeds.
func TestExistingRecordsOfAnotherWorkspace(t *testing.T) {
	ensureEncryptionKey(t)
	plentyOfDisk(t)
	t.Setenv("CREWSHIP_ARTIFACTS_DESIGN_ENABLED", "true")
	root := t.TempDir()
	db := sweepDB(t, root)
	caller, owner := fenceSeedTenant(t, db, "a"), fenceSeedTenant(t, db, "b")
	files := &artifactSourceStub{files: map[string]string{}}
	engine := map[string]int{} // page -> requests that reached the document engine
	proposals := map[string]string{}
	r := sweepRouter(t, db, root, WithInternalToken("existing-records-internal-token"))
	r.pages.crewFiles = files.open
	r.pages.documentCall = func(_ context.Context, _, _, page, operation string, body any) ([]byte, int, error) {
		engine[page]++
		raw, _ := json.Marshal(body)
		var asked struct{ ID, Proposal string }
		_ = json.Unmarshal(raw, &asked)
		if operation == "export" {
			return []byte(`{"markdown":"text of ` + page + `"}`), 200, nil
		}
		if operation == "read" {
			return []byte(`{"rev":3,"epoch":"e","content":{"type":"doc"}}`), 200, nil
		}
		if proposals[asked.Proposal] != page {
			return []byte(`{"error":"proposal not found"}`), 404, nil
		}
		if operation == "proposal" {
			return []byte(`{"id":"` + asked.Proposal + `","base_content":{"type":"doc"},"proposed_content":{"type":"doc"}}`), 200, nil
		}
		kind := operation
		if operation == "proposal-accept" {
			kind = "human"
		}
		return []byte(`{"id":"` + asked.ID + `","rev":4,"kind":"` + kind + `"}`), 200, nil
	}
	d := r.craftNativeDocuments
	d.mu.Lock()
	sheet := mooring.NativeStoreConfig{Application: "gridcraft", EngineRevision: strings.Repeat("a", 40), EngineSHA256: sweepEngine,
		EditorBundle: strings.Repeat("c", 64), Validate: func(context.Context, []byte) error { return nil }}
	d.applications["gridcraft"] = craftNativeApplication{Store: sheet, EditorURL: "/_editor/b/" + sheet.EditorBundle + "/index.html"}
	d.profiles["gridcraft"] = CraftNativeDocumentProfile{Application: "gridcraft", CLISHA256: sweepEngine}
	d.mu.Unlock()
	d.importer().convert = okConvert

	validator, err := auth.NewJWTValidator("this-is-a-32-char-test-secret-pad")
	if err != nil {
		t.Fatal(err)
	}
	send := func(who *fenceTenant, ws string, owns *fenceTenant, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		contentType := "application/json"
		if shade, ok := strings.CutPrefix(body, "photo:"); ok {
			n, err := strconv.ParseUint(shade, 10, 8)
			if err != nil {
				t.Fatal(err)
			}
			body, contentType = photoForm(`{"version":`+existingNow(t, db, owns, "LATEST")+`,"alt":"x"}`, "x.jpg", phonePhoto(t, 300, 200, uint8(n)))
		} else {
			body = existingFill(t, db, owns, body)
		}
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		req := httptest.NewRequest(method, "/api/v1/"+path+sep+"workspace_id="+ws, strings.NewReader(body))
		token, err := validator.IssueAccessToken(who.userID, "userSession-sweep-"+who.tag, who.tag, who.tag+"@example.com")
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: "authjs.session-token", Value: token})
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Origin", "http://example.com")
		req.Header.Set("Idempotency-Key", fmt.Sprintf("existing-%x", sha256.Sum256([]byte(who.tag+method+path)))[:40])
		var decision struct {
			ID string `json:"request_id"`
		}
		if json.Unmarshal([]byte(body), &decision) == nil && decision.ID != "" {
			req.Header.Set("Idempotency-Key", decision.ID)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}
	for i, ten := range []*fenceTenant{caller, owner} {
		sweepSeed(t, db, root, ten)
		existingSeed(t, r, db, root, ten, 40+i*40, files, proposals, func(method, path, body string) *httptest.ResponseRecorder {
			t.Helper()
			rr := send(ten, ten.wsID, ten, method, path, body)
			if rr.Code/100 != 2 {
				t.Fatalf("seed of %s, %s %s: %d %s", ten.tag, method, path, rr.Code, fenceTrim(rr.Body.String()))
			}
			return rr
		})
	}

	names := regexp.MustCompile(`\{(\w+)\}`)
	fill := func(path string, pick func(i int) *fenceTenant) string {
		i := -1
		return names.ReplaceAllStringFunc(path, func(name string) string {
			i++
			ten := pick(i)
			value := ten.ids[strings.Trim(name, "{}")]
			if value == "" {
				t.Fatalf("%s has no %s", ten.tag, name)
			}
			return value
		})
	}
	var ahead time.Duration
	for _, record := range existingRecords {
		count := len(names.FindAllString(record.path, -1))
		asked := engine[strings.TrimPrefix(owner.ids["letter"], "@")]
		type attempt struct{ what, ws, path string }
		theirs := fill(existingFill(t, db, owner, record.path), func(int) *fenceTenant { return owner })
		attempts := []attempt{{"their address, own workspace", caller.wsID, theirs}, {"their address, their workspace", owner.wsID, theirs}}
		// One id of theirs among own ones, wherever it stands.
		for at := range count {
			if count > 1 {
				// The versions in the address are those of the page it names.
				entry := caller
				if at == 0 {
					entry = owner
				}
				attempts = append(attempts, attempt{fmt.Sprintf("their id %d in an own address", at+1), caller.wsID,
					fill(existingFill(t, db, entry, record.path), func(i int) *fenceTenant {
						if i == at {
							return owner
						}
						return caller
					})})
			}
		}
		// First nobody there, then a member there with the lowest role who
		// asks from their own workspace.
		for _, member := range []bool{false, true} {
			if member {
				mustExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('existing-viewer',?,?,'VIEWER')`, owner.wsID, caller.userID)
			}
			before := sweepSnapshot(t, db, "b")
			// A session's last use is stored once a minute. Move past that, or
			// a refused request that touches the owner's session goes unseen.
			ahead += 2 * sessions.LastUsedThrottle
			now := ahead
			r.sessionsStore.SetClock(func() time.Time { return time.Now().Add(now) })
			for _, try := range attempts {
				if member && try.ws == owner.wsID {
					continue // what a member may do at home is not this test's subject
				}
				rr := send(caller, try.ws, owner, record.method, try.path, record.body)
				refused := rr.Code == http.StatusForbidden || rr.Code == http.StatusNotFound || record.quiet && rr.Code == http.StatusNoContent
				if !refused || strings.Contains(strings.ToUpper(rr.Body.String()), "FENCEMARK-B") {
					t.Errorf("%s %s with %s (member there: %t): %d %s", record.method, record.path, try.what, member, rr.Code, fenceTrim(rr.Body.String()))
				}
			}
			if n := engine[strings.TrimPrefix(owner.ids["letter"], "@")]; n != asked {
				t.Errorf("%s %s: a refused request reached the engine about their document", record.method, record.path)
			}
			after := sweepSnapshot(t, db, "b")
			for table, rows := range before {
				if rows != after[table] {
					t.Errorf("%s %s changed %s of the other workspace\n- %s\n+ %s", record.method, record.path, table, fenceTrim(rows), fenceTrim(after[table]))
				}
			}
			if member {
				mustExec(t, db, `DELETE FROM workspace_members WHERE id='existing-viewer'`)
			}
		}
		rr := send(owner, owner.wsID, owner, record.method, theirs, record.body)
		if rr.Code/100 != 2 {
			t.Errorf("%s %s by its owner: %d %s", record.method, record.path, rr.Code, fenceTrim(rr.Body.String()))
		}
		t.Logf("EXISTS %s %s owner=%d", record.method, record.path, rr.Code)
	}
}

// existingNow reads what a request has to say about the record as it is now.
func existingNow(t *testing.T, db *sql.DB, ten *fenceTenant, name string) (value string) {
	t.Helper()
	latest := `SELECT latest_version FROM artifact_version_heads WHERE '@'||page_id=?`
	query, arg := map[string]string{
		"LATEST": latest, "DRAWN": latest,
		"ENTRY":      `SELECT version FROM artifact_data_documents WHERE id='2026-12-22' AND '@'||page_id=?`,
		"PREFERENCE": `SELECT id FROM agent_user_preferences WHERE user_id=?`,
	}[name], map[string]string{"LATEST": ten.ids["garden"], "ENTRY": ten.ids["garden"], "DRAWN": ten.ids["drawing"], "PREFERENCE": ten.userID}[name]
	if name == "QUESTION" {
		return ten.ids["questionVersion"]
	}
	if err := db.QueryRow(query, arg).Scan(&value); err != nil {
		t.Fatalf("%s of %s: %v", name, ten.tag, err)
	}
	return value
}

func existingFill(t *testing.T, db *sql.DB, ten *fenceTenant, text string) string {
	t.Helper()
	return regexp.MustCompile(`\$(\w+)`).ReplaceAllStringFunc(text, func(name string) string {
		if name = name[1:]; name == strings.ToUpper(name) {
			return existingNow(t, db, ten, name)
		}
		if ten.ids[name] == "" {
			t.Fatalf("%s has no %s", ten.tag, name)
		}
		return ten.ids[name]
	})
}

func existingSeed(t *testing.T, r *Router, db *sql.DB, root string, ten *fenceTenant, shade int, files *artifactSourceStub, proposals map[string]string,
	do func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	mark, now := "FENCEMARK-"+strings.ToUpper(ten.tag), time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	quote := func(v any) string { raw, _ := json.Marshal(v); return string(raw) }
	pageID := func(slug string) string {
		t.Helper()
		var id string
		if err := db.QueryRow(`SELECT id FROM pages WHERE workspace_id=? AND slug=?`, ten.wsID, slug).Scan(&id); err != nil {
			t.Fatalf("page %s: %v", slug, err)
		}
		return id
	}
	page := func(name string) string {
		id := name + "Page-sweep-" + ten.tag
		mustExec(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,?,?,?,?,'{}')`, id, ten.wsID, name+"-"+ten.tag, mark, ten.userID)
		ten.ids[name] = "@" + id
		return id
	}
	ten.ids["user"] = ten.userID
	mustExec(t, db, `UPDATE chats SET visibility='private' WHERE id=?`, ten.ids["chatId"])

	// An App with a diary that keeps photos, a list of tasks and an attached file.
	app := `{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[` +
		`{"id":"diary","type":"cards","photos":true,"source":{"collection":"diary","sort":"-date"},"fields":{"title":"title","subtitle":"date","text":"note"}},` +
		`{"id":"todo","type":"tasks","title":"To do","source":{"collection":"jobs"},"fields":{"title":"name"},"done":"ticks"}]}]}`
	garden := "garden-" + ten.tag
	do("POST", "pages/artifacts", `{"slug":"`+garden+`","name":"`+mark+`","entrypoint":"app.json","files":[{"path":"app.json","media_type":"application/json","content":`+quote(app)+
		`},{"path":"dashboard.json","media_type":"application/json","content":`+quote(`{"schema_version":1,"collections":["diary","jobs","ticks"]}`)+`}]}`)
	gardenID := pageID(garden)
	ten.ids["garden"], ten.ids["task"] = "@"+gardenID, "plant-"+ten.tag
	do("POST", "pages/"+garden+"/artifact/data/diary", `{"base_version":1,"documents":[{"id":"2026-12-22","ifVersion":0,"value":{"title":"`+mark+`","date":"2026-12-22"}}]}`)
	do("POST", "pages/"+garden+"/artifact/data/jobs", `{"base_version":1,"documents":[{"id":"plant-`+ten.tag+`","ifVersion":0,"value":{"name":"`+mark+`"}}]}`)
	files.files[ten.ids["crewId"]+":shared/plan.txt"] = "plan " + mark
	do("POST", "pages/"+garden+"/artifact/files", filesAddBody(1, ten.ids["crewId"], "plan.txt", "shared/plan.txt"))
	var attached artifactFilesResponse
	if err := json.Unmarshal(do("GET", "pages/"+garden+"/artifact/files?version=2", "").Body.Bytes(), &attached); err != nil || len(attached.Files) == 0 {
		t.Fatalf("files of %s: %+v %v", ten.tag, attached, err)
	}
	ten.ids["file"] = attached.Files[0].SHA256
	add := func(shade int) []artifactEntryPhoto {
		t.Helper()
		return entryReply(t, do("POST", "pages/"+garden+"/artifact/data/diary/2026-12-22/photos/add", fmt.Sprintf("photo:%d", shade))).Photos
	}
	first, proposed := add(shade)[0], add(shade + 10)[1]
	ten.ids["photo"], ten.ids["proposedPhoto"] = first.Large.SHA256, proposed.Large.SHA256
	ten.ids["textProposal"], ten.ids["photoProposal"] = "aep_text-sweep-"+ten.tag, "aep_photo-sweep-"+ten.tag
	mustExec(t, db, `INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,agent_id,run_id,chat_id,human_user_id,proposed_at) VALUES(?,?,?,'diary','2026-12-22','text',9,?,?,'r',?,?,?)`,
		ten.ids["textProposal"], ten.wsID, gardenID, `{"title":"`+mark+`"}`, ten.ids["agentId"], ten.ids["chatId"], ten.userID, now)
	mustExec(t, db, `INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,sha256,width,height,small_sha256,small_width,small_height,media_type,alt,agent_id,run_id,chat_id,human_user_id,proposed_at) VALUES(?,?,?,'diary','2026-12-22','photo',9,'{}',?,?,?,?,?,?,'image/jpeg',?,?,'r',?,?,?)`,
		ten.ids["photoProposal"], ten.wsID, gardenID, proposed.Large.SHA256, proposed.Large.Width, proposed.Large.Height, proposed.Small.SHA256, proposed.Small.Width, proposed.Small.Height,
		mark, ten.ids["agentId"], ten.ids["chatId"], ten.userID, now)

	do("POST", "pages/design", `{"slug":"drawing-`+ten.tag+`","name":"`+mark+`"}`)
	ten.ids["drawing"] = "@" + pageID("drawing-"+ten.tag)
	do("POST", "pages/drawing-"+ten.tag+"/design/operations", `{"operations":[{"op":"upsert","node":{"id":"`+mark+`","type":"frame","x":0,"y":0,"width":300,"height":600}}]}`)

	// A page with a button, and a run that a person has started with one.
	var crew string
	if err := db.QueryRow(`SELECT slug FROM crews WHERE id=?`, ten.ids["crewId"]).Scan(&crew); err != nil {
		t.Fatal(err)
	}
	ten.ids["boardPanel"], ten.ids["action"], ten.ids["pressed"] = "services-"+ten.tag, "restart-"+ten.tag, "pressed-sweep-"+ten.tag
	do("POST", "pages", `{"slug":"board-`+ten.tag+`","name":"`+mark+`","panels":[{"id":"`+ten.ids["boardPanel"]+`","schema":"status.v1","title":"`+mark+`","owner":"crew/`+crew+`","producer":"script/x.sh","sla_seconds":3600,"span":8,`+
		`"actions":[{"id":"`+ten.ids["action"]+`","kind":"call","label":"`+mark+`","routine":"`+ten.ids["pipelineSlug"]+`","inputs":[{"name":"reason","type":"text","required":true}]}]}]}`)
	board := pageID("board-" + ten.tag)
	ten.ids["board"] = "@" + board
	mustExec(t, db, `INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,inputs_json,fire_at,invoking_user_id,metadata_json) VALUES(?,?,?,?,'{}',?,?,?)`, ten.ids["pressed"], ten.wsID, ten.ids["pipelineId"], ten.ids["pipelineSlug"],
		time.Now().UTC().Add(48*time.Hour).Format("2006-01-02T15:04:05.000Z"), ten.userID, `{"page_id":"`+board+`","panel":"`+ten.ids["boardPanel"]+`","application_publication":1}`)

	// A chat whose agent has asked a question and proposed some issues.
	talk, run := "talk-sweep-"+ten.tag, "talkRun-sweep-"+ten.tag
	ten.ids["talk"] = talk
	seedChatIssueRun(t, &InternalIssueHandler{db: db}, ten.wsID, ten.ids["agentId"], ten.userID, talk, run)
	req := httptest.NewRequest("POST", "/x", jsonBody(map[string]string{"workspace_id": ten.wsID, "crew_id": ten.ids["crewId"], "chat_id": talk, "actor_agent_id": ten.ids["agentId"], "source_run_id": run, "reason": mark}))
	req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(r.queryHandler.internalToken, ten.wsID, ten.ids["crewId"]), ten.wsID, ten.ids["agentId"], run))
	rr := httptest.NewRecorder()
	r.queryHandler.CreateEscalation(rr, req)
	var question struct {
		ID string `json:"escalation_id"`
	}
	if rr.Code != 201 || json.Unmarshal(rr.Body.Bytes(), &question) != nil {
		t.Fatalf("question of %s: %d %s", ten.tag, rr.Code, rr.Body)
	}
	ten.ids["question"] = question.ID
	var card ChatCardResponse
	if err := json.Unmarshal(do("GET", "chats/"+talk+"/decisions/escalation/"+question.ID, "").Body.Bytes(), &card); err != nil || card.Decision == nil {
		t.Fatalf("card of %s: %+v %v", ten.tag, card, err)
	}
	ten.ids["questionVersion"] = card.Decision.Source.Version
	rr = httptest.NewRecorder()
	r.internalProposalCreate(rr, httptest.NewRequest("POST", "/", jsonBody(map[string]any{"workspace_id": ten.wsID, "agent_id": ten.ids["agentId"], "run_id": run, "operation_key": "plan-" + ten.tag, "title": mark,
		"items": []chatentities.ProposalItem{{ID: "a", Title: mark, CrewID: ten.ids["crewId"], Priority: "none", Selected: true}}})))
	var plan ChatCardResponse
	if rr.Code != 201 || json.Unmarshal(rr.Body.Bytes(), &plan) != nil {
		t.Fatalf("plan of %s: %d %s", ten.tag, rr.Code, rr.Body)
	}
	ten.ids["plan"] = plan.Entity.ID

	// Documents: one opened from a file of the chat, one the agent made there,
	// one with a proposal, and two empty pages for a workbook.
	opened := page("opened")
	mustExec(t, db, `INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,attachment_id,source_sha256,application,state,created_by,ready_at) VALUES(?,?,?,?,?,'wordcraft','ready',?,?)`,
		opened, ten.wsID, ten.ids["chatId"], ten.ids["chatFile"], strings.Repeat("1", 64), ten.userID, now)
	made := page("made")
	for _, id := range []string{opened, made} {
		mustExec(t, db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) VALUES(?,?,'wordcraft',?,?,?)`, id, ten.wsID, strings.Repeat("a", 40), sweepEngine, strings.Repeat("c", 64))
	}
	mustExec(t, db, `INSERT INTO craft_agent_created_documents(page_id,workspace_id,run_id,request_id,params_sha256,application,state,created_at,ready_at) VALUES(?,?,?,'made',?,'wordcraft','ready',?,?)`, made, ten.wsID, "madeRun-"+ten.tag, strings.Repeat("2", 64), now, now)
	mustExec(t, db, `INSERT INTO artifact_project_origins(page_id,workspace_id,human_user_id,chat_id,agent_id,message_id,created_at) VALUES(?,?,?,?,?,'m1',?)`, made, ten.wsID, ten.userID, ten.ids["chatId"], ten.ids["agentId"], now)
	letter := page("letter")
	mustExec(t, db, `INSERT INTO documents(workspace_id,page_id,schema_version,snapshot,projection) VALUES(?,?,5,X'01',CAST('{}' AS BLOB))`, ten.wsID, letter)
	ten.ids["letterProposal"] = "proposal-" + ten.tag
	proposals["proposal-"+ten.tag] = letter
	page("second")
	sheet := page("sheet")
	var started struct{ ID string }
	if err := json.Unmarshal(do("POST", "pages/@"+sheet+"/craft/import", "PK").Body.Bytes(), &started); err != nil || started.ID == "" {
		t.Fatalf("import of %s: %+v %v", ten.tag, started, err)
	}
	ten.ids["import"] = started.ID
	for deadline := time.Now().Add(10 * time.Second); strings.Contains(do("GET", "pages/@"+sheet+"/craft/import/"+started.ID, "").Body.String(), `"converting"`); {
		if time.Now().After(deadline) {
			t.Fatal("the import never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A preference, an agent in a group and a stored version of a memory file.
	mustExec(t, db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content) VALUES(?,?,?,'assistant',?)`, "answer-sweep-"+ten.tag, ten.ids["chatId"], ten.ids["agentId"], mark)
	mustExec(t, db, `INSERT INTO message_feedback(id,workspace_id,chat_id,message_id,signal,reason,user_id) VALUES(?,?,?,?,'helpful','Next time, keep answers concise.',?)`,
		"feedback-sweep-"+ten.tag, ten.wsID, ten.ids["chatId"], "answer-sweep-"+ten.tag, ten.userID)
	mustExec(t, db, `UPDATE workspace_conversations SET kind='channel',visibility='public' WHERE id=?`, ten.ids["conversation"])
	mustExec(t, db, `INSERT INTO workspace_conversation_agents(conversation_id,agent_id,joined_by,joined_at) VALUES(?,?,?,?)`, ten.ids["conversation"], ten.ids["agentId"], ten.userID, now)
	ten.ids["memoryPath"], ten.ids["memoryFile"] = "crew:"+ten.ids["crewId"]+"/learned-x.md", filepath.Join(root, "memory-"+ten.tag, "learned-x.md")
	ten.ids["memory"] = seedMemoryVersion(t, db, filepath.Join(root, "blobs"), ten.wsID, ten.ids["memoryPath"], mark+" remembered", ten.ids["agentId"])
}
