package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

type callerJournal struct {
	mu      sync.Mutex
	entries []journal.Entry
}

func (j *callerJournal) Emit(_ context.Context, e journal.Entry) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries = append(j.entries, e)
	return "", nil
}
func (j *callerJournal) Flush(context.Context) error { return nil }

func (j *callerJournal) unproven() (out []journal.Entry) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, e := range j.entries {
		if e.Type == "agent.caller_unproven" {
			out = append(out, e)
		}
	}
	return out
}

// TestUnprovenPersonIsRefused sends what an agent may or may not do alone, and
// the same with a person's id that nobody proved. The second is always 403 and
// leaves nothing behind but one journal entry per route, without the id.
func TestUnprovenPersonIsRefused(t *testing.T) {
	for _, level := range []string{"strict", "guided", "full"} {
		t.Run(level, func(t *testing.T) {
			rig := newCrewBoundaryRig(t)
			seen := &callerJournal{}
			router, err := NewRouter(rig.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithJournal(seen),
				WithInternalToken(fenceInternalToken), WithOutputBasePath(storageDir(t)), WithStoragePath(storageDir(t)))
			if err != nil {
				t.Fatal(err)
			}
			router.PipelinesHandler.SetScheduleStore(pipeline.NewScheduleStore(rig.db))
			execOrFatal(t, rig.db, `UPDATE crews SET autonomy_level=?`, level)
			execOrFatal(t, rig.db, `INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash, author_crew_id, authored_via, status, created_at, updated_at)
				VALUES ('routine', ?, 'routine', 'Routine', '1.0', '{"dsl_version":"1.0","name":"routine","steps":[{"id":"t","type":"transform","transform":{"input":"\"x\"","expression":"."}}]}', 'h', 'crew-b', 'agent_tool_call', 'active', datetime('now'), datetime('now'))`, rig.ws)
			var owner string
			if err := rig.db.QueryRow(`SELECT user_id FROM workspace_members WHERE role='OWNER'`).Scan(&owner); err != nil {
				t.Fatal(err)
			}
			token := internaltoken.DeriveCrewToken(fenceInternalToken, rig.ws, "crew-b")
			signatures := map[string]string{
				"unsigned":                       "",
				"a made-up signature":            "00",
				"signed for another person":      internaltoken.SignCaller(token, rig.ws, "somebody"),
				"signed for another workspace":   internaltoken.SignCaller(token, "ws-other", owner),
				"signed with another crew's key": internaltoken.SignCaller(internaltoken.DeriveCrewToken(fenceInternalToken, rig.ws, "crew-a"), rig.ws, owner),
			}
			counts := func() (out [4]int) {
				for i, q := range []string{
					`SELECT COUNT(*) FROM pipeline_schedules WHERE creator_kind='agent' AND creator_user_id IS NULL`,
					`SELECT COUNT(*) FROM pipeline_schedules`,
					`SELECT COUNT(*) FROM credentials`,
					`SELECT COUNT(*) FROM audit_logs WHERE user_id='` + owner + `'`,
				} {
					if err := rig.db.QueryRow(q).Scan(&out[i]); err != nil {
						t.Fatal(err)
					}
				}
				return out
			}
			runToken := rig.runToken("crew-b", "agent-b", "run-b")
			send := func(path, body, person, signature string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.RemoteAddr = "172.18.0.5:40000"
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Internal-Token", token)
				if runToken != "" {
					req.Header.Set("X-Crewship-Run-Token", runToken)
				}
				if person != "" {
					req.Header.Set("X-Caller-User-Id", person)
				}
				if signature != "" {
					req.Header.Set("X-Caller-Signature", signature)
				}
				rr := httptest.NewRecorder()
				router.ServeHTTP(rr, req)
				return rr
			}

			calls := []struct {
				path, body string
				alone      int // 0 = whatever the crew's own setting gives
				mayAct     bool
			}{
				{"/api/v1/internal/routines/schedules?workspace_id=" + rig.ws + "&crew_id=crew-b", `{"name":"Nightly","target_pipeline_slug":"routine","cron_expr":"0 3 * * *","timezone":"UTC"}`,
					map[string]int{"strict": http.StatusForbidden, "guided": http.StatusCreated, "full": http.StatusCreated}[level], true},
				{"/api/v1/internal/skills/generate", `{}`, 0, true},
				{"/api/v1/internal/credentials", `{"name":"New key","value":"v","type":"API_KEY","provider":"ANTHROPIC"}`, http.StatusUnauthorized, false},
				{"/api/v1/internal/credentials/credential-b/rotate", `{"value":"v"}`, http.StatusUnauthorized, false},
			}
			for _, call := range calls {
				alone := send(call.path, call.body, "", "")
				if call.alone != 0 && alone.Code != call.alone {
					t.Fatalf("%s without a person: %d, want %d: %s", call.path, alone.Code, call.alone, fenceTrim(alone.Body.String()))
				}
				if strings.Contains(alone.Body.String(), "without proof") {
					t.Fatalf("%s without a person is refused for one: %s", call.path, fenceTrim(alone.Body.String()))
				}
				want := `"This request names a person without proof."`
				if call.mayAct {
					want = `"This request names a person without proof. Send it without X-Caller-User-Id to act as the agent."`
				}
				execOrFatal(t, rig.db, `DELETE FROM pipeline_schedules`)
				before := counts()
				for name, signature := range signatures {
					if got := send(call.path, call.body, owner, signature); got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), want) {
						t.Errorf("%s, %s: %d %s", call.path, name, got.Code, fenceTrim(got.Body.String()))
					}
				}

				// A token that is not valid is refused as such, with a person or not.
				runToken = "agtv2.x.y.z.0"
				if got := send(call.path, call.body, owner, ""); got.Code != http.StatusUnauthorized || strings.Contains(got.Body.String(), "without proof") {
					t.Errorf("%s, a made-up run token: %d %s", call.path, got.Code, fenceTrim(got.Body.String()))
				}
				runToken = rig.runToken("crew-a", "agent-a", "run-a")
				if got := send(call.path, call.body, owner, ""); got.Code != http.StatusUnauthorized {
					t.Errorf("%s, a run token of another crew: %d %s", call.path, got.Code, fenceTrim(got.Body.String()))
				}
				runToken = ""
				if got := send(call.path, call.body, owner, ""); got.Code != http.StatusForbidden {
					t.Errorf("%s, no run token: %d %s", call.path, got.Code, fenceTrim(got.Body.String()))
				}
				runToken = rig.runToken("crew-b", "agent-b", "run-b")
				if now := counts(); now != before {
					t.Errorf("%s: refused requests changed what is stored from %v to %v", call.path, before, now)
				}
			}

			noted := seen.unproven()
			if len(noted) != len(calls) {
				t.Errorf("journal has %d entries about an unproven person, want one for each of the %d routes", len(noted), len(calls))
			}
			for _, e := range noted {
				if e.WorkspaceID != rig.ws || e.CrewID != "crew-b" || e.Severity != journal.SeverityWarn || e.Payload["call"] == "" {
					t.Errorf("entry %+v", e)
				}
				if text := e.Summary + e.ActorID + e.AgentID + e.Payload["call"].(string); strings.Contains(text, owner) || strings.Contains(text, "credential-b") {
					t.Errorf("the entry repeats an id: %q", text)
				}
			}

			// A proven person is not noted, and a person without the right is refused
			// where the agent alone was not.
			member := seedMemberWithCapabilities(t, rig.db, rig.ws, "MEMBER", `["chat"]`, "chat-only-"+level)
			InvalidateCapabilityCache(rig.ws, member)
			if rr := send(calls[0].path, calls[0].body, member, internaltoken.SignCaller(token, rig.ws, member)); rr.Code != http.StatusForbidden {
				t.Errorf("a proven person without the right: %d %s", rr.Code, fenceTrim(rr.Body.String()))
			}
			if rr := send(calls[2].path, calls[2].body, owner, internaltoken.SignCaller(token, rig.ws, owner)); rr.Code != http.StatusCreated {
				t.Errorf("a proven person with the right: %d %s", rr.Code, fenceTrim(rr.Body.String()))
			}
			if got := len(seen.unproven()); got != len(noted) {
				t.Errorf("a proven person was noted as unproven")
			}
		})
	}
}

