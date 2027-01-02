package backup_test

// Whole-instance backup and recovery, end to end: a seeded server with two
// workspaces, an attachment, a memory version blob and credentials sealed
// under two key versions is backed up into an instance bundle, then
// recovered offline into an empty data directory. Everything must come back,
// sessions must be gone, automations must be held, and the credentials must
// open with the recovery kit and nothing else.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/quiesce"
)

// Built, not literal, so secret scanners do not flag them.
var (
	instKeyV1 = strings.Repeat("a1", 32)
	instKeyV2 = strings.Repeat("b2", 32)
)

// The chat seedChatAttachment creates for att_chat, and what was said in it.
const instChat = "chat_att_chat"

var instChatMessages = []string{"why does the import fail?", "the third column is empty", "thanks, fixed"}

type instanceFixture struct {
	db        *sql.DB
	paths     backup.InstancePaths
	attSHA    string
	memSHA    string
	secrets   map[string]string // credential id → plaintext
	identity  *age.X25519Identity
	outputDir string
}

func newInstanceFixture(t *testing.T) *instanceFixture {
	t.Helper()
	ctx := context.Background()
	t.Setenv(encryption.KeyEnvVar("v1"), instKeyV1)
	t.Setenv(encryption.KeyEnvVar("v2"), instKeyV2)
	t.Setenv(encryption.KeyVersionEnvVar, "")

	db := openMigratedDB(t)
	const ws1 = "ws_e2e_1"
	for _, q := range []string{
		`INSERT INTO users (id, email, full_name) VALUES ('u_admin', 'admin@e2e.test', 'Admin')`,
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws_e2e_1', 'E2E Workspace', 'e2e-ws')`,
		`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('c_alpha', 'ws_e2e_1', 'Alpha Crew', 'alpha')`,
		`INSERT INTO agents (id, crew_id, workspace_id, name, slug, status) VALUES ('a_alice', 'c_alpha', 'ws_e2e_1', 'Alice', 'alice', 'IDLE')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	root := t.TempDir()
	f := &instanceFixture{
		db: db, secrets: map[string]string{}, outputDir: filepath.Join(root, "backups"),
		paths: backup.InstancePaths{
			Output: filepath.Join(root, "output"), Memory: filepath.Join(root, "memory"),
			Chats: filepath.Join(root, "chats"), Skills: filepath.Join(root, "skills"),
		},
	}
	// A second workspace, owned by someone else.
	for _, q := range []string{
		`INSERT INTO users (id, email, full_name) VALUES ('u_lab', 'lab@e2e.test', 'Lab')`,
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws_lab', 'Lab', 'lab')`,
		`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('c_lab', 'ws_lab', 'Lab Crew', 'lab-crew')`,
		`INSERT INTO agents (id, crew_id, workspace_id, name, slug, status) VALUES ('a_lab', 'c_lab', 'ws_lab', 'Lab agent', 'lab-agent', 'IDLE')`,
		`INSERT INTO sessions (id, sessionToken, userId, expires) VALUES ('s1', 'tok-1', 'u_admin', '2099-01-01')`,
		`INSERT INTO user_sessions (id, user_id, expires_at) VALUES ('us1', 'u_lab', '2099-01-01')`,
		`INSERT INTO browser_sign_ins(slot_hash,n,attempt_hash,session_id,updated_at) VALUES('h',3,'a','us1', '2026-12-27T00:00:00Z')`,
		`INSERT INTO cli_tokens(id,user_id,name,token_hash,tier,revoked_at) VALUES('t_standard','u_lab','n','h1','STANDARD',NULL),('t_admin','u_admin','n','h2','ADMIN',NULL),('t_ended','u_lab','n','h3','STANDARD','2026-12-01T00:00:00Z')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	// A chained journal in both workspaces, keyed by ENCRYPTION_KEY — the
	// drill verifies it with the key from the recovery kit.
	jw := journal.NewWriter(db, slog.New(slog.NewTextHandler(io.Discard, nil)), journal.WriterOptions{FlushInterval: time.Hour})
	for _, ws := range []string{ws1, "ws_lab", ws1} {
		if _, err := jw.Emit(ctx, journal.Entry{WorkspaceID: ws, Type: journal.EntryRunStarted, ActorType: journal.ActorAgent, Summary: "seeded"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := jw.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	_ = jw.Close()
	f.attSHA = seedAttachment(t, db, f.paths.Output, ws1, "att_inst", "the incident timeline")
	// A chat attachment is NOT content-addressed: its bytes live in the
	// output store at storage_key and travel with the crew's /output section
	// (#5588). Backup and drill must look for it there.
	seedChatAttachment(t, db, f.paths.Output, ws1, "att_chat", "a screenshot of the error")
	// The same chat's messages, written the way the server writes them.
	store := conversation.NewStore(f.paths.Output, slog.New(slog.NewTextHandler(io.Discard, nil)), conversation.WithDB(db))
	for i, text := range instChatMessages {
		if err := store.Append(ctx, instChat, conversation.Message{
			ID: fmt.Sprintf("inst-msg-%d", i), AgentID: "a_alice", Role: conversation.RoleUser, Content: text, Timestamp: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()

	// A memory version and its content-addressed blob.
	content := []byte("# what the crew learned\n")
	sum := sha256.Sum256(content)
	f.memSHA = hex.EncodeToString(sum[:])
	blob := filepath.Join(f.paths.Memory, "versions", f.memSHA[:2], f.memSHA)
	if err := os.MkdirAll(filepath.Dir(blob), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memory_versions (id, workspace_id, path, tier, sha256, bytes, payload_ref)
		VALUES ('mv1', 'ws_lab', 'learned.md', 'learned', ?, ?, ?)`, f.memSHA, len(content), blob); err != nil {
		t.Fatal(err)
	}
	// Workspace files and skills: plain file stores.
	for p, body := range map[string]string{
		filepath.Join(f.paths.Output, "crews", "c_lab", "notes.md"): "working notes",
		filepath.Join(f.paths.Skills, "custom", "SKILL.md"):         "a skill",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Credentials sealed under v1, then under v2 after a key rotation.
	seal := func(id, ws, plaintext string) {
		env, err := encryption.Encrypt(plaintext)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO credentials (id, workspace_id, name, type, status, encrypted_value, created_by)
			VALUES (?, ?, ?, 'SECRET', 'ACTIVE', ?, 'u_admin')`, id, ws, id, env); err != nil {
			t.Fatal(err)
		}
		f.secrets[id] = plaintext
	}
	seal("cred_v1", ws1, "first-generation-secret")
	t.Setenv(encryption.KeyVersionEnvVar, "v2")
	seal("cred_v2", "ws_lab", "second-generation-secret")

	id, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	f.identity = id
	return f
}

func (f *instanceFixture) create(t *testing.T, kit bool) *backup.InstanceResult {
	t.Helper()
	res, err := backup.CreateInstanceBackup(context.Background(), f.db, backup.InstanceOptions{
		OutputDir:   f.outputDir,
		Actor:       backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "instance_admin"},
		Recipients:  []age.Recipient{f.identity.Recipient()},
		Paths:       f.paths,
		RecoveryKit: kit,
		Quiesce:     quiesce.New(),
		Poll:        5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("CreateInstanceBackup: %v", err)
	}
	return res
}

func TestInstanceBackupRecoverRoundTrip(t *testing.T) {
	ctx := context.Background()
	f := newInstanceFixture(t)
	// The run that takes a bundle is itself "running" in the snapshot; a
	// restored server must not retry it (found live on dev3).
	if _, err := f.db.ExecContext(ctx, `INSERT INTO backup_runs (id, trigger, scope, status, phase, started_at)
		VALUES ('br_inflight', 'manual', 'instance', 'running', 'copy', '2026-09-30T14:52:12Z')`); err != nil {
		t.Fatal(err)
	}
	const auditWire = `[{"type":"result","result":"synthetic run audit"}]`
	for _, stmt := range []string{
		`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('audit-member', 'ws_e2e_1', 'u_admin', 'OWNER'), ('lab-member', 'ws_lab', 'u_lab', 'OWNER')`,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, title, visibility) VALUES ('audit-chat', 'a_alice', 'ws_e2e_1', 'u_admin', 'Private synthetic audit', 'private')`,
	} {
		if _, err := f.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO chat_run_audits (chat_id, run_id, status, wire)
		VALUES ('audit-chat', 'completed-run', 'archived', ?), ('audit-chat', 'interrupted-run', 'staged', ?)`, []byte(auditWire), []byte(auditWire)); err != nil {
		t.Fatal(err)
	}
	created := f.create(t, true)

	m := created.Manifest
	if m.Contents.ChatRunAuditsOmitted || m.Contents.TableRowCounts["chat_run_audits"] != 2 {
		t.Fatal("instance manifest does not account for both audit records")
	}
	if m.Scope != backup.ScopeInstance || m.Contents.Instance == nil || !m.Encryption.Enabled {
		t.Fatalf("manifest = %+v", m)
	}
	inst := m.Contents.Instance
	if len(inst.Workspaces) != 2 || !inst.RecoveryKit || strings.Join(inst.KitVersions, ",") != "v1,v2" {
		t.Fatalf("instance contents = %+v", inst)
	}
	if inst.VaultEnvelopes["v1"] != 1 || inst.VaultEnvelopes["v2"] != 1 {
		t.Fatalf("vault envelopes = %v", inst.VaultEnvelopes)
	}
	if m.Contents.AttachmentsIncluded != 1 || m.Contents.MemoryBlobsIncluded != 1 || len(m.Contents.Incomplete) != 0 {
		t.Fatalf("contents: att=%d mem=%d incomplete=%+v", m.Contents.AttachmentsIncluded, m.Contents.MemoryBlobsIncluded, m.Contents.Incomplete)
	}
	if m.Contents.TableRowCounts["workspaces"] != 2 || m.Contents.TableRowCounts["credentials"] != 2 {
		t.Fatalf("row counts = %v", m.Contents.TableRowCounts)
	}
	if created.HoldMS < 0 || inst.HoldMS != created.HoldMS {
		t.Fatalf("hold_ms = %d / %d", created.HoldMS, inst.HoldMS)
	}
	if entries, _ := os.ReadDir(f.outputDir); len(entries) != 1 {
		t.Fatalf("output dir holds %d entries (staging left behind?)", len(entries))
	}

	dataDir := filepath.Join(t.TempDir(), "recovered")
	rep, err := backup.RecoverInstance(ctx, backup.RecoverOptions{
		BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: dataDir, Actor: "u_admin",
	})
	if err != nil {
		t.Fatalf("RecoverInstance: %v", err)
	}
	if rep.Result != backup.RestoreResultOK || len(rep.Incomplete) != 0 {
		t.Fatalf("result %s, incomplete %+v, warnings %v", rep.Result, rep.Incomplete, rep.Warnings)
	}
	if rep.SessionsDropped != 2 || !rep.AuthKeysRotated {
		t.Fatalf("sessions dropped %d, auth rotated %v", rep.SessionsDropped, rep.AuthKeysRotated)
	}

	if raw, err := json.Marshal(rep); err != nil || !strings.Contains(string(raw), `"cli_tokens_revoked":2`) || !strings.Contains(strings.Join(rep.Notes, "\n"), "issue new tokens for your automations before you resume them") {
		t.Errorf("the report does not count the revoked CLI tokens: %v, notes %v", err, rep.Notes)
	}

	// The files came back where a server booting from dataDir looks.
	for _, p := range []string{
		filepath.Join(dataDir, "output", "attachments", "ws_e2e_1", f.attSHA[:2], f.attSHA),
		filepath.Join(dataDir, "memory", "versions", f.memSHA[:2], f.memSHA),
		filepath.Join(dataDir, "output", "crews", "c_lab", "notes.md"),
		filepath.Join(dataDir, "skills", "custom", "SKILL.md"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("not restored: %s", p)
		}
	}

	// The chat reads back whole, and so does the file sent in it.
	recoveredChats := conversation.NewStore(filepath.Join(dataDir, "output"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	messages, err := recoveredChats.ReadTranscriptForRecovery(ctx, instChat)
	if err != nil {
		t.Fatalf("recovered chat: %v", err)
	}
	var texts []string
	for _, msg := range messages {
		texts = append(texts, msg.Content)
	}
	if strings.Join(texts, "|") != strings.Join(instChatMessages, "|") {
		t.Errorf("recovered chat says %q, want %q", texts, instChatMessages)
	}
	attachment := filepath.Join(dataDir, "output", "c_alpha", "alice", "attachments", instChat, "att_chat", "shot.txt")
	if got, err := os.ReadFile(attachment); err != nil || string(got) != "a screenshot of the error" {
		t.Errorf("recovered chat attachment = %q, %v", got, err)
	}

	restored, err := database.Open("file:" + rep.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := restored.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	if n := count(`SELECT COUNT(*) FROM backup_runs WHERE status = 'running'`); n != 0 {
		t.Fatalf("%d backup run(s) left running in the restored database; the server would retry them", n)
	}
	if n := count(`SELECT COUNT(*) FROM backup_runs WHERE id = 'br_inflight' AND status = 'interrupted' AND error LIKE 'was running on the source%'`); n != 1 {
		t.Fatal("the source's in-flight run is not marked interrupted-without-retry")
	}
	if n := count(`SELECT COUNT(*) FROM workspaces`); n != 2 {
		t.Errorf("workspaces = %d", n)
	}
	if n := count(`SELECT COUNT(*) FROM sessions`) + count(`SELECT COUNT(*) FROM user_sessions`) + count(`SELECT COUNT(*) FROM browser_sign_ins`); n != 0 {
		t.Errorf("%d sessions survived the restore", n)
	}
	if n := count(`SELECT COUNT(*) FROM cli_tokens WHERE revoked_at IS NULL`); n != 0 {
		t.Errorf("%d CLI token(s) of the source still work", n)
	}
	if n := count(`SELECT COUNT(*) FROM cli_tokens WHERE id IN ('t_standard','t_admin') OR id='t_ended' AND revoked_at='2026-12-01T00:00:00Z'`); n != 3 {
		t.Errorf("%d CLI token record(s) kept, want 3", n)
	}
	for run, wantStatus := range map[string]string{"completed-run": "archived", "interrupted-run": "staged"} {
		var status string
		var wire []byte
		err := restored.QueryRowContext(ctx, `SELECT status, wire FROM chat_run_audits WHERE chat_id='audit-chat' AND run_id=?`, run).Scan(&status, &wire)
		if err != nil || status != wantStatus || string(wire) != auditWire {
			t.Fatalf("restored audit %s: status %s, bytes %d, err %v", run, status, len(wire), err)
		}
	}
	for _, reader := range []struct {
		user, workspace string
		want            bool
	}{{"u_admin", "ws_e2e_1", true}, {"u_lab", "ws_lab", false}} {
		allowed, err := chataudience.CanReadArtifactConversation(ctx, restored.DB, "audit-chat", reader.user, reader.workspace, true)
		if err != nil || allowed != reader.want {
			t.Fatalf("restored audit audience for %s: allowed %v, err %v", reader.user, allowed, err)
		}
	}
	if n := count(`SELECT COUNT(*) FROM memory_versions WHERE payload_ref = ?`, filepath.Join(dataDir, "memory", "versions", f.memSHA[:2], f.memSHA)); n != 1 {
		t.Error("memory_versions.payload_ref still points at the source")
	}
	holds, err := quiesce.ReadHolds(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	held := map[string]bool{}
	for _, h := range holds {
		held[h.Key] = true
	}
	if !held[quiesce.HoldRoutines] || !held[quiesce.HoldWebhooks] || !held[quiesce.HoldQueue] {
		t.Fatalf("holds = %+v", holds)
	}
	if n := count(`SELECT COUNT(*) FROM restore_reports WHERE kind = 'restore' AND result = 'ok'`); n != 1 {
		t.Errorf("restore report rows = %d", n)
	}

	// The keys file carries both key versions, 0600, and nothing else opens
	// the credentials.
	info, err := os.Stat(rep.KeysFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("keys file %s: %v %v", rep.KeysFile, err, info)
	}
	env, err := backup.ReadEnvFile(rep.KeysFile)
	if err != nil {
		t.Fatal(err)
	}
	if env[encryption.KeyEnvVar("v1")] != instKeyV1 || env[encryption.KeyEnvVar("v2")] != instKeyV2 {
		t.Fatalf("keys file does not carry both versions: %v", keysOnly(env))
	}
	secretsEnv, _ := backup.ReadEnvFile(rep.SecretsFile)
	if secretsEnv[encryption.KeyEnvVar("v1")] != instKeyV1 || len(secretsEnv[backup.NextAuthSecretEnv]) < 32 {
		t.Fatalf("secrets.env = %v", keysOnly(secretsEnv))
	}
	kitKeys := map[string][]byte{}
	for _, v := range []string{"v1", "v2"} {
		b, _ := hex.DecodeString(env[encryption.KeyEnvVar(v)])
		kitKeys[v] = b
	}
	wrong, _ := hex.DecodeString(strings.Repeat("cc", 32))
	rows, err := restored.QueryContext(ctx, `SELECT id, encrypted_value FROM credentials`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	opened := 0
	for rows.Next() {
		var id, env string
		if err := rows.Scan(&id, &env); err != nil {
			t.Fatal(err)
		}
		got, err := encryption.DecryptWithKeys(env, kitKeys)
		if err != nil || got != f.secrets[id] {
			t.Errorf("%s with the kit: %q %v", id, got, err)
		}
		if _, err := encryption.DecryptWithKeys(env, map[string][]byte{"v1": wrong, "v2": wrong}); err == nil {
			t.Errorf("%s opened without the kit", id)
		}
		opened++
	}
	if opened != 2 {
		t.Fatalf("restored %d credentials", opened)
	}
}

func keysOnly(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestInstanceRecoverWithoutKitIsPartialAndSaysWhy(t *testing.T) {
	f := newInstanceFixture(t)
	created := f.create(t, false)
	if created.Manifest.Contents.Instance.RecoveryKit {
		t.Fatal("kit off, bundle says it carries one")
	}
	dataDir := t.TempDir()
	rep, err := backup.RecoverInstance(context.Background(), backup.RecoverOptions{
		BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: filepath.Join(dataDir, "d"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Result != backup.RestoreResultPartial || rep.KeysFile != "" {
		t.Fatalf("result %s keys file %q", rep.Result, rep.KeysFile)
	}
	found := false
	for _, it := range rep.Incomplete {
		if it.Kind == backup.IncompleteCredentialLocked && it.Count == 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("no credential gap reported: %+v", rep.Incomplete)
	}
}

func TestInstanceRecoverRefusesAndGuards(t *testing.T) {
	f := newInstanceFixture(t)
	created := f.create(t, true)
	other, _ := agetest.GenerateX25519Identity()
	occupied := t.TempDir()
	if err := os.WriteFile(filepath.Join(occupied, "crewship.db"), []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		opts    backup.RecoverOptions
		wantErr error
	}{
		{name: "non-empty data dir", opts: backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: occupied}, wantErr: backup.ErrDataDirNotEmpty},
		{name: "wrong key", opts: backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{other}, DataDir: filepath.Join(t.TempDir(), "x")}, wantErr: backup.ErrDecryption},
		{name: "no key", opts: backup.RecoverOptions{BundlePath: created.Path, DataDir: filepath.Join(t.TempDir(), "y")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := backup.RecoverInstance(context.Background(), tc.opts)
			if err == nil {
				t.Fatal("recover went ahead")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
	if b, _ := os.ReadFile(filepath.Join(occupied, "crewship.db")); string(b) != "live" {
		t.Fatal("a refused recover touched the occupied data dir")
	}
}

func TestInstanceDrillAndContentsCheck(t *testing.T) {
	ctx := context.Background()
	f := newInstanceFixture(t)
	created := f.create(t, true)

	check, err := backup.CheckBundleContents(ctx, created.Path, []age.Identity{f.identity}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !check.OK || check.ProofLevel != backup.ProofContents || check.Files == 0 || check.Tables == 0 {
		t.Fatalf("contents check = %+v", check)
	}

	drill, err := backup.DrillInstance(ctx, backup.DrillOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if drill.Result != backup.RestoreResultOK || drill.KeySource != "recovery kit" || drill.SHA256 != created.SHA256 {
		t.Fatalf("drill = %s (%s), failures %v, restore %+v", drill.Result, drill.KeySource, drill.Failures(), drill.Restore)
	}
	byName := map[string]backup.DrillCheck{}
	for _, c := range drill.Checks {
		byName[c.Name] = c
	}
	if c := byName[backup.DrillCheckCredentials]; c.Checked != 2 || c.Failed != 0 {
		t.Fatalf("credentials check = %+v", c)
	}
	if c := byName[backup.DrillCheckAttachments]; c.Checked != 2 || c.Failed != 0 {
		t.Fatalf("attachments check = %+v", c)
	}
	if c := byName[backup.DrillCheckChats]; c.Status != backup.DrillStatusOK || c.Checked != 1 {
		t.Fatalf("chats check = %+v", c)
	}
	if c := byName[backup.DrillCheckJournal]; c.Status != backup.DrillStatusOK || c.Checked != 3 || !strings.Contains(c.Detail, "3 entries") {
		t.Fatalf("journal check = %+v", c)
	}

	// Without a kit the drill cannot unlock anything and says so: partial.
	noKit := f.create(t, false)
	drill, err = backup.DrillInstance(ctx, backup.DrillOptions{BundlePath: noKit.Path, Identities: []age.Identity{f.identity}, TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if drill.Result != backup.RestoreResultPartial {
		t.Fatalf("no-kit drill = %s", drill.Result)
	}
	// With this machine's keys allowed, the same bundle unlocks.
	drill, err = backup.DrillInstance(ctx, backup.DrillOptions{BundlePath: noKit.Path, Identities: []age.Identity{f.identity}, TempRoot: t.TempDir(), UseEnvKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range drill.Checks {
		if c.Name == backup.DrillCheckCredentials && (c.Status != backup.DrillStatusOK || c.Checked != 2) {
			t.Fatalf("env-key credentials check = %+v", c)
		}
	}
}

// A bundle whose chat history is gone or damaged must not pass its drill:
// the database alone lists the chat, and it would open empty or cut short.
func TestInstanceDrillReportsDamagedChats(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, transcript string)
	}{
		{"missing", func(t *testing.T, p string) {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}},
		{"last message lost", func(t *testing.T, p string) {
			rewriteTranscript(t, p, func(lines []string) string { return strings.Join(lines[:len(lines)-1], "") })
		}},
		{"cut mid-message", func(t *testing.T, p string) {
			rewriteTranscript(t, p, func(lines []string) string {
				all := strings.Join(lines, "")
				return all[:len(all)-10]
			})
		}},
		{"no line end", func(t *testing.T, p string) {
			rewriteTranscript(t, p, func(lines []string) string { return strings.TrimSuffix(strings.Join(lines, ""), "\n") })
		}},
		{"unreadable line", func(t *testing.T, p string) {
			rewriteTranscript(t, p, func(lines []string) string { return strings.Join(lines, "") + "{broken\n" })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInstanceFixture(t)
			tc.damage(t, filepath.Join(f.paths.Output, "conversations", instChat+".jsonl"))
			created := f.create(t, true)
			drill, err := backup.DrillInstance(context.Background(), backup.DrillOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, TempRoot: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			if drill.Result != backup.RestoreResultPartial {
				t.Errorf("drill = %s, want partial", drill.Result)
			}
			failures := strings.Join(drill.Failures(), "\n")
			if !strings.Contains(failures, "chats_open") || !strings.Contains(failures, instChat) {
				t.Errorf("failures = %q, want chats_open naming %s", failures, instChat)
			}
		})
	}
}

// Editing a message adds a control row to the transcript. It must not stand in
// for a message that is gone, and the replaced original still has to be there.
func TestInstanceDrillChecksChatsByMessage(t *testing.T) {
	for _, tc := range []struct {
		name string
		drop string // the message whose line is lost
	}{
		{"whole after an edit", ""},
		{"last message lost after an edit", "inst-after-edit"},
		{"replaced original lost", "inst-msg-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInstanceFixture(t)
			ctx := context.Background()
			store := conversation.NewStore(f.paths.Output, slog.New(slog.NewTextHandler(io.Discard, nil)), conversation.WithDB(f.db))
			if _, err := store.Supersede(ctx, instChat, conversation.SupersedeRecord{MessageIDs: []string{"inst-msg-1"}}); err != nil {
				t.Fatal(err)
			}
			if err := store.Append(ctx, instChat, conversation.Message{ID: "inst-after-edit", AgentID: "a_alice", Role: conversation.RoleUser, Content: "the fourth column", Timestamp: time.Now()}); err != nil {
				t.Fatal(err)
			}
			store.Close()
			if tc.drop != "" {
				rewriteTranscript(t, filepath.Join(f.paths.Output, "conversations", instChat+".jsonl"), func(lines []string) string {
					kept := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return strings.Contains(l, `"id":"`+tc.drop+`"`) })
					if len(kept) != len(lines)-1 {
						t.Fatalf("dropped %d lines, want 1", len(lines)-len(kept))
					}
					return strings.Join(kept, "")
				})
			}
			c := f.drillChats(t)
			if want := tc.drop == ""; (c.Status == backup.DrillStatusOK) != want {
				t.Errorf("chats check = %+v, want ok %v", c, want)
			}
		})
	}
}

// A chat the search index does not know can lose messages without a trace, so
// the check must not claim it is complete.
func TestInstanceDrillSaysWhichChatsItCannotCount(t *testing.T) {
	f := newInstanceFixture(t)
	for _, q := range []string{
		`DELETE FROM conversation_messages WHERE session_id = '` + instChat + `'`,
		`UPDATE chats SET message_count = 3 WHERE id = '` + instChat + `'`,
	} {
		if _, err := f.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	c := f.drillChats(t)
	if c.Status != backup.DrillStatusOK || c.Checked != 1 || !strings.Contains(c.Detail, "1 not in the search index") {
		t.Errorf("chats check = %+v, want ok that names one unindexed chat", c)
	}
}

func (f *instanceFixture) drillChats(t *testing.T) backup.DrillCheck {
	t.Helper()
	created := f.create(t, true)
	drill, err := backup.DrillInstance(context.Background(), backup.DrillOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range drill.Checks {
		if c.Name == backup.DrillCheckChats {
			return c
		}
	}
	t.Fatal("no chats check")
	return backup.DrillCheck{}
}

func rewriteTranscript(t *testing.T, path string, change func(lines []string) string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(strings.TrimSuffix(string(raw), "\n"), "\n")
	lines[len(lines)-1] += "\n"
	if err := os.WriteFile(path, []byte(change(lines)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInstanceBackupSkipsWhileBusyAndReleasesTheHold(t *testing.T) {
	f := newInstanceFixture(t)
	ctrl := quiesce.New()
	_, err := backup.CreateInstanceBackup(context.Background(), f.db, backup.InstanceOptions{
		OutputDir: f.outputDir, Actor: backup.Actor{UserID: "u_admin"}, Recipients: []age.Recipient{f.identity.Recipient()},
		Paths: f.paths, Quiesce: ctrl, BusyWait: 30 * time.Millisecond, Poll: 5 * time.Millisecond,
		Busy: func(context.Context) (int, string, error) { return 1, "1 agent run", nil },
	})
	if !errors.Is(err, backup.ErrInstanceBusy) {
		t.Fatalf("err = %v, want ErrInstanceBusy", err)
	}
	if ctrl.Holding() {
		t.Fatal("a skipped backup left writes held")
	}
	// An unencrypted instance bundle is refused before anything happens.
	_, err = backup.CreateInstanceBackup(context.Background(), f.db, backup.InstanceOptions{
		OutputDir: f.outputDir, Actor: backup.Actor{UserID: "u_admin"}, Paths: f.paths, Quiesce: ctrl,
	})
	if !errors.Is(err, backup.ErrEncryptionRequired) {
		t.Fatalf("err = %v, want ErrEncryptionRequired", err)
	}
}

// The backup service drains and opens the quiet window itself, then hands it
// in: the copy runs inside it, the window is released before packing, and
// the phases are reported in order.
func TestInstanceBackupInsideACallersWindow(t *testing.T) {
	f := newInstanceFixture(t)
	ctrl := quiesce.New()
	w, err := ctrl.Begin(context.Background(), quiesce.Options{Poll: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var phases []string
	heldAtPack := true
	res, err := backup.CreateInstanceBackup(context.Background(), f.db, backup.InstanceOptions{
		OutputDir: f.outputDir, Actor: backup.Actor{UserID: "u_admin"}, Recipients: []age.Recipient{f.identity.Recipient()},
		Paths: f.paths, Window: w,
		Progress: func(p string) {
			phases = append(phases, p)
			if p == "pack" {
				heldAtPack = ctrl.Holding()
			}
		},
	})
	if err != nil {
		t.Fatalf("CreateInstanceBackup: %v", err)
	}
	if strings.Join(phases, ",") != "copy,pack,encrypt" {
		t.Fatalf("phases = %v", phases)
	}
	if heldAtPack || ctrl.Holding() {
		t.Fatal("writes were still held after the copy")
	}
	if res.HoldMS < 0 || res.Manifest.Scope != backup.ScopeInstance {
		t.Fatalf("result = hold %d scope %s", res.HoldMS, res.Manifest.Scope)
	}
}
