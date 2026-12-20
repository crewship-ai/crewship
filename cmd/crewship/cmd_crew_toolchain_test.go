package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

func TestToolchainStatusDoesNotRenderRequestedSelectorAsInstalledVersion(t *testing.T) {
	status := &provisionToolchain{Requested: []devcontainer.ToolchainRequest{{Binary: "codex", Selector: "latest"}}}
	rows := toolchainDetailRows(status)
	if len(rows) != 1 || rows[0][1] != "not recorded" {
		t.Fatalf("unknown build=%v", rows)
	}
	status.Built = &devcontainer.ToolchainInventory{ImageID: "sha256:fixture", Tools: []devcontainer.ToolchainTool{{Binary: "codex", Version: "0.153.2", Status: "observed"}, {Binary: "claude", Status: "probe_failed"}}}
	rows = toolchainDetailRows(status)
	if rows[1][1] != "0.153.2" || !strings.HasPrefix(rows[2][1], "unknown") {
		t.Fatalf("built rows=%v", rows)
	}
}

func TestCLIStartupEvidence(t *testing.T) {
	adapters := []string{"CLAUDE_CODE", "CODEX_CLI", "GEMINI_CLI", "OPENCODE", "CURSOR_CLI", "FACTORY_DROID"}
	requests, err := devcontainer.RequestedToolchain(nil, "", adapters)
	if err != nil || len(requests) != 6 {
		t.Fatalf("requests=%v err=%v", requests, err)
	}
	for _, req := range requests {
		t.Run(req.Binary, func(t *testing.T) {
			id := "sha256:" + strings.Repeat("a", 64)
			q := &devcontainer.ToolchainQualification{ImageID: id, Status: "passed", Tools: []devcontainer.ToolchainProbe{{Binary: req.Binary, Status: "passed"}}}
			inv := &devcontainer.ToolchainInventory{SchemaVersion: 1, Status: "recorded", ImageID: id, Qualification: q, Tools: []devcontainer.ToolchainTool{{Binary: req.Binary, Version: "1.2.3", Path: "/bin/" + req.Binary, Status: "observed"}}}
			tc := &provisionToolchain{Requested: []devcontainer.ToolchainRequest{req}, Built: inv}
			config := "{}"
			s := provisionStatusResponse{Status: "completed", CachedImage: &id, DevcontainerConfig: &config, Toolchain: tc}
			check := func(level doctorLevel, msg, hint string) {
				t.Helper()
				body, err := json.Marshal(s)
				if err != nil {
					t.Fatal(err)
				}
				got := checkAuthorCrew(covGetterFunc(func(string) (*http.Response, error) { return covHTTPResp(200, string(body)), nil }), "team")
				if got.Level != level || !strings.Contains(got.Message, msg) || !strings.Contains(got.Hint, hint) {
					t.Fatalf("want %s %q %q, got %+v", level, msg, hint, got)
				}
			}
			const rebuild = "crew rebuild team"
			check(doctorOK, req.Binary+" passed offline --version", "")
			check(doctorOK, "tool execution unverified", "")
			s.AgentsPendingRestart = 1
			check(doctorWarn, "previous image", "restart-agents team")
			s.AgentsPendingRestart = 0
			q.Tools[0].Status = "probe_failed"
			check(doctorWarn, req.Binary+" offline --version check: probe_failed", rebuild)
			q.Tools[0].Status = "passed"
			q.ImageID = "old"
			check(doctorWarn, "different image", rebuild)
			q.ImageID = id
			inv.Qualification = nil
			check(doctorWarn, "no offline", rebuild)
			inv.Qualification = q
			tc.Requested[0].Source = "mise"
			tc.Requested[0].Selector = "2.0.0"
			tc.Requested[0].Exact = true
			check(doctorWarn, req.Binary+" does not match", rebuild)
			if req.Binary == "claude" {
				for _, tcVersion := range []struct {
					selector string
					level    doctorLevel
				}{
					{"v2.0.0", doctorWarn}, {"2.0.0", doctorWarn}, {"v1.2.3", doctorOK}, {"1.2.3", doctorOK}, {"latest", doctorOK}, {"1.2", doctorOK},
				} {
					cfg := &devcontainer.Config{Features: map[string]map[string]any{"ghcr.io/devcontainers-extra/features/claude-code:2": {"version": tcVersion.selector}}}
					feature, err := devcontainer.RequestedToolchain(cfg, "", []string{"CLAUDE_CODE"})
					if err != nil || len(feature) != 1 || feature[0].Source != "devcontainer_feature" {
						t.Fatalf("feature %q: %+v %v", tcVersion.selector, feature, err)
					}
					tc.Requested = feature
					if tcVersion.level == doctorWarn {
						check(doctorWarn, "claude does not match requested version "+tcVersion.selector, rebuild)
					} else {
						check(doctorOK, "claude passed offline --version", "")
					}
				}
			}
			tc.Requested[0] = req
			inv.Tools[0].Status = "unrecognized_version"
			check(doctorWarn, "unrecognized_version", rebuild)
			inv.Tools = nil
			check(doctorWarn, req.Binary+" missing", rebuild)
			tc.Built = nil
			check(doctorWarn, "no build inventory", rebuild)
			tc.Requested = []devcontainer.ToolchainRequest{}
			check(doctorOK, "no adapter CLI", "")
			s.CachedImage = nil
			check(doctorWarn, "no cached image", rebuild)
		})
	}
}
