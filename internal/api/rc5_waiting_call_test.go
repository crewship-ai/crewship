package api

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/policy"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// Runs of two routines wait in a backup the released rc.5 made, and an approval
// lets one call an address and the other file an issue. The run a person started
// does it. The one an automation started does not, because that version did not store what its event
// was, and people are told. A server refuses to call this computer, so the
// executor of the test may.
func TestWaitingCallsOfAnRC5Backup(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:47811")
	if err != nil {
		t.Fatalf("the backup calls this address: %v", err)
	}
	var mu sync.Mutex
	var got []string
	outside := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.URL.Path+" "+string(body))
	})}
	go func() { _ = outside.Serve(listener) }()
	defer outside.Close()

	fixtures, err := filepath.Abs(filepath.Join("..", "backup", "testdata"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := os.Open(filepath.Join(fixtures, "compat", "TEST-ONLY-age-identity.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer key.Close()
	identities, err := age.ParseIdentities(key)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: filepath.Join(fixtures, "rc5", "instance.tar.zst"), Identities: identities, DataDir: filepath.Join(t.TempDir(), "recovered"), Actor: "test"})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := database.Open("file:" + rep.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	db := opened.DB
	testutil.RenewRC5Backup(t, db)
	waits := pipeline.NewSQLWaitpointStore(db)
	h := NewPipelineHandler(db, newTestLogger(), &toldAgents{}, nil)
	h.SetRunStore(pipeline.NewRunStore(db))
	h.SetWaitpointStore(waits)
	issues := NewInternalIssueHandler(db, nil, newTestLogger())
	host := NewInternalHandler(db, "step-host", newTestLogger())
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/internal/issues", host.requireInternal(withHostChatOrigin(withRoutineStepEffect(db, "issue.create", http.HandlerFunc(issues.Create)))))
	inside := httptest.NewServer(mux)
	defer inside.Close()
	h.SetCrewshipActions(newCrewshipActions(inside.URL, "step-host", policy.NewResolver(db), db, newTestLogger()))
	exec := h.newExecutor()
	exec.SetAllowPrivateHTTPForTesting(true)
	var owner string
	if err := db.QueryRow(`SELECT id FROM users WHERE email='demo@crewship.ai'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}

	// The network rule of the crew lets both runs call, so it stops neither.
	if _, err := db.Exec(`UPDATE crews SET allowed_domains=?1,network_runtime_domains=?1`, `["127.0.0.1","127.0.0.1:47811"]`); err != nil {
		t.Fatal(err)
	}

	seen := 0
	for _, c := range []struct{ slug, via, want string }{
		{"supplier-call", "automation", "failed"}, {"supplier-call", "manual", "completed"},
		{"supplier-issue", "automation", "failed"}, {"supplier-issue", "manual", "completed"},
	} {
		via, want := c.slug+" "+c.via, c.want
		var run, token, ws string
		if err := db.QueryRow(`SELECT r.id,w.token,r.workspace_id FROM pipeline_runs r JOIN pipeline_waitpoints w ON w.pipeline_run_id=r.id
			WHERE r.pipeline_slug=? AND r.triggered_via=? AND r.status='waiting' AND w.status='pending'`, c.slug, c.via).Scan(&run, &token, &ws); err != nil {
			t.Fatalf("%s: %v", via, err)
		}
		if err := waits.Decide(t.Context(), ws, token, true, pipeline.WaitpointDecider{Kind: pipeline.DeciderUser, ID: owner}, ""); err != nil {
			t.Fatal(err)
		}
		exec.ResumeAfterApproval(run, newTestLogger())
		var status, reason string
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline) && status != "completed" && status != "failed"; time.Sleep(20 * time.Millisecond) {
			if err := db.QueryRow(`SELECT status,COALESCE(error_message,'') FROM pipeline_runs WHERE id=?`, run).Scan(&status, &reason); err != nil {
				t.Fatal(err)
			}
		}
		var told int
		if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE workspace_id=? AND target_user_id=? AND json_extract(payload_json,'$.subkind')=?`, ws, owner, pipeline.NotSentSubkind).Scan(&told); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %s %s, told %d times", via, status, reason, told)
		if c.via == "automation" {
			seen++
		}
		if status != want || told != seen {
			t.Errorf("%s: %s %q, told %d times", via, status, reason, told)
		}
	}
	// An answer that comes after the deadline is refused, and nothing goes on.
	var lateRun, lateToken, lateWorkspace string
	if err := db.QueryRow(`SELECT r.id,w.token,r.workspace_id FROM pipeline_runs r JOIN pipeline_waitpoints w ON w.pipeline_run_id=r.id
		WHERE r.pipeline_slug='supplier-notice' AND r.triggered_via='manual' AND w.status='pending'`).Scan(&lateRun, &lateToken, &lateWorkspace); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE pipeline_waitpoints SET timeout_at=strftime('%Y-%m-%dT%H:%M:%fZ','now','-1 minute') WHERE token=?`, lateToken); err != nil {
		t.Fatal(err)
	}
	if err := waits.Decide(t.Context(), lateWorkspace, lateToken, true, pipeline.WaitpointDecider{Kind: pipeline.DeciderUser, ID: owner}, ""); !errors.Is(err, pipeline.ErrAlreadyDecided) {
		t.Errorf("a late approval: %v, want it refused", err)
	}
	var lateStatus, lateWait string
	if err := db.QueryRow(`SELECT r.status,w.status FROM pipeline_runs r JOIN pipeline_waitpoints w ON w.pipeline_run_id=r.id WHERE r.id=?`, lateRun).Scan(&lateStatus, &lateWait); err != nil || lateWait != "timed_out" || lateStatus == "completed" {
		t.Errorf("after a late approval the run is %q and its step %q: %v", lateStatus, lateWait, err)
	}
	var filed string
	if err := db.QueryRow(`SELECT COALESCE(group_concat(title),'') FROM missions WHERE title LIKE '%supplier-issue%'`).Scan(&filed); err != nil || filed != "PERSON-supplier-issue" {
		t.Errorf("issues filed: %q %v, want the one of the person's run alone", filed, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || !strings.Contains(got[0], "PERSON-supplier-call") {
		t.Errorf("received %q, want the call of the person's run alone", got)
	}
}
