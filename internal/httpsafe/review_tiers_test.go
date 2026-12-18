package httpsafe

import (
	"errors"
	"net"
	"testing"
)

// Cloud metadata and the IPv6 transition forms that embed an IPv4 target are
// hard-blocked: the private-network opt-in must never open them.
func TestHardTier_MetadataAndTransitionForms(t *testing.T) {
	for _, lit := range []string{
		"100.100.100.200",    // Alibaba Cloud ECS metadata, inside CGNAT
		"2002:a9fe:a9fe::1",  // 6to4 carrying 169.254.169.254
		"2001:0:4136:e378::", // Teredo
		"64:ff9b:1::a9fe:a9fe",
		"::169.254.169.254", // IPv4-compatible, not collapsed by To4
		"::10.0.0.1",
		"::8.8.8.8",
	} {
		ip := net.ParseIP(lit)
		if ip == nil {
			t.Fatalf("bad literal %q", lit)
		}
		if !IsHardBlockedIP(ip) {
			t.Errorf("IsHardBlockedIP(%s) = false, want true", lit)
		}
		if !IsBlockedIP(ip) {
			t.Errorf("IsBlockedIP(%s) = false, want true", lit)
		}
		if !IsBlockedIPForEndpoint(ip, true) {
			t.Errorf("IsBlockedIPForEndpoint(%s, allowPrivate) = false, want true", lit)
		}
	}
	// The rest of CGNAT and loopback stay in the soft tier.
	for _, lit := range []string{"100.64.0.1", "100.100.100.100", "::1", "127.0.0.1", "fc00::1"} {
		ip := net.ParseIP(lit)
		if IsHardBlockedIP(ip) || IsBlockedIPForEndpoint(ip, true) {
			t.Errorf("%s moved to the hard tier; the private opt-in should reach it", lit)
		}
		if !IsBlockedIP(ip) {
			t.Errorf("IsBlockedIP(%s) = false, want true", lit)
		}
	}
	// Public addresses outside the new prefixes are untouched.
	for _, lit := range []string{"2001:4860:4860::8888", "2001:db9::1", "8.8.8.8"} {
		if IsBlockedIP(net.ParseIP(lit)) {
			t.Errorf("IsBlockedIP(%s) = true, want false", lit)
		}
	}
}

// "localhost" follows the loopback literal: refused on the strict path,
// allowed exactly when the caller opted in to private endpoints.
func TestValidateURLForEndpoint_LocalhostFollowsLoopback(t *testing.T) {
	if _, err := ValidateURLForEndpoint("http://localhost:11434/", false, "http"); !errors.Is(err, ErrInvalidURL) {
		t.Errorf("strict: err = %v, want ErrInvalidURL", err)
	}
	if _, err := ValidateURLForEndpoint("http://127.0.0.1:11434/", true, "http"); err != nil {
		t.Fatalf("opt-in: 127.0.0.1 refused: %v", err)
	}
	if _, err := ValidateURLForEndpoint("http://LocalHost:11434/", true, "http"); err != nil {
		t.Errorf("opt-in: localhost refused while 127.0.0.1 is allowed: %v", err)
	}
	if _, err := ValidateURL("https://localhost/"); !errors.Is(err, ErrInvalidURL) {
		t.Errorf("ValidateURL(localhost): err = %v, want ErrInvalidURL", err)
	}
}
