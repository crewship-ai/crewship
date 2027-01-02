package auth

import (
	"strings"
	"testing"
	"time"
)

func TestLoginDevice_BoundToUserAndExpiry(t *testing.T) {
	v, err := NewJWTValidator(strings.Repeat("s", 40))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if value, err := v.IssueLoginDevice("u1", "", now); err == nil || value != "" {
		t.Fatal("issued a device cookie without a credential version")
	}
	c, err := v.IssueLoginDevice("u1", "cred1", now)
	if err != nil {
		t.Fatal(err)
	}
	id := v.LoginDeviceID(c, "u1", "cred1", now)
	if id == "" {
		t.Fatal("fresh device cookie rejected")
	}
	if !strings.HasPrefix(c, id+".") {
		t.Fatalf("id %q not the cookie's id", id)
	}
	if v.LoginDeviceID(c, "u2", "cred1", now) != "" {
		t.Error("device cookie accepted for another account")
	}
	if v.LoginDeviceID(c, "u1", "cred1", now.Add(LoginDeviceTTL+time.Second)) != "" {
		t.Error("expired device cookie accepted")
	}
	if v.LoginDeviceID(c, "u1", "cred2", now) != "" {
		t.Error("device cookie accepted after the password changed")
	}
	if v.LoginDeviceID(c, "u1", "", now) != "" {
		t.Error("device cookie accepted without a credential version")
	}
	parts := strings.Split(c, ".")
	if v.LoginDeviceID("other."+parts[1]+"."+parts[2], "u1", "cred1", now) != "" {
		t.Error("device cookie with a swapped id accepted")
	}
	other, _ := NewJWTValidator(strings.Repeat("t", 40))
	if other.LoginDeviceID(c, "u1", "cred1", now) != "" {
		t.Error("device cookie accepted under a different server secret")
	}
	for _, bad := range []string{"", "x", "a.b", "a.b.c.d", "." + parts[1] + "." + parts[2]} {
		if v.LoginDeviceID(bad, "u1", "cred1", now) != "" {
			t.Errorf("malformed cookie %q accepted", bad)
		}
	}
}
