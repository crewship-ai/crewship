package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// secretLinks is everything of one workspace that a stranger enters with a
// secret and no sign-in.
type secretLinks struct {
	page, pageID, password, open string
	webhook, github, signing     string
	callback, panel, share, chat string
}

// A secret opens what it was made for. With a working secret of their own, a
// holder reaches nothing of another workspace: not with its public ids in the
// place of the secret, and not with its address and their own key.
func TestSecretLinksOfAnotherWorkspace(t *testing.T) {
	ensureEncryptionKey(t)
	root := t.TempDir()
	db := sweepDB(t, root)
	a, b := fenceSeedTenant(t, db, "a"), fenceSeedTenant(t, db, "b")
	sweepSeed(t, db, root, a)
	sweepSeed(t, db, root, b)
	r := sweepRouter(t, db, root)

	send := func(method, path, body string, header map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range header {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}
	issue := func(ten *fenceTenant) secretLinks {
		t.Helper()
		made := func(path, body string) map[string]any {
			t.Helper()
			rr := send("POST", path+"?workspace_id="+ten.wsID, body, map[string]string{"Authorization": "Bearer " + ten.token})
			var out map[string]any
			if rr.Code/100 != 2 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
				t.Fatalf("%s: %d %s", path, rr.Code, fenceTrim(rr.Body.String()))
			}
			return out
		}
		secret := func(out map[string]any) string {
			t.Helper()
			if token, _ := out["token"].(string); token != "" {
				return token
			}
			t.Fatalf("no token in %v", out)
			return ""
		}
		var crew string
		if err := db.QueryRow(`SELECT slug FROM crews WHERE id=?`, ten.ids["crewId"]).Scan(&crew); err != nil {
			t.Fatal(err)
		}
		mark := "FENCEMARK-" + strings.ToUpper(ten.tag)
		page := "links-" + ten.tag
		made("pages", `{"slug":"`+page+`","name":"`+mark+`","panels":[{"id":"cron","schema":"status.v1","title":"`+mark+`","owner":"crew/`+crew+`","producer":"script/x.sh","sla_seconds":3600,"span":6,"public":true}]}`)
		l := secretLinks{password: "open-" + ten.tag + "-sesame", signing: strings.Repeat(ten.tag, 64), pageID: page}
		l.page = secret(made("pages/"+page+"/public", `{"password":"`+l.password+`"}`))
		free := `{"slug":"free-` + ten.tag + `","name":"` + mark + `","panels":[{"id":"cron","schema":"status.v1","title":"` + mark + `","owner":"crew/` + crew + `","producer":"script/x.sh","sla_seconds":3600,"span":6,"public":true}]}`
		made("pages", free)
		l.open = secret(made("pages/free-"+ten.tag+"/public", `{}`))
		l.panel = secret(made("pages/"+page+"/webhooks", `{"panel":"cron","name":"box"}`))
		hooks := "workspaces/" + ten.wsID + "/pipeline-webhooks"
		l.webhook = secret(made(hooks, `{"name":"plain","target_pipeline_id":"`+ten.ids["pipelineId"]+`","signing_secret":"`+l.signing+`"}`))
		l.github = secret(made(hooks, `{"name":"github","ingress_profile":"github","target_pipeline_id":"`+ten.ids["pipelineId"]+`","signing_secret":"`+l.signing+`"}`))
		url, _ := made("workspaces/"+ten.wsID+"/pipelines/waitpoints/"+ten.ids["waitpoint"]+"/callback-token", `{}`)["callback_url"].(string)
		l.callback = url[strings.LastIndex(url, "/")+1:]
		share := made("agents/"+ten.ids["agentId"]+"/chats/"+ten.ids["chatId"]+"/shares", `{}`)
		l.chat = secret(share)
		grant, _ := share["share"].(map[string]any)
		l.share, _ = grant["id"].(string)
		if l.callback == "" || l.share == "" {
			t.Fatalf("links of %s: %+v", ten.tag, share)
		}
		return l
	}
	mine, theirs := issue(a), issue(b)

	sign := func(key, body string) string {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(body))
		return hex.EncodeToString(mac.Sum(nil))
	}
	const event, status = `{"zen":"x"}`, `{"items":[{"name":"nightly","state":"ok"}]}`
	plain := func(token, key string) *httptest.ResponseRecorder {
		return send("POST", "webhooks/"+token, event, map[string]string{"X-Crewship-Signature": sign(key, event)})
	}
	github := func(token, key string) *httptest.ResponseRecorder {
		return send("POST", "webhooks/"+token+"/github-pull-request", event, map[string]string{
			"X-Hub-Signature-256": "sha256=" + sign(key, event), "X-GitHub-Event": "ping", "X-GitHub-Delivery": "d-1"})
	}
	chat := func(share, token string) *httptest.ResponseRecorder {
		return send("GET", "shared-chats/"+share+"/messages", "", map[string]string{"Authorization": "Bearer " + token})
	}
	unlock := func(token, password string) *httptest.ResponseRecorder {
		return send("POST", "public/pages/"+token+"/unlock", `{"password":"`+password+`"}`, nil)
	}

	before := sweepSnapshot(t, db, "b")
	refused := func(what string, rr *httptest.ResponseRecorder, want ...int) {
		t.Helper()
		ok := false
		for _, code := range want {
			ok = ok || rr.Code == code
		}
		if !ok || strings.Contains(rr.Body.String(), "FENCEMARK-B") {
			t.Errorf("%s: %d %s", what, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
	refused("their webhook, my key", plain(theirs.webhook, mine.signing), 401)
	refused("their webhook id as the secret", plain(b.ids["webhookId"], mine.signing), 404)
	refused("their GitHub webhook, my key", github(theirs.github, mine.signing), 401)
	refused("their webhook id as the GitHub secret", github(b.ids["webhookId"], mine.signing), 404)
	refused("their waitpoint id as the secret", send("POST", "waitpoint-tokens/"+b.ids["waitpoint"], `{"approved":true}`, nil), 404, 409)
	refused("their panel webhook id as the secret", send("POST", "page-webhooks/"+b.ids["pageWebhook"], status, nil), 404)
	refused("their panel as the secret", send("POST", "page-webhooks/panel-b", status, nil), 404)
	refused("their page as the secret", send("GET", "public/pages/"+theirs.pageID, "", nil), 404)
	refused("their link id as the secret", send("GET", "public/pages/"+b.ids["publicToken"], "", nil), 404)
	refused("their page, my password", unlock(theirs.page, mine.password), 401)
	refused("their page id, my password", unlock(theirs.pageID, mine.password), 401, 404)
	refused("their chat, my key", chat(theirs.share, mine.chat), 404)

	// My own secrets work, and nothing of theirs moves when they do.
	works := func(who string, l secretLinks, ten *fenceTenant) {
		t.Helper()
		if rr := plain(l.webhook, l.signing); rr.Code/100 != 2 {
			t.Errorf("%s webhook: %d %s", who, rr.Code, fenceTrim(rr.Body.String()))
		}
		if rr := github(l.github, l.signing); rr.Code != 200 {
			t.Errorf("%s GitHub webhook: %d %s", who, rr.Code, fenceTrim(rr.Body.String()))
		}
		if rr := send("POST", "page-webhooks/"+l.panel, status, nil); rr.Code != 200 {
			t.Errorf("%s panel webhook: %d %s", who, rr.Code, fenceTrim(rr.Body.String()))
		}
		if rr := send("GET", "public/pages/"+l.open, "", nil); rr.Code != 200 || !strings.Contains(rr.Body.String(), "FENCEMARK-"+strings.ToUpper(ten.tag)) {
			t.Errorf("%s page without a password: %d %s", who, rr.Code, fenceTrim(rr.Body.String()))
		}
		if rr := unlock(l.page, l.password); rr.Code != 200 || !strings.Contains(rr.Body.String(), "FENCEMARK-"+strings.ToUpper(ten.tag)) {
			t.Errorf("%s page: %d %s", who, rr.Code, fenceTrim(rr.Body.String()))
		}
		if rr := send("POST", "waitpoint-tokens/"+l.callback, `{"approved":true}`, nil); rr.Code != 200 {
			t.Errorf("%s callback: %d %s", who, rr.Code, fenceTrim(rr.Body.String()))
		}
		// No chat store runs here: past the key the answer is that it is away.
		if rr := chat(l.share, l.chat); rr.Code != http.StatusServiceUnavailable && rr.Code != http.StatusBadGateway {
			t.Errorf("%s chat: %d %s", who, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
	works("my", mine, a)
	after := sweepSnapshot(t, db, "b")
	for table, rows := range before {
		if rows != after[table] {
			t.Errorf("%s of the other workspace changed\n- %s\n+ %s", table, fenceTrim(rows), fenceTrim(after[table]))
		}
	}
	works("their", theirs, b)
}
