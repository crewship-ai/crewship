package dockerutil

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

// pullDaemon accepts every pull with 200, as an engine does, and sends the next
// of its answers as the body.
func pullDaemon(t *testing.T, answers ...string) (*client.Client, *int) {
	t.Helper()
	asked := new(int)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/images/create") {
			w.WriteHeader(http.StatusOK)
			return
		}
		answer := answers[min(*asked, len(answers)-1)]
		*asked++
		_, _ = io.WriteString(w, `{"status":"Pulling from library/alpine"}`+"\n"+answer)
	}))
	t.Cleanup(daemon.Close)
	engine, err := client.New(client.WithHost("tcp://"+daemon.Listener.Addr().String()), client.WithAPIVersion("1.48"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.Close() })
	return engine, asked
}

func TestPullImage_FailureWithinAnAcceptedAnswer(t *testing.T) {
	defer func(d time.Duration) { pullRetryDelay = d }(pullRetryDelay)
	pullRetryDelay = time.Millisecond
	const (
		done    = `{"status":"Status: Downloaded newer image"}`
		limited = `{"errorDetail":{"message":"toomanyrequests: You have reached your pull rate limit"},"error":"toomanyrequests: You have reached your pull rate limit"}`
		reset   = `{"errorDetail":{"message":"Get https://cdn.example/blob?X-Amz-Signature=abc: read: connection reset by peer"},"error":"x"}`
		busy    = `{"error":"received unexpected HTTP status: 503 Service Unavailable"}`
	)
	for name, c := range map[string]struct {
		answers []string
		want    string
		asked   int
	}{
		"done":                             {[]string{done}, "", 1},
		"a limit is not asked again":       {[]string{limited, done}, "toomanyrequests", 1},
		"only the older field":             {[]string{`{"error":"pull access denied"}`}, "pull access denied", 1},
		"no reason":                        {[]string{`{"errorDetail":{}}`}, "without a reason", 1},
		"broke off once":                   {[]string{reset, done}, "", 2},
		"registry was busy once":           {[]string{busy, done}, "", 2},
		"broke off twice":                  {[]string{reset, reset, done}, "connection reset by peer", 2},
		"the second attempt tells another": {[]string{reset, limited}, "toomanyrequests", 2},
		"cut off":                          {[]string{`{"status":`}, "unexpected EOF", 2},
	} {
		t.Run(name, func(t *testing.T) {
			engine, asked := pullDaemon(t, c.answers...)
			var log bytes.Buffer
			err := PullImage(t.Context(), engine, "alpine:3", slog.New(slog.NewTextHandler(&log, nil)))
			require.Equal(t, c.asked, *asked)
			require.Equal(t, c.asked > 1, strings.Contains(log.String(), "trying once more"))
			require.NotContains(t, log.String(), "Signature", "a signed address stays out of the log")
			if c.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, c.want)
			var failed *PullError
			require.ErrorAs(t, err, &failed)
		})
	}
}

// Callers log and store the error as it is.
func TestPullError_LeavesOutWhatGivesAccess(t *testing.T) {
	engine, _ := pullDaemon(t, `{"error":"Get \"https://me:pw@cdn.example/blob?X-Amz-Signature=abc&sig=d\": 403 from https://r.example/v2/a?token=t, denied"}`)
	err := PullImage(t.Context(), engine, "alpine:3", slog.New(slog.DiscardHandler))
	require.EqualError(t, err, `Get "https://cdn.example/blob": 403 from https://r.example/v2/a denied`)
}

// An engine that is not there says nothing about the registry.
func TestPullImage_EngineNotReached(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	engine, err := client.New(client.WithHost("tcp://"+gone.Listener.Addr().String()), client.WithAPIVersion("1.48"))
	require.NoError(t, err)
	err = PullImage(t.Context(), engine, "alpine:3", slog.New(slog.DiscardHandler))
	require.Error(t, err)
	var failed *PullError
	require.False(t, errors.As(err, &failed), err)
}
