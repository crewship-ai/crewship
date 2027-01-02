package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
	"github.com/crewship-ai/crewship/internal/llm"
	"github.com/crewship-ai/crewship/internal/policy"
)

// judgeModel is the model behind a review. It keeps what it was asked.
type judgeModel struct {
	answer string
	down   bool
	asked  string
}

func (m *judgeModel) Name() string { return "judge" }
func (m *judgeModel) Complete(_ context.Context, r llm.Request) (*llm.Response, error) {
	b, _ := json.Marshal(r)
	m.asked = string(b)
	if m.down {
		return nil, errors.New("connection refused")
	}
	return &llm.Response{Content: m.answer, InputToks: 10, OutputToks: 5, UsageKnown: true}, nil
}
func (m *judgeModel) Stream(ctx context.Context, r llm.Request, h func(llm.StreamEvent) error) (*llm.Response, error) {
	return m.Complete(ctx, r)
}

type judgeJournal struct{}

func (judgeJournal) Emit(context.Context, journal.Entry) (string, error) { return "", nil }
func (judgeJournal) Flush(context.Context) error                         { return nil }

// judgeRig runs the reviews over the cost ledger, as the server does. The agent
// and the crew have names that are not their IDs.
func judgeRig(t *testing.T, m *judgeModel, mode string) (*KeeperPhase2Handler, *sql.DB) {
	t.Helper()
	db, _ := kp2DB(t)
	execOrFatal(t, db, `UPDATE crews SET behavior_mode=? WHERE id='cr1'`, mode)
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('cr2','ws1','Elsewhere','elsewhere')`)
	execOrFatal(t, db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug) VALUES('a2','cr2','ws1','Stranger','stranger')`)
	gk := gatekeeper.New(llm.Middleware(m, judgeJournal{}, db), "judge-model", kp2Logger())
	return NewKeeperPhase2Handler(db, "tok", policy.NewResolver(db), gatekeeper.NewSkillReviewEvaluator(gk, kp2Logger()), gatekeeper.NewBehaviorEvaluator(gk, kp2Logger()),
		gatekeeper.NewMemoryHealthEvaluator(gk, kp2Logger()), gatekeeper.NewNegativeLearningEvaluator(gk, kp2Logger()), kp2Logger()), db
}

func askJudge(t *testing.T, f http.HandlerFunc, body any) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/internal/keeper/review", mustJSON(t, body))
	f(w, r.WithContext(context.WithValue(r.Context(), ctxWorkspaceID, "ws1")))
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return out
}

// reviewStored is the agent in the stored request and in its history, once when
// they agree.
func reviewStored(t *testing.T, db *sql.DB, id any) string {
	t.Helper()
	var stored, history string
	if err := db.QueryRow(`SELECT COALESCE(requesting_agent_id,'nobody'),(SELECT COALESCE(MAX(NULLIF(requesting_agent_id,'')),'nobody') FROM keeper_request_events WHERE request_id=r.id) FROM keeper_requests r WHERE id=?`, id).Scan(&stored, &history); err != nil {
		t.Fatal(err)
	}
	if stored != history {
		return stored + ", in its history " + history
	}
	return stored
}

// reviewCard is the agent and the title of the inbox item, empty without one.
func reviewCard(t *testing.T, db *sql.DB, id any) string {
	t.Helper()
	var card string
	err := db.QueryRow(`SELECT COALESCE(NULLIF(json_extract(payload_json,'$.agent_id'),''),'nobody')||': '||title FROM inbox_items WHERE source_id=?`, id).Scan(&card)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return card
}

func billedTo(t *testing.T, db *sql.DB) string {
	t.Helper()
	var rows int
	var who string
	if err := db.QueryRow(`SELECT COUNT(*),COALESCE(MAX(COALESCE(crew_id,'no crew')||'/'||COALESCE(agent_id,'no agent')),'nobody') FROM cost_ledger WHERE workspace_id='ws1'`).Scan(&rows, &who); err != nil {
		t.Fatal(err)
	}
	if rows > 1 {
		t.Fatalf("%d calls were billed", rows)
	}
	return who
}

