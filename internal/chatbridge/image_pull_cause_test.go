package chatbridge

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

// A person in the chat reads why the image did not arrive, and no daemon text.
func TestChatNamesWhyAnImageWasNotPulled(t *testing.T) {
	for engineText, want := range map[string]string{
		"toomanyrequests: You have reached your pull rate limit":         "limits downloads from this server right now, try again later",
		"pull access denied for acme/private, repository does not exist": "refused access to the container image",
		"manifest unknown": "was not found in its registry",
		"failed to register layer: write /x: no space left on device":       "disk is full",
		"lookup registry.example on 127.0.0.53:53: no such host":            "download of the container image failed",
		"Get https://registry.example/v2/: net/http: TLS handshake timeout": "could not be pulled in time",
	} {
		daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"errorDetail":{"message":"`+engineText+`"}}`)
		}))
		engine, err := client.New(client.WithHost("tcp://"+daemon.Listener.Addr().String()), client.WithAPIVersion("1.48"))
		require.NoError(t, err)
		err = fmt.Errorf("ensure image: pull image x: %w", dockerutil.PullImage(t.Context(), engine, "registry.example/crew:1", slog.New(slog.DiscardHandler)))
		daemon.Close()
		_, msg := classifyCrewRuntimeError(err)
		msg = withRuntimeStartCause(msg, runtimeStartCause(err))
		require.Contains(t, msg, want, engineText)
		require.False(t, strings.Contains(msg, "registry.example") || strings.Contains(msg, "127.0.0.53"), msg)
	}
}
