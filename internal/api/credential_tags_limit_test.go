package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// Tags over the limit are refused; they used to be dropped while the answer said 200.
func TestCredentialTagsLimit(t *testing.T) {
	h, db := newCredHandler(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	seedCredentialEnc(t, db, wsID, userID, "tagged", "tagged", "s3cret")

	eight := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	accents := strings.Repeat("ž", 32)
	body := func(name string, tags []string) string {
		raw, err := json.Marshal(map[string]any{"name": name, "type": "API_KEY", "provider": "NONE", "value": "s3cret", "tags": tags})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	patch := func(tags []string) (int, string) {
		raw, err := json.Marshal(map[string]any{"description": "changed", "tags": tags})
		if err != nil {
			t.Fatal(err)
		}
		rr := covCMUpdate(t, h, userID, wsID, "OWNER", "tagged", string(raw))
		return rr.Code, rr.Body.String()
	}
	stored := func(where string, arg string) []string {
		var tags sql.NullString
		if err := db.QueryRow("SELECT tags FROM credentials WHERE "+where+" = ?", arg).Scan(&tags); err != nil {
			t.Fatal(err)
		}
		return parseTags(tags)
	}

	for _, c := range []struct {
		name string
		tags []string
		want []string // nil: refused
		says string
	}{
		{"nine", append(append([]string{}, eight...), "i"), nil, "up to 8 different tags"},
		{"too long", []string{"a", strings.Repeat("x", 33)}, nil, "up to 32 characters"},
		{"eight with repeats", append([]string{" A ", "", "b"}, eight...), eight, ""},
		{"accents count as one", []string{accents}, []string{accents}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := db.Exec("UPDATE credentials SET tags = ?, description = 'before' WHERE id = 'tagged'", `["kept"]`); err != nil {
				t.Fatal(err)
			}
			created := covCMCreate(t, h, userID, wsID, "OWNER", body("new "+c.name, c.tags))
			code, answer := patch(c.tags)
			if c.want != nil {
				if created.Code != http.StatusCreated || code != http.StatusOK {
					t.Fatalf("POST = %d %s, PATCH = %d %s", created.Code, created.Body, code, answer)
				}
				if got := stored("name", "new "+c.name); !reflect.DeepEqual(got, c.want) {
					t.Errorf("POST stored %v, want %v", got, c.want)
				}
				if got := stored("id", "tagged"); !reflect.DeepEqual(got, c.want) {
					t.Errorf("PATCH stored %v, want %v", got, c.want)
				}
				return
			}
			if created.Code != http.StatusBadRequest || !strings.Contains(created.Body.String(), c.says) {
				t.Errorf("POST = %d %s, want 400 with %q", created.Code, created.Body, c.says)
			}
			if code != http.StatusBadRequest || !strings.Contains(answer, c.says) {
				t.Errorf("PATCH = %d %s, want 400 with %q", code, answer, c.says)
			}
			var rows int
			var description string
			if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM credentials WHERE name = ?), description FROM credentials WHERE id = 'tagged'", "new "+c.name).Scan(&rows, &description); err != nil {
				t.Fatal(err)
			}
			if got := stored("id", "tagged"); rows != 0 || description != "before" || !reflect.DeepEqual(got, []string{"kept"}) {
				t.Errorf("after a refusal: %d new rows, description %q, tags %v", rows, description, got)
			}
		})
	}
}