// The verdict of the model decides, and the call is billed to the agent it is
// about, one that failed included. The name of the agent used to be billed instead
// of its ID, which the ledger refused, so every verdict was thrown away as a judge
// out of reach.
func TestBehaviorReviewUsesTheVerdictAndBillsTheAgent(t *testing.T) {
	for _, c := range []struct {
		verdict, mode, want string
		block               bool
		cards               int
		billed              string
	}{
		{"ALLOW", "warn", "ALLOW", false, 0, "cr1/a1"},
		{"ALLOW", "block", "ALLOW", false, 0, "cr1/a1"},
		{"WARN", "warn", "WARN", false, 1, "cr1/a1"},
		{"WARN", "block", "WARN", false, 1, "cr1/a1"},
		{"DENY", "warn", "DENY", false, 1, "cr1/a1"},
		{"DENY", "block", "DENY", true, 1, "cr1/a1"},
		{"", "warn", "ESCALATE", false, 1, "cr1/a1"},
		{"", "block", "ESCALATE", false, 1, "cr1/a1"},
	} {
		name := c.verdict
		if name == "" {
			name = "judge down"
		}
		t.Run(name+" "+c.mode, func(t *testing.T) {
			m := &judgeModel{answer: `{"decision":"` + c.verdict + `","reason":"because","risk":4}`, down: c.verdict == ""}
			h, db := judgeRig(t, m, c.mode)
			got := askJudge(t, h.HandleBehavior, behaviorBody{WorkspaceID: "ws1", CrewID: "cr1", AgentID: "a1", AgentName: "Made up", CrewName: "Made up", ToolName: "Bash", ToolArgsSnippet: "ls"})
			if got["decision"] != c.want || got["should_block"] != c.block {
				t.Errorf("decision %v, block %v; want %s, %v", got["decision"], got["should_block"], c.want, c.block)
			}
			var cards int
			if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE source_id=?`, got["request_id"]).Scan(&cards); err != nil || cards != c.cards {
				t.Errorf("%d cards in the inbox, want %d (%v)", cards, c.cards, err)
			}
			if stored := reviewStored(t, db, got["request_id"]); stored != "a1" {
				t.Errorf("the record is about %s", stored)
			}
			if card := reviewCard(t, db, got["request_id"]); c.cards > 0 && card != "a1: Behavior monitor: Worker on Bash ("+c.want+")" {
				t.Errorf("the card says %q", card)
			}
			if who := billedTo(t, db); who != c.billed {
				t.Errorf("billed to %s, want %s", who, c.billed)
			}
			if !strings.Contains(m.asked, `Agent: \\\"Worker\\\" (crew: \\\"Ops\\\")`) && !strings.Contains(m.asked, `Agent: \"Worker\" (crew: \"Ops\")`) {
				t.Errorf("the model was not told the names: %.600s", m.asked)
			}
		})
	}
}

// Where a denial goes depends on the level and the mode, as the settings say. The
// record is kept in each case.
func TestDeniedToolCallGoesWhereTheSettingsSay(t *testing.T) {
	for _, c := range []struct{ level, mode, card string }{
		{"strict", "warn", "open"}, {"guided", "warn", "open"}, {"trusted", "warn", "open"}, {"full", "warn", "none"},
		{"strict", "block", "blocking"}, {"guided", "block", "blocking"}, {"trusted", "block", "none"},
	} {
		t.Run(c.level+" "+c.mode, func(t *testing.T) {
			h, db := judgeRig(t, &judgeModel{answer: `{"decision":"DENY","reason":"because","risk":4}`}, "warn")
			execOrFatal(t, db, `UPDATE crews SET autonomy_level=?, behavior_mode=? WHERE id='cr1'`, c.level, c.mode)
			got := askJudge(t, h.HandleBehavior, behaviorBody{WorkspaceID: "ws1", CrewID: "cr1", AgentID: "a1", ToolName: "Bash"})
			var card string
			if err := db.QueryRow(`SELECT COALESCE((SELECT CASE blocking WHEN 1 THEN 'blocking' ELSE 'open' END FROM inbox_items WHERE source_id=r.id),'none') FROM keeper_requests r WHERE id=? AND decision='DENY'`, got["request_id"]).Scan(&card); err != nil {
				t.Fatal(err)
			}
			if card != c.card || got["should_block"] != (c.mode == "block") {
				t.Errorf("card %s, should_block %v; want %s, %v", card, got["should_block"], c.card, c.mode == "block")
			}
		})
	}
}

