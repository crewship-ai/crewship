package creddelivery

import "testing"

// Third security review, #5: a routine http step sends the credential from
// crewshipd to a host the routine's author chose. Only a destination an
// OWNER/ADMIN approved receives it: the routine step, or (not for SEALED) the
// credential's approved hosts.
func TestDecide_OutboundHTTPNeedsApprovedDestination(t *testing.T) {
	cases := []struct {
		name         string
		in           Input
		allow        bool
		reason       string
		enforcedNoV2 bool
	}{
		{"unapproved", Input{Type: "API_KEY"}, false, ReasonUnapprovedDestination, false},
		{"step approved", Input{Type: "API_KEY", RoutineStepApproved: true}, true, ReasonApprovedDestination, false},
		{"host approved", Input{Type: "API_KEY", HostApproved: true}, true, ReasonApprovedDestination, false},
		{"sealed unapproved", Input{Type: "API_KEY", Sensitivity: SensitivitySealed}, false, ReasonSealedUnapprovedDestination, true},
		{"sealed host only", Input{Type: "API_KEY", Sensitivity: SensitivitySealed, HostApproved: true}, false, ReasonSealedUnapprovedDestination, true},
		{"sealed step approved", Input{Type: "API_KEY", Sensitivity: SensitivitySealed, RoutineStepApproved: true}, true, ReasonApprovedDestination, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Part, tc.in.Consumer = PartValue, ConsumerOutboundHTTP
			d := Decide(tc.in)
			if d.Allow != tc.allow || d.Reason != tc.reason {
				t.Fatalf("Decide = %+v, want allow=%v reason=%s", d, tc.allow, tc.reason)
			}
			if !d.Allow && (d.Enforced(false) != tc.enforcedNoV2 || !d.Enforced(true)) {
				t.Fatalf("enforced(false)=%v enforced(true)=%v, want %v/true", d.Enforced(false), d.Enforced(true), tc.enforcedNoV2)
			}
		})
	}
	refresh := Decide(Input{Type: "OAUTH2", Part: PartRefreshToken, Consumer: ConsumerOutboundHTTP, RoutineStepApproved: true})
	if refresh.Allow {
		t.Fatalf("refresh material to an outbound host = %+v, want refused", refresh)
	}
}
