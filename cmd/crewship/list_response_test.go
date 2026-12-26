package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func setupListServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	covSetupCli4(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	cliCfg.Server = srv.URL
}

func runListAgainst(t *testing.T, cmd *cobra.Command, handler http.HandlerFunc, args ...string) (string, error) {
	t.Helper()
	setupListServer(t, handler)
	setFormatCov(t, "json")
	return covCaptureStdoutCli4(t, func() error { return cmd.RunE(cmd, args) })
}

func TestListInvalidAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
		body string
	}{
		{"inbox", inboxListCmd, `{"count":0}`},
		{"audit", auditCmd, `{}`},
		{"deliveries", notifyChannelDeliveriesCmd, `{}`},
		{"webhook receipts", routineWebhookReceiptsListCmd, `{}`},
		{"workspace runs", routineRunsAllCmd, `{}`},
		{"runs", runListCmd, `{"error":"unavailable"}`},
		{"run null envelope", runListCmd, "null"},
		{"credentials", credListCmd, `{"rows":[]}`},
		{"channels", notifyChannelListCmd, `{"count":0}`},
		{"pages", pageListCmd, `{"error":"unavailable"}`},
		{"pages wrong type", pageListCmd, `{"pages":false}`},
		{"routine empty body", pipelineListCmd, ""},
		{"skill empty body", skillListCmd, ""},
		{"schedule trailing data", routineSchedulesListCmd, "[] {}"},
		{"webhook trailing data", routineWebhooksListCmd, "[] ["},
		{"crew trailing data", crewListCmd, "[] []"},
		{"agent trailing data", agentListCmd, "[] true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runListAgainst(t, tc.cmd, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tc.body) })
			if err == nil || out != "" {
				t.Fatalf("output %q, error %v; want a failed read without results", out, err)
			}
		})
	}
}

func TestListContinuation(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
	}{
		{"webhooks", routineWebhooksListCmd}, {"routines", pipelineListCmd}, {"schedules", routineSchedulesListCmd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cmd == pipelineListCmd {
				setFlagCov(t, tc.cmd, "search", "two words")
			}
			out, err := runListAgainst(t, tc.cmd, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if tc.cmd == pipelineListCmd && q.Get("q") != "two words" {
					t.Error("lost search")
				}
				if q.Get("offset") == "" {
					w.Header().Set("X-Next-Offset", "5")
					fmt.Fprint(w, `[{"id":"first","future":1}]`)
				} else if q.Get("offset") == "5" {
					fmt.Fprint(w, `[{"id":"second","future":2}]`)
				}
			})
			if err != nil || !strings.Contains(out, "first") || !strings.Contains(out, "second") {
				t.Fatalf("output %q, error %v", out, err)
			}
			if tc.cmd == pipelineListCmd && strings.Count(out, "future") != 2 {
				t.Fatal("lost unknown fields")
			}
		})
	}
}

