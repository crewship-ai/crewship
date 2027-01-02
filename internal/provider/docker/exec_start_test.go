package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// The caller gives up, or the runtime fails, at each step of a start. Only a
// failure from before the start may be told as "nothing runs".
func TestExecSaysWhetherAProcessWasStarted(t *testing.T) {
	const notStarted, unknown, started = "not started", "unknown", "started"
	for _, tc := range []struct {
		name          string
		create, start func(stop func(), w http.ResponseWriter, r *http.Request) // nil: it succeeds
		want          string
		starts        int32
		noRecord      bool
	}{
		{name: "its start cannot be recorded", want: notStarted, noRecord: true},
		{name: "it starts", want: started, starts: 1},
		{name: "the runtime refuses to create it", want: notStarted, create: func(_ func(), w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"no"}`, http.StatusInternalServerError)
		}},
		{name: "the caller gives up while it is created", want: notStarted, create: func(stop func(), w http.ResponseWriter, _ *http.Request) {
			stop()
			_, _ = w.Write([]byte(`{"Id":"e1"}`))
		}},
		{name: "it is created and the answer is lost", want: notStarted, create: func(_ func(), w http.ResponseWriter, _ *http.Request) {
			cutOff(w)
		}},
		{name: "the caller gives up while it starts", want: started, starts: 1, start: func(stop func(), w http.ResponseWriter, r *http.Request) {
			stop()
		}},
		{name: "it starts and the answer is lost", want: unknown, starts: 1, start: func(_ func(), w http.ResponseWriter, _ *http.Request) {
			cutOff(w)
		}},
		{name: "the runtime fails to start it", want: unknown, starts: 1, start: func(_ func(), w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"no"}`, http.StatusInternalServerError)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			var starts atomic.Int32
			p := newCovProviderTCP(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/containers/cid/exec"):
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "application/json")
					if tc.create != nil {
						tc.create(stop, w, r)
						return
					}
					_, _ = w.Write([]byte(`{"Id":"e1"}`))
				case strings.HasSuffix(r.URL.Path, "/exec/e1/start"):
					starts.Add(1)
					if tc.start != nil {
						tc.start(stop, w, r)
						if tc.want != started {
							return
						}
					}
					covHijackUpgrade(t, w, r, covStdcopyFrame(1, "hi"))
				default:
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid", "Config": map[string]any{"User": "1001:1001"}})
				}
			})
			recorded := ""
			res, err := p.Exec(ctx, provider.ExecConfig{ContainerID: "cid", Cmd: []string{"x"}, User: "1001:1001", BeforeStart: func(id string) error {
				if recorded += id; starts.Load() != 0 {
					t.Error("recorded only after the start")
				}
				if tc.noRecord {
					return errors.New("disk full")
				}
				return nil
			}})
			if tc.starts > 0 && recorded != "e1" {
				t.Errorf("recorded %q before the start", recorded)
			}
			got := started
			var lost *provider.ExecStartUnknownError
			switch {
			case errors.Is(err, provider.ErrExecNotStarted):
				got = notStarted
			case errors.As(err, &lost) && lost.ExecID == "e1":
				got = unknown
			case err != nil:
				t.Fatalf("a failure that says neither: %v", err)
			default:
				if out, readErr := io.ReadAll(res.Reader); readErr != nil || string(out) != "hi" || res.ExecID != "e1" {
					t.Fatalf("exec %q answered %q, %v", res.ExecID, out, readErr)
				}
			}
			if got != tc.want || starts.Load() != tc.starts {
				t.Fatalf("%s after %d starts, want %s after %d: %v", got, starts.Load(), tc.want, tc.starts, err)
			}
		})
	}
}

// cutOff ends the connection without an answer.
func cutOff(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

// Podman answers for an exec that was never started as Docker does for one that
// has ended. A runtime that did not say what it is must not free the agent.
func TestSettleExecAsksWhichRuntimeItIs(t *testing.T) {
	const ended = `{"ID":"e1","Running":false,"ExitCode":0}`
	for _, tc := range []struct {
		name, version, inspect string
		versionStatus, status  int
		ok                     bool
	}{
		{name: "still no answer", versionStatus: 500, version: `{"message":"busy"}`, inspect: ended},
		{name: "it says nothing", versionStatus: 200, version: `{}`, inspect: ended},
		{name: "it is Podman", versionStatus: 200, version: `{"Version":"6.2.0","Components":[{"Name":"Podman Engine","Version":"6.2.0"}]}`, inspect: ended},
		{name: "it is Docker", versionStatus: 200, version: `{"Version":"29.0.0","Components":[{"Name":"Engine","Version":"29.0.0"}]}`, inspect: ended, ok: true},
		{name: "no record of the exec", versionStatus: 500, version: `{"message":"busy"}`, status: 404, inspect: `{"message":"no such exec"}`, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCovProviderTCP(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/version") {
					w.WriteHeader(tc.versionStatus)
					_, _ = w.Write([]byte(tc.version))
					return
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = w.Write([]byte(tc.inspect))
			})
			p.detected = DetectResult{Runtime: "docker"}
			if err := p.SettleExec(t.Context(), "c1", "e1"); (err == nil) != tc.ok {
				t.Fatalf("SettleExec = %v", err)
			}
		})
	}
}

func TestSettleExecNeedsAProof(t *testing.T) {
	for _, tc := range []struct {
		name, runtime, inspect string
		inspectStatus, remove  int
		ok                     bool
	}{
		{name: "docker: it ran and ended", runtime: "docker", inspect: `{"ID":"e1","Running":false,"ExitCode":0}`, ok: true},
		{name: "docker: it runs", runtime: "docker", inspect: `{"ID":"e1","Running":true,"ExitCode":0}`},
		{name: "docker: it was never started", runtime: "docker", inspect: `{"ID":"e1","Running":false,"ExitCode":null}`},
		{name: "docker: no record of it", runtime: "docker", inspectStatus: 404, inspect: `{"message":"no such exec"}`, ok: true},
		{name: "podman: its record is removed", runtime: "podman", inspect: `{"ID":"e1","Running":false,"ExitCode":0}`, remove: 200, ok: true},
		{name: "podman: no record of it", runtime: "podman", inspect: `{}`, remove: 404, ok: true},
		{name: "podman: it runs", runtime: "podman", inspect: `{"ID":"e1","Running":false,"ExitCode":0}`, remove: 500},
		{name: "podman refuses", runtime: "podman", inspect: `{"ID":"e1","Running":false,"ExitCode":0}`, remove: 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			removed := ""
			p := newCovProviderTCP(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/exec/e1/remove") {
					body, _ := io.ReadAll(r.Body)
					removed = string(body)
					w.WriteHeader(tc.remove)
					return
				}
				if tc.inspectStatus != 0 {
					w.WriteHeader(tc.inspectStatus)
				}
				_, _ = w.Write([]byte(tc.inspect))
			})
			p.detected = DetectResult{Runtime: tc.runtime, Version: "5.4.2"}
			if err := p.SettleExec(t.Context(), "c1", "e1"); (err == nil) != tc.ok {
				t.Fatalf("SettleExec = %v", err)
			}
			// By force it would end a process that somebody may still need.
			if want := map[string]string{"podman": `{"Force":false}`}[tc.runtime]; removed != want {
				t.Fatalf("asked podman to remove it with %q", removed)
			}
		})
	}
}
