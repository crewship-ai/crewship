package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

type fakeCrewNetworks struct {
	report provider.CrewNetworkReport
	err    error
	asked  *[]provider.CrewRef
}

func (f fakeCrewNetworks) CrewNetworkReport(_ context.Context, crews []provider.CrewRef) (provider.CrewNetworkReport, error) {
	*f.asked = crews
	return f.report, f.err
}

func TestDoctor_CrewNetworksRequestedAndReal(t *testing.T) {
	const own, shared, mixed = provider.CrewNetworkOwn, provider.CrewNetworkShared, provider.CrewNetworkMixed
	crew := func(slug string, wanted bool, place provider.CrewNetworkPlace) provider.CrewNetworkState {
		return provider.CrewNetworkState{Crew: provider.CrewRef{ID: slug, Slug: slug}, Wanted: wanted, Running: place != "", Network: place}
	}
	type crews = []provider.CrewNetworkState
	for _, tc := range []struct {
		name         string
		report       provider.CrewNetworkReport
		err          error
		code, status string
		says         []string
		not          string
	}{
		{"shared", provider.CrewNetworkReport{Source: "not set", Crews: crews{crew("one", false, shared), crew("two", false, shared), crew("off", false, "")}}, nil,
			"CREW_NETWORKS_SHARED", doctorWarn, []string{"requested: one shared network (every crew: not set)", "2 crew(s), 0 on their own", "each other's services: one, two"}, "off"},
		{"nothing runs, so nothing is claimed about sharing", provider.CrewNetworkReport{Crews: crews{crew("off", false, "")}}, nil,
			"CREW_NETWORKS_SHARED", doctorWarn, []string{"running now: 0"}, "reach each other"},
		{"shared because of the deployment", provider.CrewNetworkReport{Unavailable: "in a container", Crews: crews{crew("one", false, shared)}}, nil,
			"CREW_NETWORKS_SHARED", doctorWarn, []string{"not available here: in a container"}, ""},
		{"separate", provider.CrewNetworkReport{All: true, Source: "why", Crews: crews{crew("one", true, own), crew("off", true, "")}}, nil,
			"CREW_NETWORKS_SEPARATE", doctorPass, []string{"requested: a network for each crew (every crew: why)", "1 crew(s), 1 on their own"}, "shared network"},
		{"asked for, not there yet", provider.CrewNetworkReport{All: true, Crews: crews{crew("one", true, own), crew("two", true, shared), crew("half", true, mixed)}}, nil,
			"CREW_NETWORKS_PENDING", doctorWarn, []string{"not on their own network alone until they are recreated: two, half", "each other's services: two, half"}, ""},
		{"some picked, all in place", provider.CrewNetworkReport{Crews: crews{crew("one", true, own), crew("two", false, shared)}}, nil,
			"CREW_NETWORKS_SHARED", doctorWarn, []string{"their own network for one, one shared network for the others", "each other's services: two"}, "recreated"},
		{"switched back, still separate", provider.CrewNetworkReport{Crews: crews{crew("one", false, own), crew("two", false, shared)}}, nil,
			"CREW_NETWORKS_PENDING", doctorWarn, []string{"still on their own network until they are recreated: one"}, "not on their own network alone"},
		{"asked for, impossible", provider.CrewNetworkReport{All: true, Unavailable: "in a container"}, nil,
			"CREW_NETWORKS_UNAVAILABLE", doctorFail, []string{"every crew cannot start", "in a container"}, ""},
		{"picked crew that cannot start and does not run", provider.CrewNetworkReport{Unavailable: "in a container", Crews: crews{crew("one", true, ""), crew("two", false, shared)}}, nil,
			"CREW_NETWORKS_UNAVAILABLE", doctorFail, []string{"one cannot start", "in a container", "each other's services: two"}, ""},
		{"place not known", provider.CrewNetworkReport{Crews: crews{crew("one", false, provider.CrewNetworkUnknown)}}, nil,
			"CREW_NETWORKS_SHARED", doctorWarn, []string{"network not known: one"}, "reach each other"},
		{"own network and one not known, which is no proof of sharing", provider.CrewNetworkReport{All: true, Crews: crews{crew("one", true, provider.CrewNetworkOwnAndUnknown)}}, nil,
			"CREW_NETWORKS_PENDING", doctorWarn, []string{"network not known: one", "not on their own network alone until they are recreated: one"}, "shared network"},
		{"the same after switching back", provider.CrewNetworkReport{Crews: crews{crew("one", false, provider.CrewNetworkOwnAndUnknown)}}, nil,
			"CREW_NETWORKS_PENDING", doctorWarn, []string{"still on their own network until they are recreated: one"}, "reach each other"},
		{"unknown", provider.CrewNetworkReport{}, errors.New("daemon is busy"),
			"CREW_NETWORKS_NOT_PROBED", doctorInfo, []string{"daemon is busy"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDocRig(t)
			var asked []provider.CrewRef
			r.h.isInstance = func(*http.Request) bool { return true }
			r.h.crewNetwork = func() provider.CrewNetworkReporter { return fakeCrewNetworks{tc.report, tc.err, &asked} }
			out, _ := r.get(t, "OWNER")
			c := findCheck(t, out, tc.code)
			if c.Status != tc.status || c.Scope != "instance" {
				t.Errorf("%+v", c)
			}
			for _, want := range tc.says {
				if !strings.Contains(c.Message, want) {
					t.Errorf("message %q lacks %q", c.Message, want)
				}
			}
			if tc.not != "" && strings.Contains(c.Message, tc.not) {
				t.Errorf("message %q must not say %q", c.Message, tc.not)
			}
			if len(asked) != 1 || asked[0].Slug != "docs" {
				t.Errorf("asked about %+v", asked)
			}
		})
	}
}
