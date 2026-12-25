package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/moby/moby/api/types/container"
)

func sandboxTestSpec() provider.SandboxSpec {
	return provider.SandboxSpec{Lifetime: time.Minute, ID: "qualification-a", ImageID: "sha256:" + strings.Repeat("a", 64), MemoryBytes: 128 << 20, NanoCPUs: 1e9, PIDs: 32}
}
func TestSandboxRefusesUnsupportedBeforeDocker(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*provider.SandboxSpec)
		owner string
	}{
		{"missing owner", func(*provider.SandboxSpec) {}, ""},
		{"unbounded lifetime", func(s *provider.SandboxSpec) { s.Lifetime = 0 }, "installation"},
		{"mutable image", func(s *provider.SandboxSpec) { s.ImageID = "ubuntu:latest" }, "installation"},
		{"mounts", func(s *provider.SandboxSpec) {
			s.Mounts = []provider.SandboxMount{{ResourceID: "volume", Target: "/data"}}
		}, "installation"},
		{"unbounded memory", func(s *provider.SandboxSpec) { s.MemoryBytes = 0 }, "installation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected daemon call %s", r.URL.Path) })
			defer close()
			p.cfg.InstanceID = tc.owner
			spec := sandboxTestSpec()
			tc.edit(&spec)
			if _, err := p.CreateSandbox(context.Background(), spec); err == nil {
				t.Fatal("accepted unsupported request")
			}
		})
	}
}
func TestSandboxForeignOperationsAreRefused(t *testing.T) {
	for _, op := range []string{"inspect", "exec", "remove"} {
		t.Run(op, func(t *testing.T) {
			p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("foreign mutation %s", r.Method)
				}
				json.NewEncoder(w).Encode(map[string]any{"Id": "foreign", "Image": sandboxTestSpec().ImageID, "Config": map[string]any{"Labels": map[string]string{"crewship.instance-id": "other", "crewship.sandbox-id": "qualification-a", "crewship.sandbox-kind": "offline-v1"}}})
			})
			defer close()
			p.cfg.InstanceID = "installation"
			ref := provider.SandboxRef{ID: "qualification-a", RuntimeID: "foreign", ImageID: sandboxTestSpec().ImageID}
			var err error
			switch op {
			case "inspect":
				_, err = p.InspectSandbox(context.Background(), ref)
			case "exec":
				_, err = p.ExecSandbox(context.Background(), ref, provider.SandboxExec{Command: []string{"true"}, Timeout: time.Second, OutputLimit: 256})
			case "remove":
				err = p.RemoveSandbox(context.Background(), ref)
			}
			if !errors.Is(err, provider.ErrSandboxDenied) {
				t.Fatalf("foreign access: %v", err)
			}
		})
	}
}
func TestSandboxRejectsImplicitImageVolumes(t *testing.T) {
	p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/images/") {
			t.Errorf("unexpected call %s", r.URL.Path)
		}
		json.NewEncoder(w).Encode(map[string]any{"Id": sandboxTestSpec().ImageID, "Config": map[string]any{"Volumes": map[string]any{"/data": map[string]any{}}}})
	})
	defer close()
	p.cfg.InstanceID = "installation"
	if _, err := p.CreateSandbox(context.Background(), sandboxTestSpec()); !errors.Is(err, provider.ErrSandboxDenied) {
		t.Fatalf("implicit volume: %v", err)
	}
}

