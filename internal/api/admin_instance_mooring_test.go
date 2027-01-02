package api

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// Admin says whether live co-editing runs and, when it cannot, why.
func TestCraftAppsAdminReportsMooring(t *testing.T) {
	for _, tc := range []struct {
		name   string
		router *Router
		want   craftAgentPathView
	}{
		{"off", &Router{}, craftAgentPathView{State: craftapps.StateDisabled}},
		{"running", &Router{mooringHTTPConfig: MooringHTTPConfig{Enabled: true}}, craftAgentPathView{State: craftapps.StateReady}},
		{"no runtime", &Router{mooringUnavailable: craftapps.ReasonLiveRuntimeMissing}, craftAgentPathView{
			State: craftapps.StateUnavailable, Reason: craftapps.ReasonLiveRuntimeMissing, Message: craftapps.ReasonLiveRuntimeMissing.Message()}},
	} {
		if got := (&CraftAppsAdminHandler{r: tc.router}).mooring(); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if craftapps.ReasonLiveRuntimeMissing.Message() == "" {
		t.Error("the reason has no message for the administrator")
	}
}
