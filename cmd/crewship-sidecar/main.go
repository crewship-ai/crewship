package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/crewship-ai/crewship/internal/logging"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/sidecar"
)

// version is overridden at build time via ldflags (-X main.version=...).
// Defaults to "dev" for local builds.
var version = "dev"

// Kept as a constructor so a test-built executable can exercise this exact
// bootstrap with an owned offline transport. Production always uses NewServer.
var newServer = sidecar.NewServer

// sidecarInput is the JSON payload piped via stdin from the orchestrator.
// It carries credentials, optional memory configuration, and IPC config for assignment routing.
type sidecarInput struct {
	ManagedStop   bool                         `json:"managed_stop,omitempty"`
	Credentials   []sidecar.Credential         `json:"credentials"`
	Memory        *sidecar.MemoryConfig        `json:"memory,omitempty"`
	IPC           *sidecar.IPCConfig           `json:"ipc,omitempty"`
	RouteAuth     *sidecar.RouteAuth           `json:"route_auth,omitempty"`
	CrewMembers   []sidecar.CrewMember         `json:"crew_members,omitempty"`
	NetworkPolicy *sidecar.NetworkPolicyConfig `json:"network_policy,omitempty"`
	MCPServers    []sidecar.MCPServerInput     `json:"mcp_servers,omitempty"`
	// MCPGatewayV1 is set by the orchestrator when credentials.mcp_gateway_v1
	// is on: serve /mcp/gateway/v1/{server_id} and disable the legacy gateway.
	MCPGatewayV1      bool   `json:"mcp_gateway_v1,omitempty"`
	ConfigFingerprint string `json:"config_fingerprint,omitempty"`
	// GitHubBroker is set when credentials.github_broker is on.
	GitHubBroker *sidecar.GitHubBrokerConfig `json:"github_broker,omitempty"`
}

