package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The access check of an open document neither waits for another writer nor
// misses what that writer has committed.
func TestCraftNativeSessionCheckDoesNotTakeTheWriteLock(t *testing.T) {
	f, m, ctx := craftNativeHTTPFixture(t)
	token, _ := craftNativeIssued(t, m, ctx)
	check := func() error {
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/events", nil).WithContext(bounded)
		r.SetPathValue("slug", "native-page")
		r.Header.Set("X-Craft-Session", token)
		_, err := m.bound(r)
		return err
	}
	if err := check(); err != nil {
		t.Fatalf("calibration: %v", err)
	}
	writer, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err = writer.Exec(`UPDATE user_sessions SET revoked_at='2026-10-27T00:00:00Z' WHERE id='native-source'`); err != nil {
		t.Fatal(err)
	}
	if err = check(); err != nil {
		t.Fatalf("the check waited for a writer: %v", err)
	}
	if err = writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = check(); err == nil {
		t.Fatal("the check missed a committed revocation")
	}
}
