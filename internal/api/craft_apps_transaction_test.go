package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// craftAppsStoredOn turns the applications on in the database, so that every
// check of a setting has to read it there.
func craftAppsStoredOn(t *testing.T, db *sql.DB, subjects ...string) *craftAppsGate {
	t.Helper()
	policy := &craftapps.Policy{}
	for _, subject := range subjects {
		if _, _, err := policy.Set(t.Context(), db, subject, craftapps.Enabled, "admin", 0); err != nil {
			t.Fatal(err)
		}
	}
	return newCraftAppsGate(policy, db)
}

// craftOneConnection leaves db a single connection. A request that asks for a second
// one while it holds a transaction can then never finish.
func craftOneConnection(t *testing.T, db *sql.DB, ctx context.Context) context.Context {
	t.Helper()
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.SetMaxOpenConns(5) })
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	t.Cleanup(cancel)
	return bounded
}

func craftAvailabilityAnswer(t *testing.T, m *craftNativeHTTP, ctx context.Context) craftNativeAvailabilityResponse {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/availability", nil).WithContext(ctx)
	r.SetPathValue("slug", "native-page")
	w := httptest.NewRecorder()
	m.availability(w, r)
	var out craftNativeAvailabilityResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("availability: %d %s", w.Code, w.Body)
	}
	return out
}

func craftAvailabilityIsOpen(t *testing.T, out craftNativeAvailabilityResponse) {
	t.Helper()
	if !out.Enabled || !out.CanEdit || out.EditRefusal != "" || out.Applications[craftapps.Word] != craftapps.ModeOpen {
		t.Fatalf("availability with Word on: %+v", out)
	}
}

func TestCraftAvailabilityReadsSettingsInItsTransaction(t *testing.T) {
	f, m, ctx := craftNativeHTTPFixture(t)
	m.apps = craftAppsStoredOn(t, f.db, craftapps.Word)
	craftAvailabilityIsOpen(t, craftAvailabilityAnswer(t, m, craftOneConnection(t, f.db, ctx)))
}

func TestCraftAvailabilityDoesNotWaitForAWriter(t *testing.T) {
	f, m, ctx := craftNativeHTTPFixture(t)
	m.apps = craftAppsStoredOn(t, f.db, craftapps.Word)
	writer, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	craftAvailabilityIsOpen(t, craftAvailabilityAnswer(t, m, bounded))
}

func TestCraftChatSheetReadsSettingsInItsTransaction(t *testing.T) {
	t.Run("session", func(t *testing.T) {
		s := newSheetITScenario(t)
		s.m.human.apps = craftAppsStoredOn(t, s.f.rig.db, craftapps.Sheet)
		s.send("Mark item 7 done", true)
		s.human = craftOneConnection(t, s.f.rig.db, s.human)
		w := s.humanRequest(http.MethodPost, `{"chat_id":`+strconv.Quote(s.f.a.ChatID)+`}`, "", nil, s.m.human.sessions)
		var out craftNativeSessionResponse
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil || !out.RealtimeSheet || !out.CanWrite {
			t.Fatalf("session: %d %s", w.Code, w.Body)
		}
	})
	t.Run("agent access", func(t *testing.T) {
		s := newSheetITScenario(t)
		s.m.human.apps = craftAppsStoredOn(t, s.f.rig.db, craftapps.Sheet, craftapps.Agents)
		s.human = craftOneConnection(t, s.f.rig.db, s.human)
		if out := s.sitAgentAccess("sheet-own"); !out.Allowed {
			t.Fatalf("agent access: %+v", out)
		}
	})
}
