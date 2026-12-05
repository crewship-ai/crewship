package creddelivery

import "testing"

func TestDecide(t *testing.T) {
	cases := []struct {
		name  string
		in    Input
		allow bool
		mode  Mode
	}{
		{"sidecar proxy always", Input{Sensitivity: SensitivitySealed, Consumer: ConsumerSidecarProxy}, true, ModeProtected},
		{"gateway always", Input{HandleOnly: true, Consumer: ConsumerMCPGateway}, true, ModeProtected},
		{"sealed never to human", Input{Sensitivity: SensitivitySealed, Consumer: ConsumerHumanReveal}, false, ModeRefused},
		{"sealed api key not to agent env", Input{Type: "API_KEY", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv, ExceptionApproved: true}, false, ModeRefused},
		{"sealed provider login system exception", Input{Type: "PROVIDER_LOGIN", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv}, true, ModeException},
		{"handle_only not to agent file", Input{HandleOnly: true, Consumer: ConsumerAgentFile, ExceptionApproved: true}, false, ModeRefused},
		{"plain secret without exception refused", Input{Type: "SECRET", Consumer: ConsumerStdioMCP}, false, ModeRefused},
		{"plain secret with admin exception", Input{Type: "SECRET", Consumer: ConsumerAgentEnv, ExceptionApproved: true}, true, ModeException},
		{"unknown consumer refused", Input{Consumer: "x"}, false, ModeRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Decide(tc.in)
			if d.Allow != tc.allow || d.Mode != tc.mode || d.Reason == "" {
				t.Fatalf("Decide(%+v) = %+v, want allow=%v mode=%s", tc.in, d, tc.allow, tc.mode)
			}
		})
	}
}
