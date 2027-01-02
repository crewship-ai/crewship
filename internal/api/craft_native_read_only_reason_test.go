package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

func TestCraftSheetReadOnlyReason(t *testing.T) {
	refused, broken := fmt.Errorf("page: %w", errCraftNativeAccess), errors.New("database is locked")
	for name, tc := range map[string]struct {
		preview         bool
		write           error
		personal, appOn bool
		want            string
	}{
		"may edit":                     {personal: true, appOn: true, want: ""},
		"no right to edit":             {write: refused, personal: true, appOn: true, want: "no_access"},
		"not the person's own Sheet":   {appOn: true, want: "no_access"},
		"editing is turned off":        {personal: true, want: "app_off"},
		"this release only shows it":   {preview: true, write: refused, want: "preview_only"},
		"the rights could not be read": {write: broken, personal: true, appOn: true, want: "unconfirmed"},
	} {
		if got := craftSheetReadOnlyReason(tc.preview, tc.write, tc.personal, tc.appOn); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A Sheet beside its chat that opens only to view says why, and one that can be
// edited says nothing.
func TestCraftChatSheetSessionSaysWhyItIsReadOnly(t *testing.T) {
	s := newSheetITScenario(t)
	s.send("Mark item 7 done", true)
	open := func(want string) {
		t.Helper()
		w := s.humanRequest(http.MethodPost, `{"chat_id":`+strconv.Quote(s.f.a.ChatID)+`}`, "", nil, s.m.human.sessions)
		var out craftNativeSessionResponse
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil || !out.RealtimeSheet || out.CanWrite != (want == "") || out.ReadOnlyReason != want {
			t.Fatalf("want %q: %d %s", want, w.Code, w.Body)
		}
	}
	d, db := s.m.documents, s.f.rig.db
	open("")
	p := newSheetRecalculations(d, db, newTestLogger(), nil)
	d.recalculations, s.m.human.recalculations = p, p
	open("")
	mustExec(t, db, `UPDATE sheet_recalculations SET state='pending',reason='' WHERE page_id='sheet-own'`)
	open("results")
	mustExec(t, db, `UPDATE sheet_recalculations SET cells='not a list' WHERE page_id='sheet-own'`)
	open("unconfirmed")
	mustExec(t, db, `DELETE FROM sheet_recalculations WHERE page_id='sheet-own'`)
	open("")
	apps := s.m.human.apps
	s.m.human.apps = craftAppsStoredOn(t, db, craftapps.Sheet)
	open("")
	policy := &craftapps.Policy{}
	if _, _, err := policy.Set(t.Context(), db, craftapps.Sheet, craftapps.Disabled, "admin", 0); err != nil {
		t.Fatal(err)
	}
	s.m.human.apps = newCraftAppsGate(policy, db)
	open("app_off")
	s.m.human.apps = apps
	open("")
}