func TestSandboxCreationPreservesHomeInstalledTools(t *testing.T) {
	var created struct {
		container.Config
		HostConfig *container.HostConfig
	}
	started := false
	p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/version"):
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"Components": []any{map[string]string{"Name": "Engine"}}})
		case strings.Contains(r.URL.Path, "/images/"):
			json.NewEncoder(w).Encode(map[string]any{"Id": sandboxTestSpec().ImageID, "Config": map[string]any{}})
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Error(err)
				http.Error(w, "invalid create request", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"Id": "owned-sandbox"})
		case strings.HasSuffix(r.URL.Path, "/start"):
			started = true
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/json"):
			json.NewEncoder(w).Encode(map[string]any{"Id": "owned-sandbox", "Image": sandboxTestSpec().ImageID, "Config": created.Config, "HostConfig": created.HostConfig, "State": map[string]bool{"Running": started}})
		default:
			t.Errorf("unexpected Docker call %s %s", r.Method, r.URL.Path)
		}
	})
	defer close()
	p.cfg.InstanceID = "installation"
	if _, err := p.CreateSandbox(context.Background(), sandboxTestSpec()); err != nil {
		t.Fatal(err)
	}
	if _, masked := created.HostConfig.Tmpfs["/home/agent"]; masked {
		t.Fatal("sandbox hides image-installed CLI binaries and symlink targets under /home/agent")
	}
	var home string
	for _, kv := range created.Env {
		if strings.HasPrefix(kv, "HOME=") {
			home = strings.TrimPrefix(kv, "HOME=")
		}
	}
	if home == "" || home == "/home/agent" || created.HostConfig.Tmpfs[home] == "" {
		t.Fatalf("sandbox requires a separate fresh writable HOME: %q", home)
	}
	if !created.HostConfig.ReadonlyRootfs || created.HostConfig.NetworkMode != "none" {
		t.Fatal("image tool paths must remain read-only and offline")
	}
}
func TestSandboxOutputIsBounded(t *testing.T) {
	b := &sandboxOutput{limit: 4}
	if _, err := b.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("de")); !errors.Is(err, provider.ErrSandboxOutputLimit) {
		t.Fatal(err)
	}
	if b.String() != "abc" {
		t.Fatal("limit modified prior output")
	}
}

func TestOfflineSandboxAuditRejectsWeakenedConfiguration(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*container.InspectResponse)
	}{
		{"inherited healthcheck", func(c *container.InspectResponse) { c.Config.Healthcheck = nil }},
		{"active healthcheck", func(c *container.InspectResponse) { c.Config.Healthcheck.Test = []string{"CMD", "true"} }},
		{"host network", func(c *container.InspectResponse) { c.HostConfig.NetworkMode = "host" }},
		{"capability", func(c *container.InspectResponse) { c.HostConfig.CapAdd = []string{"NET_ADMIN"} }},
		{"missing no-new-privileges", func(c *container.InspectResponse) { c.HostConfig.SecurityOpt = nil }},
		{"host pid", func(c *container.InspectResponse) { c.HostConfig.PidMode = "host" }},
		{"implicit mount", func(c *container.InspectResponse) {
			c.Mounts = []container.MountPoint{{Source: "/host", Destination: "/data"}}
		}},
		{"unbounded pids", func(c *container.InspectResponse) { c.HostConfig.PidsLimit = nil }},
		{"extra tmpfs", func(c *container.InspectResponse) { c.HostConfig.Tmpfs["/extra"] = "rw" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pids := int64(64)
			c := container.InspectResponse{HostConfig: &container.HostConfig{NetworkMode: "none", IpcMode: "private", CgroupnsMode: "private", ReadonlyRootfs: true, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"}, Resources: container.Resources{Memory: 128 << 20, MemorySwap: 128 << 20, NanoCPUs: 1e9, PidsLimit: &pids}, Tmpfs: map[string]string{provider.SandboxHome: "rw,nosuid,nodev,size=67108864,uid=1001,gid=1001,mode=0700", "/tmp": "rw,nosuid,nodev,noexec,size=16777216,mode=1777"}}, Config: &container.Config{User: "1002:1002", Healthcheck: &container.HealthConfig{Test: []string{"NONE"}}}}
			if err := auditOfflineSandbox(c); err != nil {
				t.Fatal("valid fixture rejected", err)
			}
			tc.mutate(&c)
			if !errors.Is(auditOfflineSandbox(c), provider.ErrSandboxDenied) {
				t.Fatal("weakened configuration accepted")
			}
		})
	}
}

func TestSandboxLostCreateResponse(t *testing.T) {
	for _, tc := range []string{"owned", "late owned", "late foreign", "delete failure", "conflict", "empty response", "replaced", "previous attempt", "foreign", "different sandbox", "different kind", "different image", "short id"} {
		t.Run(tc, func(t *testing.T) {
			spec := sandboxTestSpec()
			id := strings.Repeat("b", 64)
			image := spec.ImageID
			var created container.Config
			var name string
			removed := false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			inspected := 0
			var mu sync.Mutex
			p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				// Cleanup can arrive on another connection while create unwinds.
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(r.URL.Path, "/images/"):
					json.NewEncoder(w).Encode(map[string]any{"Id": spec.ImageID, "Config": map[string]any{}})
				case strings.HasSuffix(r.URL.Path, "/containers/create"):
					name = r.URL.Query().Get("name")
					if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
						t.Error(err)
						return
					}
					if created.Labels[sandboxAttemptLabel] == "" || name == "" {
						t.Error("missing attempt identity")
					}
					switch tc {
					case "previous attempt":
						created.Labels[sandboxAttemptLabel] = "stale"
					case "foreign", "late foreign":
						created.Labels[resourcelifecycle.InstanceLabel] = "other"
					case "different sandbox":
						created.Labels[sandboxInstanceLabel] = "other"
					case "different kind":
						created.Labels[sandboxKindLabel] = "other"
					case "different image":
						image = "sha256:" + strings.Repeat("c", 64)
					case "short id":
						id = "short"
					}
					if tc == "conflict" {
						http.Error(w, "conflict", 409)
						return
					}
					if strings.HasPrefix(tc, "late") {
						cancel()
						// Returning first would race client cancellation with an empty HTTP 200.
						select {
						case <-r.Context().Done():
						case <-time.After(5 * time.Second):
							t.Error("client did not cancel the create request")
						}
						return
					}
					// The daemon accepted create, but the client cannot decode its response.
					w.WriteHeader(http.StatusCreated)
					if tc == "empty response" {
						_, _ = w.Write([]byte("{}"))
						return
					}
					_, _ = w.Write([]byte("{"))
				case strings.HasSuffix(r.URL.Path, "/json"):
					inspected++
					if inspected == 1 && strings.HasPrefix(tc, "late") {
						http.Error(w, "not found", 404)
						return
					}
					if tc == "replaced" && strings.HasSuffix(r.URL.Path, "/"+id+"/json") {
						created.Labels[sandboxAttemptLabel] = "changed"
					}
					if !strings.HasSuffix(r.URL.Path, "/"+name+"/json") && !strings.HasSuffix(r.URL.Path, "/"+id+"/json") {
						t.Error(r.URL.Path)
					}
					json.NewEncoder(w).Encode(map[string]any{"Id": id, "Image": image, "Config": created})
				case r.Method == "DELETE":
					if !strings.HasSuffix(r.URL.Path, "/"+id) || removed {
						t.Errorf("unexpected removal %s", r.URL.Path)
					}
					removed = true
					if r.URL.Query().Get("force") != "1" || r.URL.Query().Has("v") {
						t.Error(r.URL.RawQuery)
					}
					if tc == "delete failure" {
						http.Error(w, "sensitive fixture", 500)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			})
			p.cfg.InstanceID = "installation"
			_, err := p.CreateSandbox(ctx, spec)
			close() // Wait for all handlers before reading their state.
			if err == nil || removed != (tc == "owned" || tc == "empty response" || tc == "late owned" || tc == "delete failure") {
				t.Fatalf("err=%v removed=%v", err, removed)
			}
			if tc == "conflict" && inspected != 0 || tc == "late foreign" && inspected != 2 || tc == "late owned" && inspected != 3 {
				t.Fatal(inspected)
			}
			if strings.HasPrefix(tc, "late") && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if tc == "delete failure" && (!strings.Contains(err.Error(), "cleanup unconfirmed") || strings.Contains(err.Error(), "sensitive fixture")) {
				t.Fatal(err)
			}
		})
	}
}

