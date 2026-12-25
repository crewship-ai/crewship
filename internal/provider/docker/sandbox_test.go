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
			if err := auditOfflineSandbox(c, false); err != nil {
				t.Fatal("valid fixture rejected", err)
			}
			tc.mutate(&c)
			if !errors.Is(auditOfflineSandbox(c, false), provider.ErrSandboxDenied) {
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
				case strings.HasSuffix(r.URL.Path, "/version"):
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{"Components": []any{map[string]string{"Name": "Engine"}}})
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

const emptyKernelCaps = "CapInh:\t0000000000000000\nCapPrm:\t0000000000000000\nCapEff:\t0000000000000000\nCapBnd:\t0000000000000000\nCapAmb:\t0000000000000000\nNoNewPrivs:\t1\n"

func TestSandboxKernelStatus(t *testing.T) {
	if err := auditKernelStatus([]byte(emptyKernelCaps)); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(emptyKernelCaps), "\n") {
		field, _, _ := strings.Cut(line, ":")
		for _, replacement := range []string{"", line + "\n" + line, field + ": invalid", field + ": 0000000000000001", field + ": 0"} {
			err := auditKernelStatus([]byte(strings.Replace(emptyKernelCaps, line, replacement, 1)))
			var failure *provider.SandboxError
			if !errors.As(err, &failure) || failure.Field != field {
				t.Errorf("%s accepted %q or wrong diagnosis: %v", field, replacement, err)
			}
		}
	}
}

func TestSandboxPodmanExpandedDrops(t *testing.T) {
	id := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name          string
		start, accept bool
	}{
		{"podman", true, true},
		{"ALL", true, true},
		{"unknown engine", false, false},
		{"docker", false, false},
		{"unavailable proc", true, false},
		{"remote", true, false},
		{"zero pid", true, false},
		{"changed pid", true, false},
		{"changed ID", true, false},
		{"stopped", true, false},
		{"restarted", true, false},
		{"nonzero", true, false},
		{"missing proof", true, false},
		{"ALL without proof", true, false},
		{"CapAdd", false, false},
		{"Privileged", false, false},
		{"ReadonlyRootfs", false, false},
		{"SecurityOpt", false, false},
		{"conflicting options", false, false},
		{"MemorySwap", false, false},
		{"Tmpfs", false, false},
		{"extra option", false, false},
		{"duplicate option", false, false},
		{"missing option", false, false},
		{"Healthcheck", false, false},
		{"NanoCPUs", false, false},
		{"PidMode", false, false},
		{"UTSMode", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var created struct {
				container.Config
				HostConfig *container.HostConfig
			}
			var starts, reads, removed atomic.Int32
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
					if tc.name != "docker" && h.Tmpfs[provider.SandboxHome] != "rw,nosuid,nodev,size=67108864,mode=1777" {
						t.Error("invalid Podman home options")
					}
					h.SecurityOpt = []string{"no-new-privileges"}
					h.CapDrop = strings.Fields("CHOWN DAC_OVERRIDE FOWNER FSETID KILL NET_BIND_SERVICE SETFCAP SETGID SETPCAP SETUID SYS_CHROOT")
					if tc.name != "docker" {
						h.PidMode = "private"
						h.UTSMode = "private"
						for k := range h.Tmpfs {
							h.Tmpfs[k] += ",rprivate,tmpcopyup"
						}
					}
					switch tc.name {
					case "ALL", "ALL without proof":
						h.PidMode = ""
						h.UTSMode = ""
						h.CapDrop = []string{"ALL"}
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
					case "duplicate option":
						h.Tmpfs["/tmp"] += ",tmpcopyup"
					case "missing option":
						h.Tmpfs["/tmp"] = strings.Replace(h.Tmpfs["/tmp"], "noexec,", "", 1)
					case "extra option":
						h.Tmpfs[provider.SandboxHome] += ",suid"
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
					if !strings.HasSuffix(r.URL.Path, "/containers/"+id) {
						t.Error("unexpected cleanup target")
					}
					removed.Add(1)
					w.WriteHeader(204)
				case strings.HasSuffix(r.URL.Path, "/start"):
					starts.Add(1)
					w.WriteHeader(204)
				case strings.HasSuffix(r.URL.Path, "/containers/"+id+"/json"):
					state := container.State{Running: starts.Load() > 0, Pid: 125, StartedAt: "initial"}
					current := id
					if tc.name == "zero pid" {
						state.Pid = 0
					}
					if reads.Load() > 0 {
						switch tc.name {
						case "changed pid":
							state.Pid++
						case "changed ID":
							current = strings.Repeat("c", 64)
						case "stopped":
							state.Running = false
						case "restarted":
							state.StartedAt = "new"
						}
					}
					enc.Encode(map[string]any{"Id": current, "Image": sandboxTestSpec().ImageID, "Config": created.Config, "HostConfig": created.HostConfig, "State": state, "EffectiveCaps": nil, "BoundingCaps": nil})
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			})
			defer close()
			p.cfg.InstanceID = "installation"
			if tc.name != "remote" {
				p.sandboxProcessStatus = func(_ context.Context, got string, pid int) ([]byte, error) {
					if got != id || pid != 125 || starts.Load() != 1 {
						t.Error("incorrect status lookup")
					}
					n := reads.Add(1)
					if tc.name == "unavailable proc" {
						return nil, sandboxDenied("ProcStatus")
					}
					if tc.name == "missing proof" || tc.name == "ALL without proof" {
						return nil, nil
					}
					if tc.name == "nonzero" || n > 1 {
						return []byte(strings.Replace(emptyKernelCaps, "CapBnd:\t0000000000000000", "CapBnd:\t0000000000000001", 1)), nil
					}
					return []byte(emptyKernelCaps), nil
				}
			}
			spec := sandboxTestSpec()
			spec.MemoryBytes = 512 << 20
			spec.PIDs = 64
			ref, err := p.CreateSandbox(t.Context(), spec)
			if (starts.Load() == 1) != tc.start {
				t.Fatalf("starts=%d err=%v", starts.Load(), err)
			}
			if tc.accept {
				if err != nil || removed.Load() != 0 || reads.Load() != 1 {
					t.Fatalf("expected audited start: %v", err)
				}
				_, err = p.ExecSandbox(t.Context(), ref, provider.SandboxExec{Command: []string{"cli", "--version"}, Timeout: time.Second, OutputLimit: 128})
				var rejection *provider.SandboxError
				if !errors.As(err, &rejection) || rejection.Field != "CapBnd" {
					t.Fatalf("expected fresh proof before exec, got %v", err)
				}
			} else if !errors.Is(err, provider.ErrSandboxDenied) || (tc.name != "unknown engine" && removed.Load() != 1) {
				t.Fatalf("expected denial and cleanup: %v removed=%d", err, removed.Load())
			}
		})
	}
}
