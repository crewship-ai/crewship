package pipeline

import (
	"net/url"
	"testing"
)

// A credential bound to a host follows a redirect to that host, but not from
// https down to plain http, where anyone on the path can read it.
func TestCredentialTargetLeavesCredentialBehind(t *testing.T) {
	bound := credentialTarget{bound: true, hosts: []string{"api.partner.com", "eu.partner.com"}, origin: "https://api.partner.com:443"}
	sealed := bound
	sealed.sealed = true
	plain := bound
	plain.origin = "http://api.partner.com:80"
	for _, tc := range []struct {
		name   string
		target credentialTarget
		next   string
		want   bool
	}{
		{"same origin", bound, "https://api.partner.com/v2", false},
		{"another approved host", bound, "https://eu.partner.com/", false},
		{"same host over http", bound, "http://api.partner.com/", true},
		{"approved host over http", bound, "http://eu.partner.com/", true},
		{"approved as http", plain, "http://eu.partner.com/", false},
		{"http up to https", plain, "https://api.partner.com/", false},
		{"sealed off origin", sealed, "https://eu.partner.com/", true},
		{"unbound off origin", credentialTarget{origin: "https://api.partner.com:443"}, "https://eu.partner.com/", true},
	} {
		next, err := url.Parse(tc.next)
		if err != nil {
			t.Fatal(err)
		}
		if got := tc.target.leavesCredentialBehind(next); got != tc.want {
			t.Errorf("%s: credential left behind = %v, want %v", tc.name, got, tc.want)
		}
	}
}
