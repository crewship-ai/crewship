package crewstart

import (
	"context"
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// Mounts are compared by default. A completion that read nothing marks them
// unknown, so a caller that passed only the crew id never has a container
// judged against an empty mount list; a partial completion (services only)
// still read the mounts.
func TestComplete_MountsUnknownOnlyWhenNothingWasRead(t *testing.T) {
	ro := []provider.CrewMount{{Source: "c-0123456789abcdef", Target: "/mnt/c", ReadOnly: true, Configured: true}}
	for _, tc := range []struct {
		name        string
		resolved    provider.CrewConfig
		err         error
		wantUnknown bool
	}{
		{"read", provider.CrewConfig{ExtraMounts: ro}, nil, false},
		{"partial", provider.CrewConfig{ExtraMounts: ro}, PartialConfigError("services"), false},
		{"failed", provider.CrewConfig{}, errors.New("db down"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(nil, CompleterFunc(func(context.Context, provider.CrewConfig) (provider.CrewConfig, error) {
				return tc.resolved, tc.err
			}), nil)
			got, _ := s.complete(context.Background(), provider.CrewConfig{ID: "c"}, nil)
			if got.MountsUnknown != tc.wantUnknown {
				t.Fatalf("MountsUnknown = %v, want %v", got.MountsUnknown, tc.wantUnknown)
			}
			if !tc.wantUnknown && (len(got.ExtraMounts) != 1 || !got.ExtraMounts[0].ReadOnly) {
				t.Fatalf("mounts = %+v", got.ExtraMounts)
			}
		})
	}
	if got := mergeConfig(provider.CrewConfig{ID: "c", MountsUnknown: true}, provider.CrewConfig{}); !got.MountsUnknown {
		t.Fatal("caller's unknown mark lost")
	}
}

// The completer's workspace flag travels with the privileged request it fills
// in, and fills in a missing flag for a caller that set Privileged itself. A
// caller's own non-privileged config keeps its (unused) flag false.
func TestMergeConfig_PrivilegedAllowedFollowsTheRequest(t *testing.T) {
	resolved := provider.CrewConfig{Privileged: true, PrivilegedAllowed: true}
	if got := mergeConfig(provider.CrewConfig{ID: "c"}, resolved); !got.Privileged || !got.PrivilegedAllowed {
		t.Fatalf("filled from resolved: %+v", got)
	}
	if got := mergeConfig(provider.CrewConfig{ID: "c", Privileged: true}, resolved); !got.PrivilegedAllowed {
		t.Fatalf("caller's privileged request must take the stored flag: %+v", got)
	}
	if got := mergeConfig(provider.CrewConfig{ID: "c", Privileged: true}, provider.CrewConfig{}); got.PrivilegedAllowed {
		t.Fatalf("no stored flag must stay refused: %+v", got)
	}
}
