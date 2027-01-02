package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func TestCraftNativeAgentTaskDefaultOffOverRealRouter(t *testing.T) {
	f, native, _ := craftNativeHTTPFixture(t)
	token := mintIngressScopedToken(t, f.db, f.userID, "native-agent-task-off", "pages:*")
	clockCalls := 0
	router, err := NewRouter(f.db, "native-agent-task-original-secret-32", newTestLogger(), WithCraftNativeHTTP(CraftNativeHTTPConfig{Enabled: true, AgentsEnabled: false, newOwnerClock: func() (mooring.OwnerClock, error) { clockCalls++; return native.clock, nil }}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	if clockCalls != 1 || !router.craftNativeHTTP.enabled || router.craftNativeHTTP.agents.enabled || router.craftNativeHTTP.clock != native.clock {
		t.Fatal("real-router test must enable the editor with injected deterministic clock and keep agents disabled")
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/@native-page/craft/tasks?workspace_id="+f.wsID, strings.NewReader(`{"chat_id":"chat","message_id":"message","whole_document":true}`))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("default-off native agent task must refuse explicitly: status=%d body=%s", w.Code, w.Body)
	}
}

func TestCraftNativeRouterClockFactoryErrorFailsClosed(t *testing.T) {
	f, _, _ := craftNativeHTTPFixture(t)
	sentinel := errors.New("deterministic native owner clock unavailable")
	calls := 0
	router, err := NewRouter(f.db, "native-agent-task-original-secret-32", newTestLogger(), WithCraftNativeHTTP(CraftNativeHTTPConfig{Enabled: true, AgentsEnabled: false, newOwnerClock: func() (mooring.OwnerClock, error) { calls++; return nil, sentinel }}))
	if router != nil {
		router.Shutdown()
	}
	if !errors.Is(err, sentinel) || calls != 1 || router != nil {
		t.Fatalf("native clock failure must refuse router startup: calls=%d router=%v err=%v", calls, router != nil, err)
	}
}

// With only downloadable release components (#5315), a system without a
// suspend-aware clock still starts: Word and Sheet are unavailable and say
// why, and nothing can be installed. An operator's explicit native profile
// keeps refusing to start (above).
// Release components without a clock leave the server running. A system
// Crewship has no clock for and a clock this server could not read are told
// apart; the cause goes to the administrator, not to the reader.
func TestCraftNativeClockFailureWithReleaseComponentsStartsUnavailable(t *testing.T) {
	for _, c := range []struct {
		name            string
		err             error
		reason          craftapps.Reason
		detail          string
		says, saysNot   string
		message, andNot string
	}{
		{"unsupported system", fmt.Errorf("start: %w", mooring.ErrOwnerClockUnsupported), craftapps.ReasonClockUnsupported, "", `"server_unsupported":true`, "server_failed", "operating system", "could not read"},
		{"clock not readable", errors.New("sysctl refused"), craftapps.ReasonClockUnreadable, "sysctl refused", `"server_failed":true`, "server_unsupported", "could not read", "operating system"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, _, _ := craftNativeHTTPFixture(t)
			install := func(context.Context, string, io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error) {
				t.Fatal("install called without a clock")
				return CraftNativeDocumentProfile{}, craftapps.Component{}, nil
			}
			router, err := NewRouter(f.db, "native-agent-task-original-secret-32", newTestLogger(), WithCraftNativeHTTP(CraftNativeHTTPConfig{
				Enabled: true, AgentsEnabled: true, Install: install,
				Components:    map[string]craftapps.Component{craftapps.Word: {Reason: craftapps.ReasonNotInstalled}},
				newOwnerClock: func() (mooring.OwnerClock, error) { return nil, c.err }}))
			if err != nil {
				t.Fatalf("release components without a clock refused startup: %v", err)
			}
			t.Cleanup(router.Shutdown)
			word := router.craftNativeHTTPConfig.Components[craftapps.Word]
			if router.craftNativeHTTP.enabled || router.craftNativeHTTPConfig.Install != nil || word.Reason != c.reason || word.Detail != c.detail {
				t.Fatalf("without a clock: enabled=%v component=%+v", router.craftNativeHTTP.enabled, word)
			}
			if (&CraftAppsAdminHandler{r: router}).installable(craftapps.Word) {
				t.Fatal("installable without a clock")
			}
			r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/availability", nil)
			r.SetPathValue("slug", "native-page")
			w := httptest.NewRecorder()
			router.craftNativeHTTP.availability(w, r)
			body := w.Body.String()
			if w.Code != 200 || !strings.Contains(body, `"enabled":false`) || !strings.Contains(body, c.says) || strings.Contains(body, c.saysNot) || strings.Contains(body, "sysctl") {
				t.Fatalf("availability without a clock: %d %s", w.Code, body)
			}
			if m := word.Reason.Message(); !strings.Contains(m, c.message) || strings.Contains(m, c.andNot) || !strings.Contains(m, "Documents are kept") {
				t.Fatalf("an administrator reads %q", m)
			}
		})
	}
}
