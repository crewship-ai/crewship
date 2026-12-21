package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// netCLIServer stubs one crew with a host list and records every write.
func netCLIServer(t *testing.T, domains []string) (*httptest.Server, *[]string) {
	t.Helper()
	var writes []string
	mode := "restricted"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case path == "/api/v1/crews":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"id": imgCLICrewID, "slug": "ops"}})
		case path == "/api/v1/crews/"+imgCLICrewID && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": imgCLICrewID, "slug": "ops", "network_mode": mode, "allowed_domains": domains, "network_apply_state": "active"})
		case path == "/api/v1/crews/"+imgCLICrewID && r.Method == http.MethodPatch:
			raw, _ := io.ReadAll(r.Body)
			writes = append(writes, "PATCH "+string(raw))
			var body struct {
				Add     *string   `json:"add_allowed_domain"`
				Domains *[]string `json:"allowed_domains"`
				Mode    *string   `json:"network_mode"`
			}
			_ = json.Unmarshal(raw, &body)
			if body.Add != nil {
				domains = append(domains, *body.Add)
			}
			if body.Domains != nil {
				domains = *body.Domains
			}
			if body.Mode != nil {
				mode = *body.Mode
			}
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case strings.HasSuffix(path, "/approve") || strings.HasSuffix(path, "/feedback"):
			raw, _ := io.ReadAll(r.Body)
			writes = append(writes, "POST "+path+" "+string(raw))
			_ = json.NewEncoder(w).Encode(map[string]any{})
		default:
			http.Error(w, `{"error":"unexpected path"}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &writes
}

func runNetCLI(t *testing.T, bin, url string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, append(append([]string{"crew", "network"}, args...), "--server", url, "--format", "json")...)
	cmd.Env = append(os.Environ(), "CREWSHIP_CONFIG="+imgCLIConfig(t))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestAcceptance_CrewNetwork(t *testing.T) {
	bin := buildCrewshipBinary(t)

	t.Run("show lists the allowed hosts", func(t *testing.T) {
		srv, _ := netCLIServer(t, []string{"httpbin.org", "*.github.com"})
		out, err := runNetCLI(t, bin, srv.URL, "show", "ops")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		var got crewNetworkView
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got.Access != "Selected hosts" || strings.Join(got.AllowedDomains, ",") != "httpbin.org,*.github.com" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("allow adds each host through the reviewed add path", func(t *testing.T) {
		srv, writes := netCLIServer(t, nil)
		out, err := runNetCLI(t, bin, srv.URL, "allow", "ops", "httpbin.org", "pypi.org")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if len(*writes) != 2 || !strings.Contains((*writes)[0], `"add_allowed_domain":"httpbin.org"`) {
			t.Fatalf("writes %v", *writes)
		}
		out, err = runNetCLI(t, bin, srv.URL, "allow", "ops", "*.github.com")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if len(*writes) != 3 || !strings.Contains((*writes)[2], `"allowed_domains":["httpbin.org","pypi.org","*.github.com"]`) {
			t.Fatalf("wildcard writes %v", *writes)
		}
	})

	t.Run("remove keeps the other hosts", func(t *testing.T) {
		srv, writes := netCLIServer(t, []string{"httpbin.org", "pypi.org"})
		out, err := runNetCLI(t, bin, srv.URL, "remove", "ops", "HTTPBIN.org")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if len(*writes) != 1 || !strings.Contains((*writes)[0], `"allowed_domains":["pypi.org"]`) {
			t.Fatalf("writes %v", *writes)
		}
	})

	t.Run("remove of an unknown host changes nothing", func(t *testing.T) {
		srv, writes := netCLIServer(t, []string{"pypi.org"})
		if out, err := runNetCLI(t, bin, srv.URL, "remove", "ops", "example.com"); err == nil {
			t.Fatalf("succeeded: %s", out)
		}
		if len(*writes) != 0 {
			t.Fatalf("writes %v", *writes)
		}
	})

	t.Run("providers clears the list", func(t *testing.T) {
		srv, writes := netCLIServer(t, []string{"pypi.org"})
		out, err := runNetCLI(t, bin, srv.URL, "access", "ops", "providers")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if len(*writes) != 1 || !strings.Contains((*writes)[0], `"allowed_domains":[]`) {
			t.Fatalf("writes %v", *writes)
		}
	})

	t.Run("hosts without a host is refused, not printed as unchanged", func(t *testing.T) {
		srv, writes := netCLIServer(t, nil)
		out, err := runNetCLI(t, bin, srv.URL, "access", "ops", "hosts")
		if err == nil || !strings.Contains(out, "needs at least one allowed host") {
			t.Fatalf("err=%v out=%s", err, out)
		}
		if len(*writes) != 0 {
			t.Fatalf("writes %v", *writes)
		}
	})

	t.Run("open names the hosts it removes", func(t *testing.T) {
		srv, writes := netCLIServer(t, []string{"pypi.org", "example.com"})
		out, err := runNetCLI(t, bin, srv.URL, "access", "ops", "open")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if !strings.Contains(out, "Removed the allowed hosts, which Open internet does not use: pypi.org, example.com") ||
			!strings.Contains(out, "crewship crew network access ops providers && crewship crew network allow ops pypi.org example.com") {
			t.Fatalf("output does not name the removed hosts:\n%s", out)
		}
		if len(*writes) != 1 || !strings.Contains((*writes)[0], `"network_mode":"free"`) {
			t.Fatalf("writes %v", *writes)
		}
	})

	t.Run("reply sends one reason", func(t *testing.T) {
		srv, writes := netCLIServer(t, nil)
		if out, err := runNetCLI(t, bin, srv.URL, "reply", "chat1", "req1", "--reason", "docs"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if out, err := runNetCLI(t, bin, srv.URL, "reply", "chat1", "req1"); err == nil {
			t.Fatalf("neither flag accepted: %s", out)
		}
		if len(*writes) != 1 || !strings.Contains((*writes)[0], "/chats/chat1/network-requests/req1/feedback") || !strings.Contains((*writes)[0], `"reason":"docs"`) {
			t.Fatalf("writes %v", *writes)
		}
	})

	t.Run("approve reports the cli surface", func(t *testing.T) {
		srv, writes := netCLIServer(t, nil)
		out, err := runNetCLI(t, bin, srv.URL, "approve", "ops", "req1")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if len(*writes) != 1 || !strings.Contains((*writes)[0], "/network-requests/req1/approve") || !strings.Contains((*writes)[0], `"source":"cli"`) {
			t.Fatalf("writes %v", *writes)
		}
	})
}

func TestAcceptance_CrewCreateRuntimeImageAndHome(t *testing.T) {
	bin := buildCrewshipBinary(t)
	var created map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/crews" && r.Method == http.MethodPost:
			_ = json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": imgCLICrewID, "slug": "ops", "name": "Ops"})
		case r.URL.Path == "/api/v1/crews":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"id": imgCLICrewID, "slug": "ops"}})
		case r.URL.Path == "/api/v1/crews/"+imgCLICrewID+"/home-folders":
			_ = json.NewEncoder(w).Encode(map[string]any{"folders_available": true, "backup_status": "ok",
				"folders":       []map[string]any{{"path": ".claude", "size_bytes": 2048, "modified_at": "2026-12-07T10:00:00Z"}},
				"latest_backup": map[string]any{"created_at": "2026-12-07T09:00:00Z", "home_captured": true}})
		default:
			http.Error(w, `{"error":"unexpected path"}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	run := func(args ...string) string {
		cmd := exec.Command(bin, append(args, "--server", srv.URL)...)
		cmd.Env = append(os.Environ(), "CREWSHIP_CONFIG="+imgCLIConfig(t))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("crew", "create", "--name", "Ops", "--runtime-image", "mcr.microsoft.com/devcontainers/python:1-3.12-bookworm")
	if created["runtime_image"] != "mcr.microsoft.com/devcontainers/python:1-3.12-bookworm" {
		t.Fatalf("create body %v", created)
	}
	out := run("crew", "home", "ops")
	if !strings.Contains(out, ".claude") || !strings.Contains(out, "home included") {
		t.Fatalf("home output:\n%s", out)
	}
}

// A change the server is still applying is not printed as "saved": the
// command waits until the state settles and prints what is true then.
func TestAcceptance_CrewNetworkWaitsForTheChangeToApply(t *testing.T) {
	bin := buildCrewshipBinary(t)
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/crews":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"id": imgCLICrewID, "slug": "ops"}})
		case r.URL.Path == "/api/v1/crews/"+imgCLICrewID && r.Method == http.MethodGet:
			gets++
			state := "saved"
			if gets > 3 {
				state = "active"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": imgCLICrewID, "slug": "ops", "network_mode": "restricted", "allowed_domains": []string{"example.com"}, "network_apply_state": state})
		case r.URL.Path == "/api/v1/crews/"+imgCLICrewID && r.Method == http.MethodPatch:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		default:
			http.Error(w, `{"error":"unexpected path"}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	cmd := exec.Command(bin, "crew", "network", "allow", "ops", "example.com", "--server", srv.URL)
	cmd.Env = append(os.Environ(), "CREWSHIP_CONFIG="+imgCLIConfig(t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(string(out), "in effect") || strings.Contains(string(out), "still applying") {
		t.Fatalf("output does not show the settled state:\n%s", out)
	}
}
