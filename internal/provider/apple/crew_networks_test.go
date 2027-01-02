package apple

import (
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// A crew that must have its own network never starts, nor is handed back
// running, on the one network this provider has.
func TestCrewThatNeedsItsOwnNetworkIsRefused(t *testing.T) {
	one := provider.CrewConfig{ID: "id-one", Slug: "one"}
	for _, tc := range []struct {
		name    string
		cfg     Config
		refused bool
	}{
		{"every crew", Config{CrewNetworkAll: true}, true},
		{"picked by slug", Config{CrewNetworkCrews: []string{"one"}}, true},
		{"picked by id", Config{CrewNetworkCrews: []string{"id-one"}}, true},
		{"another crew picked", Config{CrewNetworkCrews: []string{"two"}}, false},
		{"automatic", Config{CrewNetworkAuto: true}, false},
		{"not asked for", Config{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := installFakeContainer(t, `echo '[{"status":{"state":"running"},"configuration":{"id":"crewship-team-one-id-one"}}]'`)
			p := newTestProvider(tc.cfg)
			_, err := p.EnsureCrewRuntime(t.Context(), one)
			if got := errors.Is(err, provider.ErrCrewConfigRefused); got != tc.refused {
				t.Fatalf("refused=%t, want %t: %v", got, tc.refused, err)
			}
			if tc.refused && len(fake.calls(t)) != 0 {
				t.Errorf("the runtime was used for a refused crew: %v", fake.calls(t))
			}
		})
	}
}

func TestCrewNetworkReport(t *testing.T) {
	p := newTestProvider(Config{CrewNetworkAuto: true, CrewNetworkSource: "why"})
	installFakeContainer(t, `echo '[{"status":{"state":"running"},"configuration":{"id":"`+p.CrewContainerName("a", "a")+`"}},{"status":{"state":"stopped"},"configuration":{"id":"`+p.CrewContainerName("b", "b")+`"}}]'`)
	got, err := p.CrewNetworkReport(t.Context(), []provider.CrewRef{{ID: "a", Slug: "a"}, {ID: "b", Slug: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.All || got.Unavailable == "" || got.Source != "why" || len(got.Crews) != 2 {
		t.Fatalf("%+v", got)
	}
	if a, b := got.Crews[0], got.Crews[1]; !a.Running || a.Network != provider.CrewNetworkShared || a.Wanted || b.Running || b.Network != "" {
		t.Errorf("%+v", got.Crews)
	}
}