func TestListAnswerNull(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
		body string
	}{
		{"inbox", inboxListCmd, `{"rows":null}`},
		{"runs", runListCmd, `{"data":null}`},
		{"credentials", credListCmd, `{"credentials":null}`},
		{"channels", notifyChannelListCmd, `{"channels":null}`},
		{"routine", pipelineListCmd, "null"},
		{"skill", skillListCmd, "null"},
		{"crew", crewListCmd, "null"},
		{"agent", agentListCmd, "null"},
		{"schedules", routineSchedulesListCmd, "null"},
		{"webhooks", routineWebhooksListCmd, "null"},
		{"pages", pageListCmd, `{"pages":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runListAgainst(t, tc.cmd, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tc.body) })
			if err != nil || !json.Valid([]byte(out)) {
				t.Fatalf("output %q, error %v", out, err)
			}
		})
	}
}

func TestListIncomplete(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cmd   *cobra.Command
		reply http.HandlerFunc
	}{
		{"missing later list", routineSchedulesListCmd, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("offset") {
				fmt.Fprint(w, `{}`)
				return
			}
			w.Header().Set("X-Next-Offset", "5")
			fmt.Fprint(w, `[{"id":"first"}]`)
		}},
		{"stuck offset", pipelineListCmd, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Next-Offset", "5")
			fmt.Fprint(w, `[{"id":"first"}]`)
		}},
		{"repeated cursor", inboxListCmd, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"rows":[{"id":"first"}],"has_more":true,"next_cursor":"again"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cmd == inboxListCmd {
				setFlagCov(t, tc.cmd, "all", "true")
			}
			out, err := runListAgainst(t, tc.cmd, tc.reply)
			if err == nil || out != "" {
				t.Fatalf("output %q, error %v", out, err)
			}
		})
	}
}

func TestListLimitWithEmptyFilteredPages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		w.Header().Set("X-Next-Offset", strconv.Itoa(offset+1))
		if offset == 0 || offset == 199 {
			fmt.Fprintf(w, `[{"id":"item-%d"}]`, offset)
			return
		}
		fmt.Fprint(w, "[]")
	}))
	defer srv.Close()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("server: "+srv.URL+"\nworkspace: cpagingws00000000001a\ntoken: test-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			cmd := exec.Command(buildCrewshipBinary(t), "routine", "list", "-f", format)
			cmd.Env = append(os.Environ(), "CREWSHIP_CONFIG="+cfg, "CREWSHIP_SERVER=", "CREWSHIP_TOKEN=", "CREWSHIP_PROFILE=", "CREWSHIP_WORKSPACE=")
			var stderr strings.Builder
			cmd.Stderr = &stderr
			output, err := cmd.Output()
			if err == nil || !strings.Contains(stderr.String(), "incomplete list") || !strings.Contains(stderr.String(), "200 pages") {
				t.Fatalf("exit %v, stderr %q", err, stderr.String())
			}
			var rows []map[string]any
			if (format == "json" && !json.Valid(output)) || yaml.Unmarshal(output, &rows) != nil || len(rows) != 2 || rows[0]["id"] != "item-0" || rows[1]["id"] != "item-199" {
				t.Fatalf("missing partial results: %s", output)
			}
		})
	}
}

func TestListRunHistory(t *testing.T) {
	for _, cmd := range []*cobra.Command{runListCmd, auditCmd} {
		t.Run(cmd.CommandPath(), func(t *testing.T) {
			setFlagCov(t, cmd, "page", "2")
			out, err := runListAgainst(t, cmd, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") != "2" {
					t.Error("wrong page")
					return
				}
				fmt.Fprint(w, `{"data":[{"id":"recent"}],"pagination":{"page":2,"total_pages":900}}`)
			})
			if err != nil || !strings.Contains(out, "--page 3") || strings.Count(out, "recent") != 1 {
				t.Fatalf("output %q, error %v", out, err)
			}
		})
	}
}

func TestListMachinePagingNotice(t *testing.T) {
	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			setFormatCov(t, format)
			setupListServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Total-Count", "8")
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"pages":[{"slug":"x","future":1}],"other":true}`)
			})
			setFlagCov(t, pageListCmd, "offset", "2")
			var stderr string
			var err error
			stdout, _ := covCaptureStdoutCli4(t, func() error {
				stderr = covCaptureStderr(t, func() { err = pageListCmd.RunE(pageListCmd, nil) })
				return err
			})
			if err != nil || !strings.Contains(stderr, "--offset 3") || strings.Contains(stdout, "offset") || !strings.Contains(stdout, "future") || !strings.Contains(stdout, "other") {
				t.Fatalf("output %q, stderr %q, error %v", stdout, stderr, err)
			}
		})
	}
}

func TestListRunDefaultKeepsOnePage(t *testing.T) {
	out, err := runListAgainst(t, runListCmd, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("page") {
			t.Error("unexpected page request")
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"recent"}],"pagination":{"page":1,"total_pages":900}}`)
	})
	if err != nil || !strings.Contains(out, "--page 2") || strings.Count(out, "recent") != 1 {
		t.Fatalf("output %q, error %v", out, err)
	}
}

func TestListLimitOnlyHistory(t *testing.T) {
	setFlagCov(t, notifyChannelDeliveriesCmd, "limit", "1")
	out, err := runListAgainst(t, notifyChannelDeliveriesCmd, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") != "1" {
			t.Error("wrong limit")
		}
		fmt.Fprint(w, `{"deliveries":[{"id":"recent"}]}`)
	})
	if err != nil || !strings.Contains(out, "--limit 2") || strings.Count(out, "recent") != 1 {
		t.Fatalf("output %q, error %v", out, err)
	}
}

func TestListEmptyPageNotice(t *testing.T) {
	stderr := covCaptureStderr(t, func() {
		warnListRemainder(listMeta{Known: true, Total: 8, Offset: 2}, 0)
	})
	if strings.Contains(stderr, "--offset") || !strings.Contains(stderr, "empty") || !strings.Contains(stderr, "8 total") {
		t.Fatalf("unexpected empty page hint %q", stderr)
	}
}

func TestListPageMachineKeepsChangedFields(t *testing.T) {
	for _, format := range []string{"json", "yaml", "ndjson"} {
		t.Run(format, func(t *testing.T) {
			setupListServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Total-Count", "1")
				fmt.Fprint(w, `[{"slug":"demo","name":{"localized":"Example"}}]`)
			})
			setFormatCov(t, format)
			out, err := covCaptureStdoutCli4(t, func() error { return pageListCmd.RunE(pageListCmd, nil) })
			if err != nil || !strings.Contains(out, "localized") || !strings.Contains(out, "Example") {
				t.Fatalf("output %q, error %v", out, err)
			}
		})
	}
}