// probePeerFlag starts the process that the capture probe signals.
const probePeerFlag = "--host-capture-probe-peer"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--memory-publish-v2" {
		os.Exit(runAuthorizedMemoryPublish(os.Args[2:], func() error { return requestPublication(os.Stdin, os.Stdout) }))
	}
	if len(os.Args) > 1 && os.Args[1] == "--memory-publish-v1" {
		os.Exit(runMemoryPublish(os.Args[2:]))
	}
	if len(os.Args) > 1 && (os.Args[1] == "--crew-file-read" || os.Args[1] == "--crew-file-read-v2") {
		os.Exit(runCrewFileRead(os.Args[2:], os.Stdout))
	}
	if len(os.Args) > 1 && os.Args[1] == "--crew-file-read-direct" {
		os.Exit(runDirectCrewFileRead(os.Args[2:], os.Stdout))
	}
	if len(os.Args) > 1 && os.Args[1] == "--crew-file-read-plain" {
		os.Exit(runPlainCrewFileRead(os.Args[2:], os.Stdout))
	}
	// A flag is intentional: old binaries reject it rather than starting the
	// proxy after flag parsing stops at an unrecognized positional command.
	if len(os.Args) == 2 && os.Args[1] == "--host-capture-probe-v1" {
		os.Exit(runStopProcessCommand([]string{"--probe"}, os.Stdout))
	}
	if len(os.Args) > 1 && os.Args[1] == provider.StartInSessionFlag {
		os.Exit(runInSession(os.Args[2:], os.Stderr))
	}
	if len(os.Args) == 2 && os.Args[1] == probePeerFlag {
		_, _ = io.Copy(io.Discard, os.Stdin) // until the probe ends it or lets go
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "run-stop-process" {
		os.Exit(runStopProcessCommand(os.Args[2:], os.Stderr))
	}
	if len(os.Args) > 1 && (os.Args[1] == "run-launch" || os.Args[1] == "run-execute") {
		ctx, stop := signal.NotifyContext(context.Background(), runoutput.ExecutionSignals()...)
		code := runLaunchCommand(ctx, os.Args[1], os.Args[2:], os.Stdin, os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	if len(os.Args) > 1 && (os.Args[1] == "run-capture" || os.Args[1] == "run-read" || os.Args[1] == "run-result") {
		ctx, stop := signal.NotifyContext(context.Background(), runoutput.ExecutionSignals()...)
		code := runOutputCommand(ctx, os.Args[1], os.Args[2:], os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	// Parse this mode before the sidecar flags: CLI arguments belong to the
	// admitted native executable, never to a shell or the flag parser.
	if len(os.Args) > 1 && os.Args[1] == "--managed-launch" {
		if len(os.Args) < 4 {
			fmt.Fprintln(os.Stderr, "managed launch: descriptor and CLI arguments required")
			os.Exit(126)
		}
		if err := managedlaunch.Launch(os.Args[2], os.Args[3:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(126)
		}
		return
	}
	addr := flag.String("addr", sidecar.DefaultAddr, "listen address")
	_ = flag.String("managed-launch", "", "internal static-native launch descriptor; followed by CLI arguments")
	showVersion := flag.Bool("version", false, "print version info and exit")
	healthCheck := flag.Bool("health-check", false,
		"probe a already-running sidecar's /health endpoint and exit 0 (healthy) or 1")
	healthJSON := flag.Bool("health-json", false,
		"print an already-running sidecar's /health body and exit 0, or exit 1 when it does not answer 2xx")
	fenceApply := flag.Bool("fence-apply", false,
		"install the L3 egress fence in the current network namespace and exit (needs CAP_NET_ADMIN)")
	fenceCheck := flag.Bool("fence-check", false,
		"report whether the L3 egress fence is installed in the current network namespace; exit 0 if present, 3 if absent")
	fenceAllowUIDs := flag.String("fence-allow-uids", "1002",
		"comma-separated socket owner UIDs allowed through the fence (the sidecar's)")
	fenceAllowDests := flag.String("fence-allow-dests", "",
		"comma-separated ip:port/proto endpoints any process may reach directly (the crew's own services)")

	stopSidecar := flag.Bool("stop-sidecar", false, "request shutdown of the managed sidecar and await its exit")
	flag.Parse()
	if *stopSidecar {
		if err := requestManagedStop(sidecar.DefaultRunStateDir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	// --fence-apply / --fence-check run in a short-lived helper container that
	// joins the crew container's network namespace with CAP_NET_ADMIN, so the
	// crew container itself never holds NET_ADMIN (#1368). The binary is the
	// same bind-mounted sidecar, so the helper needs nothing from the image.
	if *fenceApply || *fenceCheck {
		os.Exit(runFence(*fenceApply, *fenceAllowUIDs, *fenceAllowDests, os.Stdout, os.Stderr))
	}

	// --version is used by the Crewship container runtime as a sanity check
	// after bind-mounting the sidecar binary into BYOI containers: running
	// this flag exercises the Go runtime + libc, so a musl-vs-glibc ABI
	// mismatch surfaces as a non-zero exit instead of a mysterious IPC
	// timeout. Exit code must be 0 on success.
	if *showVersion {
		fmt.Printf("crewship-sidecar version %s (%s/%s, %s)\n",
			version, runtime.GOOS, runtime.GOARCH, runtime.Version())
		os.Exit(0)
	}

	// --health-check exists so that verifying the sidecar came up does not
	// depend on anything being installed in the agent's base image.
	//
	// The launch script used to probe with `wget`, falling back to `curl`.
	// debian:bookworm-slim — which is Crewship's own compiled-in default
	// runtime image (internal/config/config.go) and what the docs and the
	// devcontainer e2e both use — ships NEITHER. Both branches failed on
	// "command not found", the script took its else branch, and a perfectly
	// healthy sidecar was reported as "sidecar health check failed". Out of
	// the box, on the default image, no agent could answer a message.
	//
	// This binary is bind-mounted into the container by the runtime, so it
	// is present by construction — the one thing a probe can rely on. It is
	// also already the BYOI ABI canary via --version, so using it here keeps
	// that guarantee in one place.
	if *healthCheck {
		if err := probeHealth(*addr); err != nil {
			fmt.Fprintf(os.Stderr, "sidecar health check failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	// --health-json is the orchestrator's state probe (checkSidecar), run as
	// the sidecar UID. It replaces `curl || wget`, which read their config
	// from HOME and so ran with whatever the agent had planted there. It exits
	// 1, never 2, on failure: 2 is the flag package's unknown-flag exit, which
	// the probe script takes to mean an older binary and only then falls back.
	if *healthJSON {
		if err := fetchHealth(*addr, os.Stdout, healthJSONMaxBytes); err != nil {
			fmt.Fprintf(os.Stderr, "sidecar health check failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	// Ignore SIGPIPE so writes to closed stdout/stderr (after Docker exec
	// stream closes) return EPIPE errors instead of killing the process.
	// Without this, the sidecar dies as soon as the shell wrapper exits.
	signal.Ignore(syscall.SIGPIPE)

	// Route through logging.New (not a raw slog handler) so the sidecar's
	// logs get the same central ReplaceAttr treatment the server does:
	// secret redaction AND CR/LF + control-char neutralization
	// (CWE-117 / log-injection). The sidecar logs user-derived values
	// (proxy targets, memory paths, agent IDs), so an un-neutralized
	// handler here would leave those log-injection sinks open even after
	// the server side is fixed.
	logger := logging.New("debug", "json", os.Stderr)
	// Also claim the process-wide default: a handful of constructors
	// (memory executor, sidecar server, memory watcher) fall back to
	// slog.Default() when built without an explicit logger — without this
	// line those fallbacks would bypass the neutralizer barrier above.
	slog.SetDefault(logger)

	// Read configuration from stdin as JSON.
	// The orchestrator pipes credentials and memory config at startup to
	// avoid putting secrets in env vars, command args, or files on disk.
	//
	// Backwards compatible: accepts both the new object format and the
	// legacy array-of-credentials format.
	var input sidecarInput
	rawBytes, err := readStdin()
	if err != nil {
		logger.Error("failed to read stdin", "error", err)
		os.Exit(1)
	}

	// Try new object format first; fall back to legacy array only on parse error.
	// Empty credentials is valid (e.g. memory-only startup with no API keys).
	if err := json.Unmarshal(rawBytes, &input); err != nil {
		// Fall back to legacy array format
		var creds []sidecar.Credential
		if err := json.Unmarshal(rawBytes, &creds); err != nil {
			logger.Error("failed to parse stdin as credentials", "error", err)
			os.Exit(1)
		}
		input.Credentials = creds
	}

	if err := input.IPC.PrepareManagedIPC(context.Background()); err != nil {
		logger.Error("sidecar refused managed IPC identity", "error", err)
		os.Exit(1)
	}
	if input.NetworkPolicy != nil && input.NetworkPolicy.Mode == "" {
		input.NetworkPolicy.Mode = "free"
	}
	networkMode := "free"
	if input.NetworkPolicy != nil {
		networkMode = input.NetworkPolicy.Mode
	}

	logger.Info("sidecar starting",
		"addr", *addr,
		"credentials", len(input.Credentials),
		"memory_enabled", input.Memory != nil && input.Memory.Enabled,
		"ipc_enabled", input.IPC != nil,
		"crew_members", len(input.CrewMembers),
		"network_mode", networkMode,
		"mcp_servers", len(input.MCPServers),
		"mcp_gateway_v1", input.MCPGatewayV1,
	)

	srv := newServer(sidecar.ServerConfig{
		Addr:              *addr,
		Credentials:       input.Credentials,
		Memory:            input.Memory,
		IPC:               input.IPC,
		RouteAuth:         input.RouteAuth,
		CrewMembers:       input.CrewMembers,
		NetworkPolicy:     input.NetworkPolicy,
		MCPServers:        input.MCPServers,
		MCPGatewayV1:      input.MCPGatewayV1,
		ConfigFingerprint: input.ConfigFingerprint,
		GitHubBroker:      input.GitHubBroker,
		Logger:            logger,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if input.ManagedStop {
		closeControl, err := enableManagedStop(sidecar.DefaultRunStateDir, cancel)
		if err != nil {
			logger.Error("sidecar stop control", "error", err)
			os.Exit(1)
		}
		defer closeControl()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-sig:
		}
		logger.Info("sidecar shutting down")
		cancel()
	}()

	// Wait for the listener to be bound before signaling readiness.
	// This prevents the race where SIDECAR_READY is sent before Start() binds the port.
	// The write is non-fatal: stdout may already be closed if Docker exec stream ended
	// before the goroutine runs. The primary readiness mechanism is the
	// --health-check probe run by sidecarLaunchScript, not this line.
	go func() {
		<-srv.Ready()
		if _, err := os.Stdout.WriteString("SIDECAR_READY\n"); err != nil {
			logger.Warn("readiness signal not delivered (stdout closed)", "error", err)
		}
	}()

	if err := srv.Start(ctx); err != nil {
		logger.Error("sidecar error", "error", err)
		os.Exit(1)
	}
}

func readStdin() ([]byte, error) {
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		n, err := os.Stdin.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return buf, err
		}
	}
	return buf, nil
}

// probeHealth GETs http://<addr>/health and reports whether the sidecar is
// serving. Used by --health-check.
//
// Deliberately dependency-free: net/http from the standard library, compiled
// into the same static binary the runtime already bind-mounts. That is the
// whole point — the previous probe shelled out to wget/curl, which the
// default runtime image does not contain, so it could not tell "the sidecar
// is down" apart from "I have no way to ask".
//
// The address is normalised rather than trusted: --addr is a listen address
// ("127.0.0.1:9119", or ":9119" when the caller binds all interfaces), and a
// bare ":9119" is not a dialable host. An empty host means localhost here.
func probeHealth(addr string) error {
	return fetchHealth(addr, io.Discard, -1)
}

// healthJSONMaxBytes bounds the /health body --health-json prints. The
// orchestrator reads at most 16 KiB of it (mooringDocumentSidecarHealth).
const healthJSONMaxBytes = 16 << 10

// fetchHealth GETs http://<addr>/health and copies the body to out. A body
// longer than limit (when limit >= 0) is an error and nothing is written.
func fetchHealth(addr string, out io.Writer, limit int64) error {
	host := strings.TrimSpace(addr)
	if host == "" {
		host = sidecar.DefaultAddr
	}
	if strings.HasPrefix(host, ":") {
		host = "127.0.0.1" + host
	}

	// Short and fixed. The caller (sidecarLaunchScript) has already slept for
	// the sidecar to bind, and this runs on the critical path of a user's
	// first message — a long timeout here turns a dead sidecar into a stalled
	// chat rather than an error.
	client := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequest(http.MethodGet, "http://"+host+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	if limit < 0 {
		_, err = io.Copy(out, resp.Body)
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > limit {
		return fmt.Errorf("health body exceeds %d bytes", limit)
	}
	_, err = out.Write(body)
	return err
}
