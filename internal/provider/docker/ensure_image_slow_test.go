package docker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/moby/moby/client"
)

// slowInspect answers image inspects in memory after the next delay of its
// list, so a test can let minutes pass on a fake clock.
type slowInspect struct {
	delays   []time.Duration
	inspects int
	pulls    int
}

func (s *slowInspect) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	if strings.HasSuffix(r.URL.Path, "/images/create") {
		s.pulls++
		return reply(http.StatusInternalServerError, `{"message":"offline"}`)
	}
	delay := s.delays[min(s.inspects, len(s.delays)-1)]
	s.inspects++
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(delay):
		return reply(http.StatusOK, `{"Id":"sha256:fake","RepoDigests":[],"Config":{"Env":[]}}`)
	}
}

func TestEnsureImageWaitsForABusyEngine(t *testing.T) {
	for _, tt := range []struct {
		name     string
		ref      string
		delays   []time.Duration
		cancelAt time.Duration
		inspects int
		want     string
	}{
		{"slow answer", "crewship-cache:abc", []time.Duration{9 * time.Second}, 0, 1, ""},
		{"second attempt answers", "crewship-cache:abc", []time.Duration{time.Hour, 0}, 0, 2, ""},
		{"never answers", "crewship-cache:abc", []time.Duration{time.Hour}, 0, 3, "did not answer after 3 attempts"},
		{"cancelled", "crewship-cache:abc", []time.Duration{time.Hour}, 3 * time.Second, 1, "context canceled"},
		// The registry cannot parse this name, so its digest stays unknown
		// without any network, as on an offline server.
		{"offline runtime image", "RUNTIME", []time.Duration{9 * time.Second}, 0, 1, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				engine := &slowInspect{delays: tt.delays}
				cli, err := client.New(client.WithHost("tcp://engine.invalid:1"), client.WithHTTPClient(&http.Client{Transport: engine}), client.WithAPIVersion("1.43"))
				if err != nil {
					t.Fatal(err)
				}
				p := &Provider{client: cli, logger: slog.Default(), digestResolver: dockerutil.NewDigestResolver(0, 0)}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.cancelAt > 0 {
					time.AfterFunc(tt.cancelAt, cancel)
				}
				start := time.Now()
				_, err = p.ensureImage(ctx, tt.ref)
				if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
					t.Fatalf("error = %v, want %q", err, tt.want)
				}
				if errors.Is(err, ErrCachedImageMissing) || engine.inspects != tt.inspects || engine.pulls != 0 {
					t.Fatalf("err=%v inspects=%d pulls=%d", err, engine.inspects, engine.pulls)
				}
				if tt.cancelAt > 0 && time.Since(start) != tt.cancelAt {
					t.Fatalf("cancelled start returned after %s", time.Since(start))
				}
			})
		})
	}
}
