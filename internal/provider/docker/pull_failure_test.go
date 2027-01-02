package docker

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

// The engine accepts a pull with 200 and tells of its failure in the answer.
// It used to be logged as pulled, and the start failed on "No such image".
func TestPullFailureWithinTheAnswer(t *testing.T) {
	const limit = "toomanyrequests: You have reached your pull rate limit"
	daemon := func(local bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/images/create"):
				_, _ = io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"errorDetail":{"message":"`+limit+`"},"error":"`+limit+`"}`)
			case strings.HasSuffix(r.URL.Path, "/json") && local:
				_, _ = io.WriteString(w, `{"Id":"sha256:`+strings.Repeat("c", 64)+`","RepoDigests":["x/y@`+pinLocalDigest+`"]}`)
			case strings.HasSuffix(r.URL.Path, "/json"):
				http.Error(w, `{"message":"No such image"}`, http.StatusNotFound)
			default:
				http.Error(w, `{"message":"No such image"}`, http.StatusNotFound)
			}
		}
	}
	record := func(p *Provider) *bytes.Buffer {
		log := &bytes.Buffer{}
		p.logger = slog.New(slog.NewTextHandler(log, nil))
		return log
	}
	for name, local := range map[string]bool{"no image here": false, "an older image here": true} {
		t.Run("agent image, "+name, func(t *testing.T) {
			p, ref := newCovImageProvider(t, pinRemoteDigest, daemon(local))
			log := record(p)
			_, err := p.ensureImage(t.Context(), ref)
			require.ErrorContains(t, err, limit)
			var failed *dockerutil.PullError
			require.ErrorAs(t, err, &failed)
			require.NotContains(t, log.String(), "agent runtime image pulled")
		})
	}
	t.Run("service image, no image here", func(t *testing.T) {
		p := newCovProvider(t, Config{}, daemon(false))
		record(p)
		require.ErrorContains(t, p.pullSidecarImage(t.Context(), "redis:7"), limit)
	})
	t.Run("service image, an older image here", func(t *testing.T) {
		p := newCovProvider(t, Config{}, daemon(true))
		log := record(p)
		require.NoError(t, p.pullSidecarImage(t.Context(), "redis:7"))
		require.Contains(t, log.String(), "sidecar image pull failed; using local copy")
	})
}
