package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// docRig is one workspace with a crew and a fake for every dependency the
// doctor reads that a unit test cannot stand up (a runtime, disks).
type docRig struct {
	db             *sql.DB
	user, ws, crew string
	h              *DoctorHandler
	now            time.Time
}

type fakeCrewLister struct{ states map[string]string }

func (f fakeCrewLister) ListCrewContainers(_ context.Context, crewID, _ string) ([]provider.CrewContainerInfo, error) {
	st, ok := f.states[crewID]
	if !ok {
		return nil, nil
	}
	return []provider.CrewContainerInfo{{Kind: provider.CrewContainerKindCrew, State: st}}, nil
}

func newDocRig(t *testing.T) *docRig {
	t.Helper()
	db := setupTestDB(t)
	t.Cleanup(func() { db.Close() })
	ensureEncryptionKey(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	r := &docRig{db: db, user: user, ws: ws, crew: "doc-crew", now: time.Now()}
	execOrFatal(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES (?, ?, 'Docs', 'docs')`, r.crew, ws)
	r.h = &DoctorHandler{
		db: db, logger: newTestLogger(),
		version:     func() string { return "test" },
		hasRuntime:  func() bool { return true },
		runtimeName: func() string { return "the test runtime" },
		pingRuntime: func(context.Context) error { return nil },
		dataDir:     func() (string, error) { return "/data", nil },
		diskUsage: func(string) (diskusage.Stats, error) {
			return diskusage.Stats{TotalBytes: 100 << 30, FreeBytes: 50 << 30}, nil
		},
		imageUsage: func(context.Context) (diskusage.Stats, error) {
			return diskusage.Stats{TotalBytes: 100 << 30, FreeBytes: 40 << 30}, nil
		},
		crewLister:  func() provider.CrewContainerLister { return fakeCrewLister{} },
		resealCount: func() int { return 0 },
		resealFor:   func(string) bool { return false },
		isInstance:  func(*http.Request) bool { return false },
		now:         func() time.Time { return r.now },
	}
	return r
}

func (r *docRig) get(t *testing.T, role string) (doctorResponse, string) {
	t.Helper()
	req := withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/doctor", nil), r.user, r.ws, role)
	w := httptest.NewRecorder()
	r.h.Get(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("doctor: %d %s", w.Code, w.Body.String())
	}
	var out doctorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out, w.Body.String()
}

func findCheck(t *testing.T, out doctorResponse, code string) doctorCheck {
	t.Helper()
	for _, c := range out.Checks {
		if c.Code == code {
			return c
		}
	}
	t.Fatalf("no %s check in %+v", code, out.Checks)
	return doctorCheck{}
}

// A healthy workspace: every workspace check passes, and a workspace
// OWNER who does not administer the instance sees no instance check.
func TestDoctor_HealthyWorkspaceForAnOwner(t *testing.T) {
	r := newDocRig(t)
	out, _ := r.get(t, "OWNER")
	if out.Schema != 1 || out.WorkspaceID != r.ws {
		t.Fatalf("envelope = %+v", out)
	}
	for _, c := range out.Checks {
		if c.Scope != "workspace" {
			t.Fatalf("a workspace owner got an instance check: %+v", c)
		}
		if c.Status == doctorFail || c.Status == doctorWarn {
			t.Fatalf("a healthy workspace reports %+v", c)
		}
	}
	for _, code := range []string{"WORK_OK", "AGENT_STATE_OK", "MODEL_CREDENTIALS_OK", "NETWORK_REQUESTS_OK", "AUDIT_RESEAL_OK", "CREW_CONTAINERS_OK"} {
		findCheck(t, out, code)
	}
	if out.Failed != 0 || out.Warned != 0 {
		t.Fatalf("counters = %d/%d", out.Failed, out.Warned)
	}
}

// Below ADMIN the handler answers nothing about the workspace (the route's
// gate refuses earlier; this is the handler's own floor).
func TestDoctor_MemberGetsNoChecks(t *testing.T) {
	r := newDocRig(t)
	if out, _ := r.get(t, "MEMBER"); len(out.Checks) != 0 {
		t.Fatalf("a member got checks: %+v", out.Checks)
	}
}

// The faults the doctor exists to explain, each with the command that
// shows more.
func TestDoctor_WorkspaceFaults(t *testing.T) {
	r := newDocRig(t)
	old := tsformat.Format(r.now.Add(-time.Hour))
	ts := tsformat.Format(r.now)

	// A chat turn the server lost on restart.
	execOrFatal(t, r.db, `INSERT INTO work_items (id, workspace_id, source, state, eligible_at, created_at, updated_at)
		VALUES ('work-lost', ?, 'chat', 'needs_reconciliation', ?, ?, ?)`, r.ws, old, old, old)
	// A running item whose lease lapsed an hour ago.
	execOrFatal(t, r.db, `INSERT INTO work_items (id, workspace_id, source, state, eligible_at, created_at, updated_at)
		VALUES ('work-stale', ?, 'chat', 'running', ?, ?, ?)`, r.ws, old, old, old)
	execOrFatal(t, r.db, `INSERT INTO work_attempts (run_id, work_id, attempt, generation, lease_owner, lease_expires_at, heartbeat_at, started_at)
		VALUES ('run-stale', 'work-stale', 1, 1, 'node', ?, ?, ?)`, old, old, old)
	// A fresh lease is not stuck.
	execOrFatal(t, r.db, `INSERT INTO work_items (id, workspace_id, source, state, eligible_at, created_at, updated_at)
		VALUES ('work-live', ?, 'chat', 'running', ?, ?, ?)`, r.ws, ts, ts, ts)
	execOrFatal(t, r.db, `INSERT INTO work_attempts (run_id, work_id, attempt, generation, lease_owner, lease_expires_at, heartbeat_at, started_at)
		VALUES ('run-live', 'work-live', 1, 1, 'node', ?, ?, ?)`, tsformat.Format(r.now.Add(time.Minute)), ts, ts)

	// An agent that shows RUNNING with nothing live behind it, and one in
	// ERROR; both are Claude Code agents with no credential at all.
	execOrFatal(t, r.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider, status)
		VALUES ('ag-ghost', ?, ?, 'Ghost', 'ghost', 'CLAUDE_CODE', 'ANTHROPIC', 'RUNNING')`, r.crew, r.ws)
	execOrFatal(t, r.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider, status)
		VALUES ('ag-err', ?, ?, 'Err', 'err', 'CLAUDE_CODE', 'ANTHROPIC', 'ERROR')`, r.crew, r.ws)
	// A healthy RUNNING agent: its run is open in the journal and, like most
	// runs, has no work item. It must not be reported.
	execOrFatal(t, r.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider, status)
		VALUES ('ag-busy', ?, ?, 'Busy', 'busy', 'CLAUDE_CODE', 'ANTHROPIC', 'RUNNING')`, r.crew, r.ws)
	execOrFatal(t, r.db, `INSERT INTO journal_entries (id, workspace_id, agent_id, entry_type, actor_type, summary, trace_id)
		VALUES ('je-busy', ?, 'ag-busy', 'run.started', 'agent', 'run', 'tr-busy')`, r.ws)
	// A RUNNING agent whose only run already finished is a ghost too.
	execOrFatal(t, r.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider, status)
		VALUES ('ag-done', ?, ?, 'Done', 'done', 'CLAUDE_CODE', 'ANTHROPIC', 'RUNNING')`, r.crew, r.ws)
	execOrFatal(t, r.db, `INSERT INTO journal_entries (id, workspace_id, agent_id, entry_type, actor_type, summary, trace_id)
		VALUES ('je-done-1', ?, 'ag-done', 'run.started', 'agent', 'run', 'tr-done'),
		       ('je-done-2', ?, 'ag-done', 'run.completed', 'agent', 'run', 'tr-done')`, r.ws, r.ws)

	// A network request waiting for an hour.
	execOrFatal(t, r.db, `INSERT INTO crew_network_requests (id, crew_id, host, port, created_at, last_requested_at)
		VALUES ('nr-1', ?, 'pypi.org', 443, ?, ?)`, r.crew, old, old)

	r.h.resealFor = func(ws string) bool { return ws == r.ws }
	r.h.crewLister = func() provider.CrewContainerLister { return fakeCrewLister{states: map[string]string{r.crew: "error"}} }

	out, _ := r.get(t, "ADMIN")
	c := findCheck(t, out, "WORK_NEEDS_RECONCILIATION")
	if c.Status != doctorWarn || len(c.Next) != 1 || c.Next[0] != "crewship work get work-lost" {
		t.Fatalf("reconciliation = %+v", c)
	}
	// Resolving the work closes it; it is no proof that the agent has ended.
	if !strings.Contains(c.Message, "check that the agent has ended before you resolve") || strings.Contains(c.Message, "until someone resolves") {
		t.Fatalf("reconciliation message = %q", c.Message)
	}
	c = findCheck(t, out, "WORK_LEASE_EXPIRED")
	if len(c.Next) != 1 || c.Next[0] != "crewship work get work-stale" {
		t.Fatalf("a fresh lease was reported stuck, or the stale one was not: %+v", c)
	}
	if c = findCheck(t, out, "AGENT_RUNNING_WITHOUT_RUN"); !strings.Contains(c.Message, "ghost") ||
		!strings.Contains(c.Message, "done") || strings.Contains(c.Message, "busy") {
		t.Fatalf("running without a run = %+v", c)
	}
	if c = findCheck(t, out, "AGENT_ERROR"); !strings.Contains(c.Message, "err") {
		t.Fatalf("agent error = %+v", c)
	}
	c = findCheck(t, out, "MODEL_CREDENTIAL_MISSING")
	if c.Status != doctorFail || !strings.Contains(c.Message, "ghost") || !strings.Contains(strings.Join(c.Next, " "), "crewship agent credential-readiness err") {
		t.Fatalf("model credential = %+v", c)
	}
	if c = findCheck(t, out, "NETWORK_REQUESTS_PENDING"); !strings.Contains(c.Message, "docs (1)") || c.Next[0] != "crewship crew network requests docs" {
		t.Fatalf("network = %+v", c)
	}
	if c = findCheck(t, out, "AUDIT_RESEAL_PENDING"); c.Status != doctorFail {
		t.Fatalf("reseal = %+v", c)
	}
	if c = findCheck(t, out, "CREW_CONTAINER_ERROR"); !strings.Contains(c.Message, "docs (crew)") {
		t.Fatalf("containers = %+v", c)
	}
	if out.Failed < 3 || out.Warned < 4 {
		t.Fatalf("counters = %d failed, %d warned", out.Failed, out.Warned)
	}
}

// An instance administrator gets the runtime's own error (redacted), the
// disks graded by free share, and the catalog.
func TestDoctor_InstanceChecks(t *testing.T) {
	r := newDocRig(t)
	r.h.isInstance = func(*http.Request) bool { return true }
	r.h.pingRuntime = func(context.Context) error {
		return errors.New("dial tcp://operator:hunter2pass@docker-socket-proxy:2375: lookup docker-socket-proxy on 127.0.0.11:53: no such host (auth sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKL)")
	}
	r.h.diskUsage = func(string) (diskusage.Stats, error) {
		return diskusage.Stats{TotalBytes: 100 << 30, FreeBytes: 1 << 30}, nil
	}
	r.h.imageUsage = func(context.Context) (diskusage.Stats, error) {
		return diskusage.Stats{}, errDoctorNoProvisioner
	}
	r.h.resealCount = func() int { return 2 }

	out, body := r.get(t, "MEMBER")
	c := findCheck(t, out, "RUNTIME_UNREACHABLE")
	if c.Status != doctorFail || !strings.Contains(c.Message, "docker-socket-proxy") {
		t.Fatalf("runtime = %+v", c)
	}
	if strings.Contains(body, "hunter2pass") || strings.Contains(body, "operator:") {
		t.Fatalf("URL userinfo reached the output: %s", body)
	}
	if strings.Contains(body, "sk-ant-api03-abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("a secret in a dependency error reached the output: %s", body)
	}
	if c = findCheck(t, out, "DISK_DATA_LOW"); c.Status != doctorFail {
		t.Fatalf("1%% free = %+v", c)
	}
	if c = findCheck(t, out, "DISK_IMAGES_UNKNOWN"); c.Status != doctorInfo {
		t.Fatalf("unmeasurable images = %+v", c)
	}
	findCheck(t, out, "CATALOG_VERSION")
	if c = findCheck(t, out, "AUDIT_RESEAL_PENDING"); !strings.Contains(c.Message, "2 workspace") {
		t.Fatalf("instance reseal = %+v", c)
	}
	// An instance admin who is only a MEMBER of the workspace still gets
	// its workspace checks.
	findCheck(t, out, "WORK_OK")

	// No runtime at all, and a runtime this server cannot ping.
	r.h.hasRuntime = func() bool { return false }
	if out, _ := r.get(t, "OWNER"); findCheck(t, out, "RUNTIME_NONE").Status != doctorWarn {
		t.Fatal("no runtime is not a warning")
	}
	r.h.hasRuntime = func() bool { return true }
	r.h.pingRuntime = func(context.Context) error { return errDoctorNoDocker }
	if out, _ := r.get(t, "OWNER"); findCheck(t, out, "RUNTIME_NOT_PROBED").Status != doctorInfo {
		t.Fatal("an unpingable runtime is not INFO")
	}
}

// No credential value, encrypted or not, reaches the doctor's output, even
// for an agent the credential checks walk.
func TestDoctor_NoSecretInOutput(t *testing.T) {
	r := newDocRig(t)
	r.h.isInstance = func(*http.Request) bool { return true }
	const planted = "sk-ant-api03-PLANTEDdoctorSECRET0123456789abcdefghijklmnopqrstuv"
	seedCredentialEnc(t, r.db, r.ws, r.user, "cred-planted", "ANTHROPIC_API_KEY", planted)
	execOrFatal(t, r.db, `UPDATE credentials SET type = 'API_KEY', provider = 'ANTHROPIC' WHERE id = 'cred-planted'`)
	execOrFatal(t, r.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider)
		VALUES ('ag-p', ?, ?, 'P', 'p', 'CLAUDE_CODE', 'ANTHROPIC')`, r.crew, r.ws)
	execOrFatal(t, r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('ac-p', 'ag-p', 'cred-planted', 'ANTHROPIC_API_KEY')`)
	var enc string
	if err := r.db.QueryRow(`SELECT encrypted_value FROM credentials WHERE id = 'cred-planted'`).Scan(&enc); err != nil {
		t.Fatal(err)
	}

	out, body := r.get(t, "OWNER")
	if c := findCheck(t, out, "MODEL_CREDENTIALS_OK"); c.Status != doctorPass {
		t.Fatalf("the granted key was not seen: %+v", c)
	}
	for _, leak := range []string{planted, "PLANTEDdoctorSECRET", enc} {
		if strings.Contains(body, leak) {
			t.Fatalf("doctor output carries a credential value: %s", body)
		}
	}
}

// Every code the handler can emit is on the stable list, and every code on
// the list is documented.
func TestDoctor_CodesAreListedAndDocumented(t *testing.T) {
	src, err := os.ReadFile("doctor.go")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, c := range doctorCodes {
		listed[c] = true
	}
	for _, m := range regexp.MustCompile(`Code: *"([A-Z_]+)"|c\.Code(?:, c\.Status)*(?:, c\.Message)? = "([A-Z_]+)"|c\.Code = "([A-Z_]+)"`).FindAllStringSubmatch(string(src), -1) {
		for _, g := range m[1:] {
			if g != "" && !listed[g] {
				t.Errorf("code %s is emitted but not in doctorCodes", g)
			}
		}
	}
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "cli", "doctor.mdx"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range doctorCodes {
		if !strings.Contains(string(doc), "`"+c+"`") {
			t.Errorf("code %s is not documented in docs/cli/doctor.mdx", c)
		}
	}
}

// Agents the check never looked at are not reported as passing.
func TestDoctor_UncheckedAgentsAreNotAPass(t *testing.T) {
	r := newDocRig(t)
	execOrFatal(t, r.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider)
		VALUES ('ag-x', ?, ?, 'X', 'x', 'CLAUDE_CODE', 'ANTHROPIC')`, r.crew, r.ws)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range r.h.checkModelCredentials(httptest.NewRequest("GET", "/api/v1/doctor", nil).WithContext(ctx), r.ws) {
		if c.Status == doctorPass {
			t.Fatalf("a check that read nothing passed: %+v", c)
		}
	}
}