// Every review is billed to the crew it is about, and to an agent only when it
// is about one of that crew.
func TestEveryKeeperReviewIsBilled(t *testing.T) {
	for name, c := range map[string]struct {
		handler func(*KeeperPhase2Handler) http.HandlerFunc
		body    any
		billed  string
		card    string
	}{
		"skill":                 {func(h *KeeperPhase2Handler) http.HandlerFunc { return h.HandleSkillReview }, skillReviewBody{WorkspaceID: "ws1", CrewID: "cr1", SkillID: "sk", SkillName: "x", LifecycleState: "active", Assignments: 1}, "cr1/no agent", "nobody: Skill review: x (DENY)"},
		"skill, no crew":        {func(h *KeeperPhase2Handler) http.HandlerFunc { return h.HandleSkillReview }, skillReviewBody{WorkspaceID: "ws1", SkillID: "sk", SkillName: "x", LifecycleState: "active", Assignments: 1}, "no crew/no agent", "nobody: Skill review: x (DENY)"},
		"memory":                {func(h *KeeperPhase2Handler) http.HandlerFunc { return h.HandleMemoryHealth }, memoryHealthBody{WorkspaceID: "ws1", CrewID: "cr1", CrewName: "Made up", AgentName: "Made up"}, "cr1/no agent", ""},
		"learning":              {func(h *KeeperPhase2Handler) http.HandlerFunc { return h.HandleNegativeLearning }, negativeLearningBody{WorkspaceID: "ws1", CrewID: "cr1", AgentID: "a1", AgentName: "Made up", CrewName: "Made up", Trigger: "run_failed", FailureSnippet: "disk full"}, "cr1/a1", "a1: Negative learning DENY: Worker (run_failed)"},
		"behavior":              {func(h *KeeperPhase2Handler) http.HandlerFunc { return h.HandleBehavior }, behaviorBody{WorkspaceID: "ws1", CrewID: "cr1", AgentID: "a1", AgentName: "Made up", ToolName: "Bash"}, "cr1/a1", "a1: Behavior monitor: Worker on Bash (DENY)"},
		"behavior, unnamed":     {func(h *KeeperPhase2Handler) http.HandlerFunc { return h.HandleBehavior }, behaviorBody{WorkspaceID: "ws1", CrewID: "cr1", ToolName: "Bash"}, "cr1/no agent", "nobody: Behavior monitor: an agent on Bash (DENY)"},
		"another crew's":        {func(h *KeeperPhase2Handler) http.HandlerFunc { return h.HandleBehavior }, behaviorBody{WorkspaceID: "ws1", CrewID: "cr1", AgentID: "a2", AgentName: "Worker", ToolName: "Bash"}, "cr1/no agent", "nobody: Behavior monitor: an agent on Bash (DENY)"},
		"another crew's lesson": {func(h *KeeperPhase2Handler) http.HandlerFunc { return h.HandleNegativeLearning }, negativeLearningBody{WorkspaceID: "ws1", CrewID: "cr1", AgentID: "a2", AgentName: "Worker", Trigger: "run_failed", FailureSnippet: "disk full"}, "cr1/no agent", "nobody: Negative learning DENY: an agent (run_failed)"},
	} {
		t.Run(name, func(t *testing.T) {
			m := &judgeModel{answer: `{"decision":"DENY","reason":"because","risk":4}`}
			h, db := judgeRig(t, m, "warn")
			got := askJudge(t, c.handler(h), c.body)
			if m.asked == "" {
				t.Fatal("the model was not asked")
			}
			if who := billedTo(t, db); who != c.billed {
				t.Errorf("billed to %s, want %s; %v", who, c.billed, got)
			}
			if stored := reviewStored(t, db, got["request_id"]); !strings.HasSuffix(c.billed, strings.Replace("/"+stored, "nobody", "no agent", 1)) {
				t.Errorf("the record is about %s, billed to %s", stored, c.billed)
			}
			if card := reviewCard(t, db, got["request_id"]); card != c.card {
				t.Errorf("the card says %q, want %q", card, c.card)
			}
			if strings.Contains(m.asked, "Made up") {
				t.Error("the model was told a name from the request")
			}
			if got["decision"] != "DENY" {
				t.Errorf("the verdict was not used: %v", got)
			}
		})
	}
}
