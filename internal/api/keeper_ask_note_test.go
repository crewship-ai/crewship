package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/keeper"
)

// The card of a requested credential says what is needed to answer it. The
// judge's own words can repeat the chat, and the people who answer do not have to
// be in it. The request can be answered either way without them.
func TestACredentialRequestIsAnsweredWithoutTheWordsOfTheJudge(t *testing.T) {
	for _, answer := range []string{"supply", "reject"} {
		t.Run(answer, func(t *testing.T) {
			f := newSupplyFixture(t)
			f.h.SetCredentialAskJudge(&stubAskJudge{resp: keeper.GatekeeperResponse{Decision: string(keeper.DecisionEscalate), Reason: "zebra", RiskScore: 5}})
			escID, credID := f.ask(t, `{"name":"PG_PASSWORD","type":"SECRET","security_level":3,"purpose":"read the orders table"}`)
			if credID == "" {
				t.Fatal("no credential to fill in")
			}
			var card, stored string
			if err := f.h.db.QueryRow(`SELECT title||COALESCE(body_md,'')||COALESCE(payload_json,'') FROM inbox_items WHERE source_id=?`, escID).Scan(&card); err != nil {
				t.Fatal(err)
			}
			if err := f.h.db.QueryRow(`SELECT reason||COALESCE(context,'')||COALESCE(metadata,'') FROM escalations WHERE id=?`, escID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			entries, _ := json.Marshal(f.journal.entries)
			for where, text := range map[string]string{"card": card, "request": stored, "journal": string(entries)} {
				if strings.Contains(text, "zebra") {
					t.Errorf("%s repeats the judge: %s", where, text)
				}
			}
			for _, needed := range []string{"PG_PASSWORD", "read the orders table", "The Keeper flagged this request for your review."} {
				if !strings.Contains(card+stored, needed) {
					t.Errorf("%q is missing: %s %s", needed, card, stored)
				}
			}
			var rr *httptest.ResponseRecorder
			want := "ACTIVE"
			if answer == "supply" {
				rr = f.supply(t, escID, map[string]any{"value": "the-value"})
			} else {
				rr, want = f.resolve(t, escID, map[string]any{"action": "reject"}), "REJECTED"
			}
			if rr.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", answer, rr.Code, rr.Body)
			}
			if got := f.resolveState(t, escID, credID); got.escalation != "RESOLVED" || got.credential != want || got.inbox != "resolved" {
				t.Errorf("after %s: %+v", answer, got)
			}
		})
	}
}

// An answer that cannot be read can hold anything, the judge's words too.
func TestAnUnreadableAnswerOfTheJudgeIsNotPassedOn(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   int
		passed bool
	}{
		"not JSON":  {http.StatusOK, `reason: zebra`, http.StatusInternalServerError, false},
		"cut":       {http.StatusOK, `{"decision":"DENY","reason":"zebra`, http.StatusInternalServerError, false},
		"list":      {http.StatusOK, `["zebra"]`, http.StatusInternalServerError, false},
		"null":      {http.StatusOK, `null`, http.StatusInternalServerError, false},
		"no ruling": {http.StatusOK, `{"reason":"zebra"}`, http.StatusInternalServerError, false},
		"refusal":   {http.StatusNotFound, `{"error":"credential not found"}`, http.StatusNotFound, true},
	} {
		answer := &bufferedResponse{header: http.Header{"X-Zebra": {"zebra"}}, status: tc.status}
		answer.body.WriteString(tc.body)
		w := httptest.NewRecorder()
		writeKeeperOutcome(w, answer, nil)
		told := w.Body.String()
		if w.Code != tc.want || tc.passed != (strings.TrimSpace(told) == tc.body) || !strings.Contains(told, "error") || strings.Contains(told, "zebra") || w.Header().Get("X-Zebra") != "" {
			t.Errorf("%s: %d %v %s", name, w.Code, w.Header(), told)
		}
	}
}

func TestKeeperRefusalOnlyReturnsJSONErrorAndRetry(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"error", `{"error":"missing <tag> & name","reason":"private","decision":"DENY"}`, "missing <tag> & name"},
		{"malformed", `{"error":"private"} trailing`, "the refusal of the Keeper could not be read"},
		{"wrong type", `{"error":{"text":"private"}}`, "the refusal of the Keeper could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := &bufferedResponse{status: http.StatusTooManyRequests, header: http.Header{"Content-Type": {"text/html"}, "Retry-After": {"17"}, "Set-Cookie": {"private"}}}
			answer.body.WriteString(tc.body)
			w := httptest.NewRecorder()
			writeKeeperOutcome(w, answer, func(map[string]any) { t.Fatal("unexpected success callback") })
			if w.Code != http.StatusTooManyRequests || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Retry-After") != "17" || len(w.Header()) != 2 {
				t.Fatalf("status %d headers %v", w.Code, w.Header())
			}
			var got map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != 1 || got["error"] != tc.want || strings.Contains(w.Body.String(), "<") {
				t.Fatalf("unexpected refusal: %s", w.Body)
			}
		})
	}
}
