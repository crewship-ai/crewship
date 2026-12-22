package pipeline

import "testing"

func TestActingFor(t *testing.T) {
	person := &Pipeline{ID: "p", AuthoredVia: AuthoredViaUser}
	agent := &Pipeline{ID: "a", AuthoredVia: AuthoredViaAgent}
	scheduled := RunInput{TriggeredVia: TriggeredViaSchedule, TriggeredByID: "s1", pipeline: person}
	nested := func(parent RunInput, target *Pipeline) RunInput {
		return buildNestedRunInput(parent, target, &DSL{}, nil, "run", 0, nil, 1)
	}
	started := RunInput{TriggeredVia: TriggeredViaManual, InvokingUserID: "mia", InvocationAuthority: RoutineRunAuthority, pipeline: person}
	erased := scheduled
	erased.InvocationAuthority = RoutineBatchAuthority
	for name, tc := range map[string]struct {
		in   RunInput
		want string
	}{
		"schedule":                            {scheduled, ActingForUnattended},
		"webhook":                             {RunInput{TriggeredVia: TriggeredViaWebhook, TriggeredByID: "w1", pipeline: person}, ActingForUnattended},
		"called from a schedule":              {nested(scheduled, person), ActingForUnattended},
		"started by a person":                 {started, "user:mia"},
		"called from a person's run":          {nested(started, person), "user:mia"},
		"called twice from a person's run":    {nested(nested(started, agent), person), "user:mia"},
		"schedule run now, by a person":       {RunInput{TriggeredVia: TriggeredViaSchedule, TriggeredByID: "s1", InvokingUserID: "mia", pipeline: person}, "user:mia"},
		"person since erased":                 {erased, ""},
		"routine an agent saved, no origin":   {RunInput{TriggeredVia: TriggeredViaSchedule, TriggeredByID: "s1", pipeline: agent}, ""},
		"schedule calling an agent's routine": {nested(scheduled, agent), ""},
		"agent's routine calling a person's":  {nested(RunInput{TriggeredVia: TriggeredViaSchedule, TriggeredByID: "s1", pipeline: agent}, person), ""},
		"started by an agent":                 {RunInput{TriggeredVia: TriggeredViaCallPipeline, pipeline: person}, ""},
		"automation":                          {RunInput{TriggeredVia: TriggeredViaAutomation, TriggeredByID: "aut", pipeline: person}, ""},
		"schedule without its id":             {RunInput{TriggeredVia: TriggeredViaSchedule, pipeline: person}, ""},
	} {
		if got := actingFor(tc.in); got != tc.want {
			t.Errorf("%s: acting for %q, want %q", name, got, tc.want)
		}
	}
	if ActingForUser("user:mia") != "mia" || ActingForUser(ActingForUnattended) != "" {
		t.Error("ActingForUser does not read what actingFor writes")
	}
}
