package devcontainer

import (
	"errors"
	"strings"
	"testing"
)

func TestCheckPrivilegedStart(t *testing.T) {
	t.Cleanup(func() { SetPrivilegedCrewsAllowed(false) })
	cases := []struct {
		name                          string
		server, privileged, workspace bool
		want                          error
	}{
		{"not privileged, nothing allowed", false, false, false, nil},
		{"privileged, server off", false, true, true, ErrPrivilegedCrewsDisabled},
		{"privileged, workspace off", true, true, false, ErrPrivilegedNotAllowed},
		{"privileged, both on", true, true, true, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			SetPrivilegedCrewsAllowed(tc.server)
			err := CheckPrivilegedStart(tc.privileged, tc.workspace)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("want nil, got %v", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}
	// The server setting off must name the setting, and every refusal must
	// say how to get the crew starting again.
	SetPrivilegedCrewsAllowed(false)
	err := CheckPrivilegedStart(true, true)
	if !strings.Contains(err.Error(), PrivilegedCrewsEnv) || !strings.Contains(err.Error(), "Remove \"privileged\": true") {
		t.Errorf("refusal must name the setting and the remedy: %v", err)
	}
}

func TestValidateSecurityNeedsTheServerSetting(t *testing.T) {
	t.Cleanup(func() { SetPrivilegedCrewsAllowed(false) })
	cfg := &Config{Image: "x", Privileged: true}

	SetPrivilegedCrewsAllowed(false)
	err := cfg.ValidateSecurity(true)
	if !errors.Is(err, ErrPrivilegedCrewsDisabled) {
		t.Fatalf("server off: want ErrPrivilegedCrewsDisabled even with the workspace flag, got %v", err)
	}
	// Callers map ErrPrivilegedNotAllowed to 403; the new refusal must too.
	if !errors.Is(err, ErrPrivilegedNotAllowed) {
		t.Fatalf("ErrPrivilegedCrewsDisabled must wrap ErrPrivilegedNotAllowed, got %v", err)
	}

	SetPrivilegedCrewsAllowed(true)
	if err := cfg.ValidateSecurity(true); err != nil {
		t.Fatalf("server and workspace on: want nil, got %v", err)
	}
	if err := cfg.ValidateSecurity(false); !errors.Is(err, ErrPrivilegedNotAllowed) || errors.Is(err, ErrPrivilegedCrewsDisabled) {
		t.Fatalf("workspace off: want the workspace refusal, got %v", err)
	}
	// Not privileged: the server setting does not matter.
	SetPrivilegedCrewsAllowed(false)
	if err := (&Config{Image: "x"}).ValidateSecurity(false); err != nil {
		t.Fatalf("unprivileged config: want nil, got %v", err)
	}
}