// A failed ledger read is reported as not read, never as "no work is stuck".
func TestDoctor_UnreadLedgerIsNotOK(t *testing.T) {
	r := newDocRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range r.h.checkWork(ctx, r.ws) {
		if c.Code == "WORK_OK" {
			t.Fatalf("an unread ledger passed: %+v", c)
		}
	}
}

// A model credential the provider refused at its last check fails the
// doctor, and a granted credential delivery leaves out is a warning; a
// healthy agent next to them is in neither list, and no credential value
// or provider error text is printed.
func TestDoctor_RejectedAndUndeliveredCredentials(t *testing.T) {
	r := newDocRig(t)
	agent := func(id, slug string) {
		execOrFatal(t, r.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider)
			VALUES (?, ?, ?, ?, ?, 'CLAUDE_CODE', 'ANTHROPIC')`, id, r.crew, r.ws, slug, slug)
	}
	key := func(id, name, value string) {
		seedCredentialEnc(t, r.db, r.ws, r.user, id, name, value)
		execOrFatal(t, r.db, `UPDATE credentials SET type = 'API_KEY', provider = 'ANTHROPIC' WHERE id = ?`, id)
	}
	const refused = "sk-ant-api03-REFUSEDdoctorKEY0123456789abcdefghijklmnopqrstuvwx"
	key("cr-bad", "Bad key", refused)
	key("cr-good", "Good key", "sk-ant-api03-GOODdoctorKEY0123456789abcdefghijklmnopqrstuvwxyz")
	key("cr-stale", "Claude key", "sk-ant-api03-STALEdoctorKEY0123456789abcdefghijklmnopqrstuvwx")
	agent("ag-rej", "rej")
	agent("ag-ok", "ok")
	agent("ag-stale", "stale")
	execOrFatal(t, r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES
		('g-rej', 'ag-rej', 'cr-bad', 'ANTHROPIC_API_KEY'),
		('g-ok', 'ag-ok', 'cr-good', 'ANTHROPIC_API_KEY'),
		('g-stale-ok', 'ag-stale', 'cr-good', 'ANTHROPIC_API_KEY'),
		('g-stale', 'ag-stale', 'cr-stale', 'Claude key')`)
	var enc string
	if err := r.db.QueryRow(`SELECT encrypted_value FROM credentials WHERE id = 'cr-bad'`).Scan(&enc); err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, r.db, `INSERT INTO credential_audit (id, credential_id, workspace_id, event_type, metadata_json, occurred_at)
		VALUES ('au-1', 'cr-bad', ?, 'TEST', ?, '2026-12-21T10:00:00Z')`, r.ws,
		`{"supported":true,"valid":false,"status":401,"error":"Invalid API key PROVIDERtext","value_version":"`+credentialValueVersion(enc)+`"}`)

	out, body := r.get(t, "OWNER")
	if c := findCheck(t, out, "MODEL_CREDENTIALS_OK"); c.Status != doctorPass {
		t.Fatalf("every agent has a delivered key: %+v", c)
	}
	c := findCheck(t, out, "MODEL_CREDENTIAL_REJECTED")
	if c.Status != doctorFail || !strings.Contains(c.Message, "rej") || strings.Contains(c.Message, "ok") ||
		strings.Contains(c.Message, "stale") || c.Next[0] != "crewship agent credential-readiness rej" {
		t.Fatalf("rejected = %+v", c)
	}
	c = findCheck(t, out, "CREDENTIAL_NOT_DELIVERED")
	if c.Status != doctorWarn || c.Message != "1 agent(s) have a credential granted or linked to them that is not delivered to their runs: stale" ||
		len(c.Next) != 1 || c.Next[0] != "crewship agent credential-readiness stale" {
		t.Fatalf("not delivered = %+v", c)
	}
	for _, leak := range []string{refused, "REFUSEDdoctorKEY", "PROVIDERtext", enc} {
		if strings.Contains(body, leak) {
			t.Fatalf("doctor output carries %q: %s", leak, body)
		}
	}
	if out.Failed != 1 || out.Warned != 1 {
		t.Fatalf("counters = %d failed, %d warned", out.Failed, out.Warned)
	}
}