func TestSandboxPodmanExpandedDrops(t *testing.T) {
	id := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name   string
		accept bool
	}{
		{"podman", true},
		{"compat defaults", true},
		{"ALL without proof", false},
		{"malformed", false},
		{"docker", false},
		{"unknown engine", false},
		{"missing proof", false},
		{"wrong ID", false},
		{"null", false},
		{"missing bounding", false},
		{"effective", false},
		{"bounding", false},
		{"CapAdd", false},
		{"Privileged", false},
		{"ReadonlyRootfs", false},
		{"SecurityOpt", false},
		{"conflicting options", false},
		{"MemorySwap", false},
		{"Tmpfs", false},
		{"Healthcheck", false},
		{"NanoCPUs", false},
		{"PidMode", false},
		{"UTSMode", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var created struct {
				container.Config
				HostConfig *container.HostConfig
			}
			var starts atomic.Int32
			p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				enc := json.NewEncoder(w)
				switch {
				case strings.HasSuffix(r.URL.Path, "/version"):
					engine := "Podman Engine"
					if tc.name == "docker" {
						engine = "Engine"
					}
					if tc.name == "unknown engine" {
						w.WriteHeader(500)
						return
					}
					enc.Encode(map[string]any{"Components": []any{map[string]string{"Name": engine, "Version": "6.2.0"}}})
				case strings.Contains(r.URL.Path, "/images/"):
					enc.Encode(map[string]any{"Id": sandboxTestSpec().ImageID, "Config": map[string]any{}})
				case strings.HasSuffix(r.URL.Path, "/containers/create"):
					if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
						t.Error(err)
						return
					}
					h := created.HostConfig
					h.SecurityOpt = []string{"no-new-privileges"}
					h.CapDrop = strings.Fields("CHOWN DAC_OVERRIDE FOWNER FSETID KILL NET_BIND_SERVICE SETFCAP SETGID SETPCAP SETUID SYS_CHROOT")
					h.Tmpfs["/tmp"] = "nodev,rw,nosuid,noexec,size=16777216,mode=1777"
					h.PidMode = "private"
					h.UTSMode = "private"
					switch tc.name {
					case "ALL without proof":
						h.CapDrop = []string{"ALL"}
						fallthrough
					case "compat defaults":
						h.PidMode = ""
						h.UTSMode = ""
						h.Tmpfs["/tmp"] = sandboxTmpOptions
					case "CapAdd":
						h.CapAdd = []string{"CHOWN"}
					case "Privileged":
						h.Privileged = true
					case "ReadonlyRootfs":
						h.ReadonlyRootfs = false
					case "SecurityOpt":
						h.SecurityOpt = []string{"no-new-privileges:false"}
					case "conflicting options":
						h.SecurityOpt = append(h.SecurityOpt, "no-new-privileges:false")
					case "MemorySwap":
						h.MemorySwap = -1
					case "Tmpfs":
						h.Tmpfs["/tmp"] = "rw"
					case "Healthcheck":
						created.Healthcheck.Test = []string{"CMD", "true"}
					case "NanoCPUs":
						h.NanoCPUs = 0
					case "PidMode":
						h.PidMode = "host"
					case "UTSMode":
						h.UTSMode = "host"
					}
					w.WriteHeader(201)
					enc.Encode(map[string]string{"Id": id})
				case r.Method == "DELETE":
					w.WriteHeader(204)
				case strings.HasSuffix(r.URL.Path, "/start"):
					starts.Add(1)
					w.WriteHeader(204)
				case r.URL.Path == "/v6.2.0/libpod/containers/"+id+"/json":
					proof := map[string]any{"Id": id, "EffectiveCaps": []string{}, "BoundingCaps": []string{}}
					switch tc.name {
					case "malformed":
						w.Write([]byte("{"))
						return
					case "missing proof", "ALL without proof":
						w.WriteHeader(404)
						return
					case "wrong ID":
						proof["Id"] = "other"
					case "null":
						proof["EffectiveCaps"] = nil
					case "missing bounding":
						delete(proof, "BoundingCaps")
					case "effective":
						proof["EffectiveCaps"] = []string{"CAP_CHOWN"}
					case "bounding":
						proof["BoundingCaps"] = []string{"CAP_CHOWN"}
					}
					if starts.Load() > 0 {
						// The pre-start evidence must never be reused at exec.
						proof["BoundingCaps"] = []string{"CAP_CHOWN"}
					}
					enc.Encode(proof)
				case strings.HasSuffix(r.URL.Path, "/containers/"+id+"/json"):
					enc.Encode(map[string]any{"Id": id, "Image": sandboxTestSpec().ImageID, "Config": created.Config, "HostConfig": created.HostConfig, "State": map[string]bool{"Running": starts.Load() > 0}})
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			})
			defer close()
			p.cfg.InstanceID = "installation"
			p.detected = DetectResult{Runtime: "podman", Version: "6.2.0"}
			ref, err := p.CreateSandbox(context.Background(), sandboxTestSpec())
			if tc.accept {
				if err != nil || starts.Load() != 1 {
					t.Fatalf("expected one start: %v", err)
				}
				_, err = p.ExecSandbox(t.Context(), ref, provider.SandboxExec{Command: []string{"cli", "--version"}, Timeout: time.Second, OutputLimit: 128})
				var rejection *provider.SandboxError
				if !errors.As(err, &rejection) || rejection.Field != "BoundingCaps" {
					t.Fatalf("expected fresh proof before exec, got %v", err)
				}
			} else if !errors.Is(err, provider.ErrSandboxDenied) || starts.Load() != 0 {
				t.Fatalf("expected denial before start: %v", err)
			}
		})
	}
}
