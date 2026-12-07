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
		case strings.HasSuffix(path, "/approve"):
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
