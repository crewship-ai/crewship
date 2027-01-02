package runauthority

import "testing"

func TestRoutineStarterCountsOnlyWhatTheHostAdmitted(t *testing.T) {
	for payload, want := range map[string]Starter{
		`{"trigger_type":"ROUTINE","host_admitted":true,"metadata":{"started_by_user_id":"u","pipeline_run_id":"r"}}`: {UserID: "u", RoutineRunID: "r"},
		`{"trigger_type":"ROUTINE","host_admitted":true,"metadata":{"pipeline_run_id":"r"}}`:                          {},
		`{"trigger_type":"ROUTINE","host_admitted":false,"metadata":{"started_by_user_id":"u"}}`:                      {},
		`{"trigger_type":"SCHEDULED","host_admitted":true,"metadata":{"started_by_user_id":"u"}}`:                     {},
		`{"trigger_type":"ROUTINE","host_admitted":true,"started_by_user_id":"u"}`:                                    {},
		`not json`: {},
	} {
		if got := RoutineStarter([]byte(payload)); got != want {
			t.Errorf("%s: %+v", payload, got)
		}
	}
}
