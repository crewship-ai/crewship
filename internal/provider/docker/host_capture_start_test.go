package docker

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostCaptureStartEnded(t *testing.T) {
	const first, second, never = "2027-01-01T10:00:00.123456789Z", "2027-01-01T10:00:00.123456790Z", "0001-01-01T00:00:00Z"
	for _, tc := range []struct {
		name, admitted, current, id string
		status                      int
		ended, unknown              bool
	}{
		{name: "same start", admitted: first, current: first},
		{name: "same start in another zone", admitted: first, current: "2027-01-01T11:00:00.123456789+01:00"},
		{name: "started again", admitted: first, current: second, ended: true},
		{name: "clock set back", admitted: second, current: first, ended: true},
		{name: "never started", admitted: first, current: never, unknown: true},
		{name: "no start reported", admitted: first, current: "", unknown: true},
		{name: "unreadable start", admitted: first, current: "yesterday", unknown: true},
		{name: "no start admitted", admitted: never, current: second, unknown: true},
		{name: "another container", admitted: first, current: second, id: "other", unknown: true},
		{name: "inspect failed", admitted: first, current: second, status: http.StatusInternalServerError, unknown: true},
		{name: "container removed", admitted: first, current: second, status: http.StatusNotFound, unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCovProvider(t, Config{}, func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				body := hostCaptureInspect(tc.current, nil)
				if tc.id != "" {
					body["Id"] = tc.id
				}
				_ = json.NewEncoder(w).Encode(body)
			})
			authority, err := json.Marshal(hostCaptureAuthority{Version: 1, ContainerID: "cid", ImageID: "image", StartedAt: tc.admitted, Directory: "/private/run", StopArgs: []string{"stop"}})
			require.NoError(t, err)
			ended, err := p.HostCaptureStartEnded(t.Context(), authority, "cid")
			require.Equal(t, tc.unknown, err != nil, "%v", err)
			require.Equal(t, tc.ended, ended)
			ended, err = p.HostCaptureStartEnded(t.Context(), authority, "foreign")
			require.Error(t, err)
			require.False(t, ended)
		})
	}
}
