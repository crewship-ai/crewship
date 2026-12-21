package main

import (
	"testing"
	"time"
)

// "refresh ok" alone said nothing about a login imported with an expired
// access token: the line says the access expired first.
func TestLoginRefreshSummary_ExpiredAccess(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	past, future := "2026-12-15T00:00:00Z", "2026-12-30T00:00:00Z"
	l := &credLogin{ExpiresAt: &past}
	l.Refresh.Supported, l.Refresh.Status = true, "ok"
	if got := loginRefreshSummary(l, now); got != "access expired, refresh ok" {
		t.Fatalf("never refreshed: %q", got)
	}
	l.Refresh.Status = "needs_relogin"
	if got := loginRefreshSummary(l, now); got != "access expired, needs a new login" {
		t.Fatalf("needs relogin: %q", got)
	}
	l.ExpiresAt, l.Refresh.Status = &future, "ok"
	if got := loginRefreshSummary(l, now); got != "refresh ok" {
		t.Fatalf("valid login: %q", got)
	}
}
