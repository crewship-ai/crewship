//go:build !clionly

package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// renewRC5Data makes the dates of the rc.5 backup restored to data lie ahead again.
func renewRC5Data(t *testing.T, data string) {
	t.Helper()
	db, err := database.Open("file:" + filepath.Join(data, "crewship.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	testutil.RenewRC5Backup(t, db.DB)
}

// upgradePerson is one signed-in person of the restored instance.
type upgradePerson struct {
	t      *testing.T
	name   string
	base   string
	client *http.Client

	mu   sync.Mutex
	live strings.Builder // the journal stream
	sock strings.Builder // the shared socket
}

func (p *upgradePerson) do(method, path string, body any) (int, string) {
	p.t.Helper()
	var in io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		in = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(p.t.Context(), method, p.base+path, in)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", p.base)
	resp, err := p.client.Do(req)
	if err != nil {
		p.t.Fatalf("%s %s %s: %v", p.name, method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (p *upgradePerson) signIn(email, password string) {
	p.t.Helper()
	_, raw := p.do(http.MethodGet, "/api/auth/csrf", nil)
	var csrf struct {
		Token string `json:"csrfToken"`
	}
	_ = json.Unmarshal([]byte(raw), &csrf)
	form := url.Values{"email": {email}, "password": {password}, "csrfToken": {csrf.Token}, "json": {"true"}}
	resp, err := p.client.PostForm(p.base+"/api/auth/callback/credentials", form)
	if err != nil {
		p.t.Fatal(err)
	}
	resp.Body.Close()
	if status, body := p.do(http.MethodGet, "/api/v1/workspaces", nil); status != http.StatusOK {
		p.t.Fatalf("%s is not signed in: %d %s", p.name, status, body)
	}
}

// listen keeps everything the person gets live. It reports how the stream answered.
func (p *upgradePerson) listen(workspace string) int {
	p.t.Helper()
	req, _ := http.NewRequestWithContext(p.t.Context(), http.MethodGet, p.base+"/api/v1/journal/stream?workspace_id="+workspace, nil)
	resp, err := (&http.Client{Jar: p.client.Jar}).Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return resp.StatusCode
	}
	p.t.Cleanup(func() { resp.Body.Close() })
	go func() {
		lines := bufio.NewScanner(resp.Body)
		lines.Buffer(nil, 1<<22)
		for lines.Scan() {
			p.mu.Lock()
			p.live.WriteString(lines.Text() + "\n")
			p.mu.Unlock()
		}
	}()
	_, raw := p.do(http.MethodGet, "/api/v1/ws-token", nil)
	var ticket struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal([]byte(raw), &ticket)
	sock, err := cli.NewWSClient(p.base, ticket.Token)
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = sock.Close() })
	if err := sock.Subscribe("journal:" + workspace); err != nil {
		p.t.Fatal(err)
	}
	go func() {
		for {
			m, err := sock.ReadMessage()
			if err != nil {
				return
			}
			p.mu.Lock()
			fmt.Fprintf(&p.sock, "%s %s\n", m.Type, m.Payload)
			p.mu.Unlock()
		}
	}()
	return resp.StatusCode
}

func (p *upgradePerson) heard() (stream, socket string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live.String(), p.sock.String()
}

// An instance the released rc.5 backed up is restored and served by this binary.
// Runs wait in it for an approval: some a person or a schedule started, some an
// automation, of which that version did not store where the event came from. Six
// people look at them in every place, then all of them are approved. What a person
// started is carried out. Of what an automation started nothing leaves, and people
// are told.
func TestAcceptance_UpgradeFromRC5(t *testing.T) {
	var mu sync.Mutex
	var received []string
	// The address is part of the backup.
	listener, err := net.Listen("tcp", "127.0.0.1:47811")
	if err != nil {
		t.Fatalf("the backup sends to this address: %v", err)
	}
	receiver := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		received = append(received, r.URL.Path+" "+string(body))
	})}
	go func() { _ = receiver.Serve(listener) }()
	defer receiver.Close()

	binary := buildCrewshipBinary(t)
	root := t.TempDir()
	data := filepath.Join(root, "data")
	fixtures, err := filepath.Abs(filepath.Join("..", "..", "internal", "backup", "testdata"))
	if err != nil {
		t.Fatal(err)
	}
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "CREWSHIP_") && key != "DATABASE_URL" && key != "NEXTAUTH_SECRET" && !strings.HasPrefix(key, "ENCRYPTION_KEY") && key != "HOME" {
			env = append(env, entry)
		}
	}
	env = append(env, "HOME="+root, "NO_COLOR=1")
	restore := exec.Command(binary, "recover", "--bundle", filepath.Join(fixtures, "rc5", "instance.tar.zst"), "--identity", filepath.Join(fixtures, "compat", "TEST-ONLY-age-identity.txt"), "--data-dir", data)
	restore.Env = env
	if out, err := restore.CombinedOutput(); err != nil {
		// Exit code 2 is a usable restore with listed gaps.
		if exit := (*exec.ExitError)(nil); !asExit(err, &exit) || !strings.Contains(string(out), "partial") {
			t.Fatalf("recover: %v\n%s", err, out)
		}
	}
	renewRC5Data(t, data)

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	logFile, err := os.Create(filepath.Join(root, "server.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	server := exec.CommandContext(ctx, binary, "start", "--no-docker", "--data-dir", data)
	server.Dir, server.Stdout, server.Stderr = root, logFile, logFile
	server.Env = append(env, "CREWSHIP_HOME="+data, "CREWSHIP_HOST=127.0.0.1", fmt.Sprintf("CREWSHIP_PORT=%d", port), "CREWSHIP_ENV=dev", "CREWSHIP_SKIP_SIDECAR=1")
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = server.Process.Kill()
		_ = server.Wait()
		if t.Failed() {
			raw, _ := os.ReadFile(logFile.Name())
			t.Logf("server log:\n%s", raw[max(0, len(raw)-6000):])
		}
	}()
	until := func(what string, limit time.Duration, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(limit); !done(); time.Sleep(200 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not happen in %s", what, limit)
			}
		}
	}
	until("server start", 90*time.Second, func() bool {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil && resp.StatusCode == http.StatusOK
	})

	people := map[string]*upgradePerson{}
	person := func(name string) *upgradePerson {
		jar, _ := cookiejar.New(nil)
		people[name] = &upgradePerson{t: t, name: name, base: base, client: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
		return people[name]
	}
	person("OWNER").signIn("demo@crewship.ai", "password123")
	for _, role := range []string{"ADMIN", "MANAGER", "MEMBER", "VIEWER"} {
		person(role).signIn(strings.ToLower(role)+"-baseline@crewship.local", "rbac-demo-1234")
	}
	owner := people["OWNER"]
	object := func(p *upgradePerson, path string, out any) {
		t.Helper()
		status, raw := p.do(http.MethodGet, path, nil)
		if status != http.StatusOK {
			t.Fatalf("%s GET %s: %d %s", p.name, path, status, raw)
		}
		if err := json.Unmarshal([]byte(raw), out); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
	}
	var workspaces []struct {
		ID string `json:"id"`
	}
	object(owner, "/api/v1/workspaces", &workspaces)
	ws := workspaces[0].ID
	in := "/api/v1/workspaces/" + ws

	status, raw := owner.do(http.MethodPost, in+"/members/provision", map[string]any{"email": "guest@example.invalid", "full_name": "Guest", "role": "MEMBER", "create_only": true, "access_mode": "restricted", "rights": []any{}})
	var invited struct {
		SetupURL string `json:"setup_url"`
	}
	_ = json.Unmarshal([]byte(raw), &invited)
	setup, err := url.Parse(invited.SetupURL)
	if err != nil || setup.Query().Get("token") == "" {
		t.Fatalf("guest account: %d %s", status, raw)
	}
	const guestPassword = "Guest-Of-The-Test-1"
	guest := person("guest")
	if status, raw := guest.do(http.MethodPost, "/api/v1/auth/reset", map[string]any{"token": setup.Query().Get("token"), "new_password": guestPassword}); status >= 300 {
		t.Fatalf("guest password: %d %s", status, raw)
	}
	guest.signIn("guest@example.invalid", guestPassword)

	type run struct{ id, slug, via, token string }
	var waiting []struct {
		Token string `json:"token"`
		Run   string `json:"pipeline_run_id"`
	}
	object(owner, in+"/pipelines/waitpoints", &waiting)
	var runs []run
	for _, w := range waiting {
		var r struct {
			Slug string `json:"pipeline_slug"`
			Via  string `json:"triggered_via"`
		}
		object(owner, in+"/pipeline-runs/"+w.Run, &r)
		runs = append(runs, run{w.Run, r.Slug, r.Via, w.Token})
		t.Logf("waiting: %s %s started via %s", w.Run, r.Slug, r.Via)
	}
	for _, want := range []string{"late-delivery-refund manual", "overdue-invoice-reminders schedule", "late-delivery-refund automation",
		"supplier-call manual", "supplier-issue manual", "supplier-notice manual", "supplier-call automation", "supplier-issue automation", "supplier-notice automation"} {
		found := false
		for _, r := range runs {
			found = found || r.slug+" "+r.via == want
		}
		if !found {
			t.Fatalf("the backup has no waiting run %q", want)
		}
	}
	unknown := func(r run) bool { return r.via == "automation" }
	oversees := map[string]bool{"OWNER": true, "ADMIN": true, "MANAGER": true}
	roles := []string{"OWNER", "ADMIN", "MANAGER", "MEMBER", "VIEWER", "guest"}

	for _, role := range roles {
		if got, want := people[role].listen(ws), http.StatusOK; role == "guest" && got == want || role != "guest" && got != want {
			t.Errorf("%s opens the live journal: %d", role, got)
		}
	}

	look := func(when string) {
		t.Helper()
		for _, role := range roles {
			p := people[role]
			lists := map[string]string{}
			for _, path := range []string{in + "/pipeline-runs?limit=200", in + "/pipelines/waitpoints", "/api/v1/journal?limit=200&q=EVENT-&workspace_id=" + ws, "/api/v1/journal?limit=200&workspace_id=" + ws, "/api/v1/inbox?limit=100&workspace_id=" + ws} {
				status, body := p.do(http.MethodGet, path, nil)
				if role == "guest" {
					if status == http.StatusOK && (strings.Contains(body, "PERSON-") || strings.Contains(body, "EVENT-")) {
						t.Errorf("%s: a guest reads %s: %s", when, path, body)
					}
					continue
				}
				if status != http.StatusOK {
					t.Errorf("%s: %s GET %s: %d", when, role, path, status)
				}
				lists[path] = body
				if !oversees[role] && strings.Contains(body, "EVENT-") {
					t.Errorf("%s: %s sees the values of an automation of unknown origin in %s", when, role, path)
				}
			}
			for _, r := range runs {
				status, body := p.do(http.MethodGet, in+"/pipeline-runs/"+r.id, nil)
				logStatus, logs := p.do(http.MethodGet, in+"/pipeline-runs/"+r.id+"/logs", nil)
				reads := role != "guest" && (oversees[role] || !unknown(r))
				t.Logf("%-22s %-8s %-26s %-10s run %d, journal of the run %d", when, role, r.slug, r.via, status, logStatus)
				if (status == http.StatusOK) != reads {
					t.Errorf("%s: %s reads %s started via %s: %d, want %v", when, role, r.slug, r.via, status, reads)
				}
				if !reads && (strings.Contains(body+logs, "EVENT-") || strings.Contains(body+logs, "Ava Novak")) {
					t.Errorf("%s: %s gets text of %s started via %s", when, role, r.slug, r.via)
				}
				if role != "guest" && strings.Contains(lists[in+"/pipeline-runs?limit=200"], r.id) != reads {
					t.Errorf("%s: %s has %s started via %s in the list = %v, want %v", when, role, r.slug, r.via, !reads, reads)
				}
			}
		}
	}
	look("before")

	// What the approved steps did, counted in the database.
	// The data directory also holds state.db, which is not this database.
	database := filepath.Join(data, "crewship.db")
	if _, err := os.Stat(database); err != nil {
		t.Fatal(err)
	}
	number := func(query string, args ...any) (n int) {
		t.Helper()
		db, err := sql.Open("sqlite", "file:"+database+"?mode=ro&_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	const notices, filedIssues = `SELECT count(*) FROM inbox_items WHERE kind='message' AND title=?`, `SELECT count(*) FROM missions WHERE title=?`
	effects := []struct {
		what, query, title string
		want, before       int
	}{
		{"reminder notice of the schedule", notices, "Payment reminders sent", 1, 0},
		{"notice of a person's run", notices, "PERSON-supplier-notice", 1, 0},
		{"issue of a person's run", filedIssues, "PERSON-supplier-issue", 1, 0},
		{"notice of an automation", notices, "EVENT-supplier-notice", 0, 0},
		{"issue of an automation", filedIssues, "EVENT-supplier-issue", 0, 0},
	}
	for i := range effects {
		effects[i].before = number(effects[i].query, effects[i].title)
	}
	// The step after the approval, by routine.
	acts := map[string]string{"late-delivery-refund": "done", "overdue-invoice-reminders": "sent", "supplier-call": "act", "supplier-issue": "act", "supplier-notice": "act"}
	once := func(when string) {
		t.Helper()
		for _, e := range effects {
			got := number(e.query, e.title) - e.before
			t.Logf("%s: %s: %d", when, e.what, got)
			if got != e.want {
				t.Errorf("%s: %s: %d times, want %d", when, e.what, got, e.want)
			}
		}
		for _, r := range runs {
			step := acts[r.slug]
			if step == "" {
				t.Fatalf("no step is known for %s", r.slug)
			}
			begun := number(`SELECT count(*) FROM pipeline_step_executions WHERE run_id=? AND step_id=?`, r.id, step)
			other := number(`SELECT count(*) FROM (SELECT 1 FROM pipeline_step_executions WHERE run_id=? AND kind<>'wait' GROUP BY execution_path HAVING count(*)>1)`, r.id)
			t.Logf("%s: %s via %s: step %s began %d times", when, r.slug, r.via, step, begun)
			if begun != 1 || other != 0 {
				t.Errorf("%s: %s via %s: step %s began %d times, want once, and %d steps began again", when, r.slug, r.via, step, begun, other)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		// This version refuses to call this computer, so nothing may arrive here.
		// TestWaitingCallsOfAnRC5Backup counts a call that is allowed.
		if len(received) != 0 {
			t.Errorf("%s: calls arrived: %q", when, received)
		}
	}
	for _, r := range runs {
		if n := number(`SELECT count(*) FROM pipeline_step_executions WHERE run_id=? AND step_id=?`, r.id, acts[r.slug]); n != 0 {
			t.Fatalf("%s via %s already began its step %d times", r.slug, r.via, n)
		}
	}

	// Reading is all a manager gets, and the others not even that. The demo routines
	// ask with a form; without its action every approval is refused.
	approval := map[string]any{"approved": true, "action_id": "approve", "data": map[string]any{}}
	for _, r := range runs {
		if !unknown(r) {
			continue
		}
		for _, role := range []string{"MANAGER", "MEMBER", "VIEWER", "guest"} {
			if status, _ := people[role].do(http.MethodPost, in+"/pipeline-runs/"+r.id+"/replay", map[string]any{}); status < 400 {
				t.Errorf("%s repeats %s: %d", role, r.slug, status)
			}
			if role != "MANAGER" {
				if status, _ := people[role].do(http.MethodPost, in+"/pipelines/waitpoints/"+r.token+"/approve", approval); status < 400 {
					t.Errorf("%s approves %s: %d", role, r.slug, status)
				}
			}
		}
	}

	// The report of a run takes the text from the same place.
	for _, role := range []string{"MANAGER", "MEMBER"} {
		_, raw := people[role].do(http.MethodPost, "/api/v1/auth/cli-token", map[string]any{"name": "export"})
		var made struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal([]byte(raw), &made)
		for _, r := range runs {
			if r.slug != "supplier-issue" {
				continue
			}
			cmd := exec.Command(binary, "--server", base, "--workspace", ws, "routine", "report", r.id)
			cmd.Env = append(env, "CREWSHIP_TOKEN="+made.Token)
			out, err := cmd.CombinedOutput()
			t.Logf("report for %s, %s: %v, %d bytes", role, r.via, err, len(out))
			mark := "PERSON-"
			if unknown(r) {
				mark = "EVENT-"
			}
			reads := role == "MANAGER" || !unknown(r)
			if (err == nil) != reads || strings.Contains(string(out), mark) != reads {
				t.Errorf("%s reports a run started via %s: %v, with its values %v, want %v: %.300s", role, r.via, err, strings.Contains(string(out), mark), reads, out)
			}
		}
	}

	// Whoever approves is told that the run waits, in the answer and in the CLI.
	_, raw = owner.do(http.MethodPost, "/api/v1/auth/cli-token", map[string]any{"name": "approve"})
	var cliToken struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal([]byte(raw), &cliToken)
	for i, r := range runs {
		if i == 0 {
			cmd := exec.Command(binary, "--server", base, "--workspace", ws, "routine", "waitpoints", "approve", r.token, "--action", "approve")
			cmd.Env = append(env, "CREWSHIP_TOKEN="+cliToken.Token)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "Approved. Waiting for an administrator to resume the queue.") {
				t.Fatalf("the CLI approves %s: %v\n%s", r.slug, err, out)
			}
			continue
		}
		by := owner
		if unknown(r) {
			by = people["MANAGER"]
		}
		status, raw := by.do(http.MethodPost, in+"/pipelines/waitpoints/"+r.token+"/approve", approval)
		if status >= 300 {
			t.Fatalf("%s approves %s started via %s: %d %s", by.name, r.slug, r.via, status, raw)
		}
		if !strings.Contains(raw, `"queue_paused":true`) {
			t.Errorf("%s is not told that %s waits for the queue: %s", by.name, r.slug, raw)
		}
	}
	// The recovery left the queue on hold. The decisions are saved, but no run
	// continues before the hold ends.
	time.Sleep(12 * time.Second)
	for _, r := range runs {
		var now struct {
			Status string `json:"status"`
		}
		object(owner, in+"/pipeline-runs/"+r.id, &now)
		if !strings.EqualFold(now.Status, "waiting") {
			t.Errorf("%s started via %s is %s while the queue is on hold, want waiting", r.slug, r.via, now.Status)
		}
	}
	_, undecided := owner.do(http.MethodGet, in+"/pipelines/waitpoints", nil)
	for _, r := range runs {
		if strings.Contains(undecided, r.token) {
			t.Errorf("the decision about %s started via %s was not saved", r.slug, r.via)
		}
	}
	mu.Lock()
	early := strings.Join(received, "\n")
	mu.Unlock()
	_, filed := owner.do(http.MethodGet, "/api/v1/issues?limit=200&workspace_id="+ws, nil)
	if done := early + filed; strings.Contains(done, "PERSON-") || strings.Contains(done, "EVENT-") {
		t.Errorf("a run did something while the queue was on hold: received %q", early)
	}
	if status, raw := owner.do(http.MethodPost, "/api/v1/admin/instance/holds/resume", map[string]any{"key": "queue"}); status != http.StatusOK {
		t.Fatalf("resume the queue: %d %s", status, raw)
	}
	ended := map[string]string{}
	for _, r := range runs {
		until(r.slug+" via "+r.via+" to end", 60*time.Second, func() bool {
			var now struct {
				Status string `json:"status"`
				Error  string `json:"error_message"`
			}
			object(owner, in+"/pipeline-runs/"+r.id, &now)
			ended[r.slug+" "+r.via] = now.Status + " " + now.Error
			return now.Status == "completed" || now.Status == "failed"
		})
		t.Logf("ended: %s via %s: %s", r.slug, r.via, ended[r.slug+" "+r.via])
	}

	// Proof that these actions work here: what a person started arrived.
	arrived := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(received, "\n")
	}
	// A server refuses to call this computer; TestWaitingCallsOfAnRC5Backup does.
	until("the notice of a person's run", 60*time.Second, func() bool {
		_, box := owner.do(http.MethodGet, "/api/v1/inbox?limit=100&workspace_id="+ws, nil)
		return strings.Contains(box, "PERSON-supplier-notice")
	})
	_, issues := owner.do(http.MethodGet, "/api/v1/issues?limit=200&workspace_id="+ws, nil)
	if !strings.Contains(issues, "PERSON-supplier-issue") {
		t.Errorf("a person's run filed no issue: %s", ended["supplier-issue manual"])
	}
	// And nothing of the automations did, also a while later.
	time.Sleep(10 * time.Second)
	if got := arrived(); strings.Contains(got, "EVENT-") || strings.Contains(got, "/call") && !strings.Contains(got, "PERSON-supplier-call") {
		t.Errorf("a run of unknown origin sent: %s", got)
	}
	t.Logf("received: %s", arrived())
	if _, issues = owner.do(http.MethodGet, "/api/v1/issues?limit=200&workspace_id="+ws, nil); strings.Contains(issues, "EVENT-") {
		t.Error("a run of unknown origin filed an issue")
	}
	for _, slug := range []string{"supplier-call", "supplier-issue"} {
		if got := ended[slug+" automation"]; !strings.HasPrefix(got, "failed ") || strings.Contains(got, "EVENT-") || strings.Contains(got, "127.0.0.1") {
			t.Errorf("%s started by an automation ended: %s", slug, got)
		}
	}
	for _, role := range []string{"OWNER", "ADMIN", "MANAGER"} {
		_, box := people[role].do(http.MethodGet, "/api/v1/inbox?limit=100&workspace_id="+ws, nil)
		if n := strings.Count(box, `"approved_not_sent"`); n < 2 || !strings.Contains(box, "was not carried out") {
			t.Errorf("%s was told %d times that a step was not carried out, want 2", role, n)
		}
	}
	once("after the queue was resumed")
	look("after")

	for _, role := range roles {
		stream, socket := people[role].heard()
		if role != "guest" && (stream == "" || socket == "") {
			t.Errorf("%s got nothing live: stream %d, socket %d bytes", role, len(stream), len(socket))
		}
		if strings.Contains(stream, "EVENT-") != oversees[role] {
			t.Errorf("%s gets the values of an automation of unknown origin in the stream = %v, want %v", role, !oversees[role], oversees[role])
		}
		// The socket is shared by the workspace, so nobody gets them there.
		if strings.Contains(socket, "EVENT-") {
			t.Errorf("%s gets the values of an automation of unknown origin on the socket", role)
		}
	}

	// Whoever read those runs through a role is on record, without their text.
	_, audit := owner.do(http.MethodGet, "/api/v1/audit?limit=200&action=run.oversight_read&workspace_id="+ws, nil)
	if !strings.Contains(audit, "run.oversight_read") || strings.Contains(audit, "EVENT-") {
		t.Errorf("record of reading through a role: %.600s", audit)
	}

	// A restart looks for unfinished runs. These are done and must stay so.
	_ = server.Process.Signal(os.Interrupt)
	_ = server.Wait()
	again := exec.CommandContext(ctx, binary, "start", "--no-docker", "--data-dir", data)
	again.Dir, again.Env, again.Stdout, again.Stderr = server.Dir, server.Env, logFile, logFile
	server = again
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	until("the second server start", 90*time.Second, func() bool {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil && resp.StatusCode == http.StatusOK
	})
	time.Sleep(20 * time.Second)
	once("after a restart")
}

func asExit(err error, target **exec.ExitError) bool {
	exit, ok := err.(*exec.ExitError)
	*target = exit
	return ok
}
