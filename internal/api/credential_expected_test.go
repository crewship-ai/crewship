package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCredentialUpdate_Expected(t *testing.T) {
	h, db := newCredHandler(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	for _, crew := range []string{"crew-a", "crew-b", "crew-c"} {
		covCMSeedCrew(t, db, wsID, crew)
	}
	patch := func(t *testing.T, role, id string, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return covCMUpdate(t, h, userID, wsID, role, id, string(raw))
	}
	current := func(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var body struct {
			Code    string         `json:"code"`
			Current map[string]any `json:"current"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || rr.Code != http.StatusConflict || body.Code != "changed_elsewhere" {
			t.Fatalf("answer = %d %s, want 409 changed_elsewhere", rr.Code, rr.Body)
		}
		return body.Current
	}

	// Each field: what it was, what somebody else stored, what this edit sends.
	for i, c := range []struct {
		field              string
		start, theirs, own any
	}{
		{"name", "start", "theirs", "mine"},
		{"description", nil, "theirs", "mine"},
		{"provider", "GITHUB", "GITLAB", "SLACK"},
		{"tags", []string{"b", "a"}, []string{"a", "c"}, []string{"a", "d"}},
		{"token_expires_at", "2026-12-30T00:00:00Z", "2027-01-30T00:00:00Z", "2027-02-20T00:00:00Z"},
		{"username", nil, "theirs", "mine"},
		{"scope", "WORKSPACE", "CREW", "PERSONAL"},
		{"crew_ids", []string{"crew-b", "crew-a"}, []string{"crew-c"}, []string{"crew-a"}},
	} {
		t.Run(c.field, func(t *testing.T) {
			id := "field-" + string(rune('a'+i))
			seedCredentialEnc(t, db, wsID, userID, id, "start-"+id, "s3cret")
			for _, v := range []any{c.start, c.theirs} {
				if rr := patch(t, "OWNER", id, map[string]any{c.field: v}); rr.Code != http.StatusOK {
					t.Fatalf("set %v: %d %s", v, rr.Code, rr.Body)
				}
			}
			rr := patch(t, "OWNER", id, map[string]any{c.field: c.own, "expected": map[string]any{c.field: c.start}})
			got := current(t, rr)
			want := map[string]any{}
			raw, _ := json.Marshal(map[string]any{c.field: c.theirs})
			_ = json.Unmarshal(raw, &want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("current = %v, want %v", got, want)
			}
			if strings.Contains(rr.Body.String(), "s3cret") {
				t.Error("the answer holds the secret value")
			}
			// Nothing was written: the other value is still what an edit starts from.
			for attempt := range 2 { // the second is a repeat after a lost answer
				if rr := patch(t, "OWNER", id, map[string]any{c.field: c.own, "expected": map[string]any{c.field: c.theirs}}); rr.Code != http.StatusOK {
					t.Errorf("save %d from the current value: %d %s", attempt+1, rr.Code, rr.Body)
				}
			}
		})
	}

	// The scope is decided by the crews in the request, whatever it says itself.
	for name, crews := range map[string]map[string]any{
		"crew_ids": {"crew_ids": []string{}}, "legacy crew_id": {"crew_id": nil},
	} {
		t.Run("compares the scope that is really stored, "+name, func(t *testing.T) {
			id := "scope-" + strings.ReplaceAll(name, " ", "-")
			seedCredentialEnc(t, db, wsID, userID, id, id, "v")
			if rr := patch(t, "OWNER", id, map[string]any{"crew_ids": []string{"crew-a"}}); rr.Code != http.StatusOK {
				t.Fatalf("%d %s", rr.Code, rr.Body)
			}
			body := map[string]any{"scope": "CREW", "expected": map[string]any{"scope": "WORKSPACE"}}
			for k, v := range crews {
				body[k] = v
			}
			if got := current(t, patch(t, "OWNER", id, body)); !reflect.DeepEqual(got, map[string]any{"scope": "CREW"}) {
				t.Errorf("current = %v, want the stored scope", got)
			}
			var scope string
			if err := db.QueryRow(`SELECT scope FROM credentials WHERE id = ?`, id).Scan(&scope); err != nil || scope != "CREW" {
				t.Errorf("scope = %q %v, want CREW untouched", scope, err)
			}
			// Without expected the same request works as before.
			delete(body, "expected")
			if rr := patch(t, "OWNER", id, body); rr.Code != http.StatusOK {
				t.Errorf("without expected: %d %s", rr.Code, rr.Body)
			}
		})
	}

	t.Run("compares the crews of a legacy crew_id", func(t *testing.T) {
		seedCredentialEnc(t, db, wsID, userID, "legacy", "legacy", "v")
		if rr := patch(t, "OWNER", "legacy", map[string]any{"crew_ids": []string{"crew-b"}}); rr.Code != http.StatusOK {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		got := current(t, patch(t, "OWNER", "legacy", map[string]any{"crew_id": "crew-a", "expected": map[string]any{"crew_ids": []string{"crew-c"}}}))
		if !reflect.DeepEqual(got, map[string]any{"crew_ids": []any{"crew-b"}}) {
			t.Errorf("current = %v", got)
		}
	})

	t.Run("compares the expiry a new login brings", func(t *testing.T) {
		login := func(in time.Duration) string { return plCodexAuthJSON(t, plFakeJWT(t, "plus", time.Now().Add(in))) }
		code, created := plCreate(t, h, userID, wsID, map[string]any{"name": "seat", "type": "PROVIDER_LOGIN", "provider": "OPENAI", "mode": "subscription", "value": login(time.Hour)})
		if code != http.StatusCreated {
			t.Fatalf("create: %d", code)
		}
		id := created["id"].(string)
		var stored string
		if err := db.QueryRow(`SELECT token_expires_at FROM credentials WHERE id = ?`, id).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		// The request names the stored expiry, but the login replaces it.
		body := map[string]any{"value": login(48 * time.Hour), "mode": "subscription", "token_expires_at": stored, "expected": map[string]any{"token_expires_at": "2020-01-01"}}
		if got := current(t, patch(t, "OWNER", id, body)); !reflect.DeepEqual(got, map[string]any{"token_expires_at": stored}) {
			t.Errorf("current = %v, want %s", got, stored)
		}
		body["expected"] = map[string]any{"token_expires_at": stored}
		if rr := patch(t, "OWNER", id, body); rr.Code != http.StatusOK {
			t.Errorf("from the stored expiry: %d %s", rr.Code, rr.Body)
		}
	})

	t.Run("a tag with a line break is not two tags", func(t *testing.T) {
		seedCredentialEnc(t, db, wsID, userID, "lf", "lf", "v")
		if rr := patch(t, "OWNER", "lf", map[string]any{"tags": []string{"a", "b"}}); rr.Code != http.StatusOK {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		current(t, patch(t, "OWNER", "lf", map[string]any{"tags": []string{"x"}, "expected": map[string]any{"tags": []string{"a\nb"}}}))
	})

	t.Run("the same value in another form is no conflict", func(t *testing.T) {
		seedCredentialEnc(t, db, wsID, userID, "same", "same", "v")
		if rr := patch(t, "OWNER", "same", map[string]any{"tags": []string{"a", "b"}, "token_expires_at": "2026-12-30T10:00:00+02:00"}); rr.Code != http.StatusOK {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		rr := patch(t, "OWNER", "same", map[string]any{
			"tags": []string{"x"}, "description": "x", "token_expires_at": "2027-01-01T00:00:00Z",
			"expected": map[string]any{"tags": []string{"B", "a"}, "description": "", "token_expires_at": "2026-12-30"},
		})
		if rr.Code != http.StatusOK {
			t.Errorf("%d %s, want 200", rr.Code, rr.Body)
		}
	})

	t.Run("the day of an expiry is the one its own text shows", func(t *testing.T) {
		// In UTC this is still the 26th; the form shows the 27th.
		seedCredentialEnc(t, db, wsID, userID, "offset", "offset", "v")
		if rr := patch(t, "OWNER", "offset", map[string]any{"token_expires_at": "2026-12-27T00:30:00+01:00"}); rr.Code != http.StatusOK {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		// Somebody who still sees the 26th started from another value.
		current(t, patch(t, "OWNER", "offset", map[string]any{
			"token_expires_at": "2026-12-29T00:00:00Z", "expected": map[string]any{"token_expires_at": "2026-12-26"},
		}))
		if rr := patch(t, "OWNER", "offset", map[string]any{
			"token_expires_at": "2026-12-29T00:00:00Z", "expected": map[string]any{"token_expires_at": "2026-12-27"},
		}); rr.Code != http.StatusOK {
			t.Errorf("%d %s, want 200", rr.Code, rr.Body)
		}
	})

	t.Run("compares every stored tag, over the limit too", func(t *testing.T) {
		seedCredentialEnc(t, db, wsID, userID, "many", "many", "v")
		// Stored before the limit; somebody has just removed "i".
		execOrFatal(t, db, `UPDATE credentials SET tags = '["a","b","c","d","e","f","g","h"]' WHERE id = 'many'`)
		current(t, patch(t, "OWNER", "many", map[string]any{
			"tags":     []string{"b", "c", "d", "e", "f", "g", "h", "i"},
			"expected": map[string]any{"tags": []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}},
		}))
	})

	t.Run("without expected the update is unconditional", func(t *testing.T) {
		seedCredentialEnc(t, db, wsID, userID, "plain", "plain", "v")
		for _, name := range []string{"theirs-plain", "mine-plain"} {
			if rr := patch(t, "MANAGER", "plain", map[string]any{"name": name}); rr.Code != http.StatusOK {
				t.Errorf("%s: %d %s", name, rr.Code, rr.Body)
			}
		}
	})

	t.Run("refuses what it cannot compare", func(t *testing.T) {
		seedCredentialEnc(t, db, wsID, userID, "bad", "bad", "s3cret")
		for name, body := range map[string]map[string]any{
			"the value":     {"value": "new", "expected": map[string]any{"value": "guess"}},
			"unsent field":  {"name": "x", "expected": map[string]any{"description": "d"}},
			"unknown field": {"name": "x", "nope": "x", "expected": map[string]any{"nope": "x"}},
			"wrong type":    {"name": "x", "expected": map[string]any{"name": 1}},
			"not an object": {"name": "x", "expected": "bad"},
		} {
			if rr := patch(t, "OWNER", "bad", body); rr.Code != http.StatusBadRequest || strings.Contains(rr.Body.String(), "guess") {
				t.Errorf("%s: %d %s, want 400", name, rr.Code, rr.Body)
			}
		}
	})

	t.Run("tells nothing to somebody who may not read or change it", func(t *testing.T) {
		seedCredentialEnc(t, db, wsID, userID, "login", "hidden-name", "v")
		execOrFatal(t, db, `UPDATE credentials SET type = 'PROVIDER_LOGIN', provider = 'OPENAI' WHERE id = 'login'`)
		seedCredentialEnc(t, db, wsID, userID, "ordinary", "ordinary-name", "v")
		for _, c := range []struct{ role, id string }{{"MANAGER", "login"}, {"MEMBER", "ordinary"}, {"VIEWER", "ordinary"}} {
			rr := patch(t, c.role, c.id, map[string]any{"name": "mine", "expected": map[string]any{"name": "guess"}})
			if rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "-name") {
				t.Errorf("%s on %s: %d %s, want a plain 403", c.role, c.id, rr.Code, rr.Body)
			}
		}
	})

	t.Run("one of several simultaneous updates wins", func(t *testing.T) {
		seedCredentialEnc(t, db, wsID, userID, "race", "race", "v")
		const writers = 6
		codes := make([]int, writers)
		var wg sync.WaitGroup
		for i := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				body := `{"name":"race-` + string(rune('a'+i)) + `","expected":{"name":"race"}}`
				codes[i] = covCMUpdate(t, h, userID, wsID, "OWNER", "race", body).Code
			}()
		}
		wg.Wait()
		won := 0
		for _, code := range codes {
			switch code {
			case http.StatusOK:
				won++
			case http.StatusConflict:
			default:
				t.Errorf("unexpected status %d", code)
			}
		}
		if won != 1 {
			t.Errorf("%d updates won, want 1", won)
		}
	})
}