// TestUnprovenPersonIsRefusedOnEveryInternalRoute walks the registered internal
// routes: the answer is the same everywhere and no handler runs.
func TestUnprovenPersonIsRefusedOnEveryInternalRoute(t *testing.T) {
	rig := newCrewBoundaryRig(t)
	token := internaltoken.DeriveCrewToken(fenceInternalToken, rig.ws, "crew-b")
	walked := 0
	for pattern, methods := range rig.router.mux.Routes() {
		if !strings.HasPrefix(pattern, "/api/v1/internal/") {
			continue
		}
		path := regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(pattern, "x")
		for _, method := range methods {
			req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
			req.RemoteAddr = "172.18.0.5:40000"
			req.Header.Set("X-Internal-Token", token)
			req.Header.Set("X-Crewship-Run-Token", rig.runToken("crew-b", "agent-b", "run-b"))
			req.Header.Set("X-Caller-User-Id", "somebody")
			rr := httptest.NewRecorder()
			rig.router.ServeHTTP(rr, req)
			walked++
			if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "names a person without proof") {
				t.Errorf("%s %s: %d %s", method, pattern, rr.Code, fenceTrim(rr.Body.String()))
			}
		}
	}
	if walked < 60 {
		t.Errorf("only %d internal routes walked", walked)
	}
}

// TestSkillAdapter_DeniesUserWithoutCapability is the other half of
// PassesCapabilityGate: without it that test stays green when the gate is never
// asked.
func TestSkillAdapter_DeniesUserWithoutCapability(t *testing.T) {
	db := setupTestDB(t)
	wsID := seedTestWorkspace(t, db, seedTestUser(t, db))
	member := seedMemberWithCapabilities(t, db, wsID, "MEMBER", `["chat"]`, "chat-only-skill-deny")
	InvalidateCapabilityCache(wsID, member)
	r := httptest.NewRequest(http.MethodPost, "/?workspace_id="+wsID, strings.NewReader(`not json`))
	stampSignedCaller(r, forgedTestMaster, wsID, member)
	w := httptest.NewRecorder()
	NewSkillInternalAdapter(&SkillGenerateHandler{db: db, logger: slog.Default()}).Generate(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403: %s", w.Code, w.Body.String())
	}
}

// TestCallerHeaderIsReadInOnePlace keeps every reader of the header behind the
// signature check.
func TestCallerHeaderIsReadInOnePlace(t *testing.T) {
	allowed := map[string]bool{"caller_identity.go": true, "internal_credentials_mutate.go": true, "unproven_caller.go": true}
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no sources: %v", err)
	}
	found := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToLower(string(src)), `"x-caller-user-id"`) {
			continue
		}
		found++
		if !allowed[name] {
			t.Errorf("%s reads X-Caller-User-Id itself, use CallerUserIDFromRequest", name)
		} else if !strings.Contains(string(src), "verifyCallerSignature(") {
			t.Errorf("%s reads X-Caller-User-Id without checking its signature", name)
		}
	}
	if found != len(allowed) {
		t.Errorf("%d files read the header, expected %d", found, len(allowed))
	}
}
