//go:build !clionly

package main

import (
	"errors"
	"io/fs"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
)

// doctorServerElsewhere reports whether this CLI talks to a server that keeps
// its files somewhere else: the configured server answers, yet this machine
// has no Crewship database. That is the CLI on a Docker Compose host, on a
// laptop pointed at a remote server, or anywhere but the server itself. The
// checks that read the server's own files would then describe this machine,
// not the server, and warn about a database "never initialised" next to a
// server that is running.
//
// reachable is the result of checkServerReachable. A server that does not
// answer is never "elsewhere": then the local rows are the only evidence, and
// "run crewship start" may be the right advice.
func doctorServerElsewhere(reachable checkResult) bool {
	if reachable.status != "PASS" {
		return false
	}
	target, err := resolveLocalDBTarget()
	if err != nil || target.Path == "" {
		return false
	}
	_, err = os.Stat(target.Path)
	return errors.Is(err, fs.ErrNotExist)
}

// serverFileChecks are the rows that read files only the server's machine has.
var serverFileChecks = map[string]bool{
	"data directory":       true,
	"data dir writable":    true,
	"db migration version": true,
	"sidecar binary":       true,
	"NEXTAUTH_SECRET":      true,
	"data dir perms":       true,
	"telemetry status":     true,
	"disk space (data)":    true,
}

// localRuntimeChecks probe the container runtime of this machine.
var localRuntimeChecks = map[string]bool{
	"container runtime":      true,
	"container runtime gaps": true,
}

// serverElsewhereHint says where the server's own rows can be checked.
const serverElsewhereHint = "run crewship doctor where the server keeps its data (Docker Compose: docker compose exec crewship crewship doctor; deb/rpm: sudo -u crewship CREWSHIP_DATA_DIR=/var/lib/crewship crewship doctor)"

// applyServerPlacement turns the warnings of server-file rows into INFO when
// the server runs elsewhere, and says where to check them instead. A PASS
// stays: it is true of this machine. It reports whether the server runs
// elsewhere.
func applyServerPlacement(results []checkResult) ([]checkResult, bool) {
	var reach checkResult
	found := false
	for _, r := range results {
		if r.name == "server reachable" {
			reach, found = r, true
			break
		}
	}
	if !found || !doctorServerElsewhere(reach) {
		return results, false
	}
	host := strings.TrimPrefix(strings.TrimSuffix(reach.detail, " ok"), "TCP ")
	for i, r := range results {
		if r.status == "PASS" {
			continue
		}
		// A runtime missing here says nothing about a server on another
		// machine. On this machine's loopback it may be the server's own
		// (a deb/rpm service keeps its data where this CLI does not look),
		// so the fault stays visible.
		if localRuntimeChecks[r.name] && !serverOnLoopback() {
			results[i] = checkResult{
				name:   r.name,
				status: "INFO",
				detail: "no usable container runtime on this machine; the server's runtime is checked where it runs (" + r.detail + ")",
				hint:   serverElsewhereHint,
			}
			continue
		}
		if serverFileChecks[r.name] {
			results[i] = checkResult{
				name:   r.name,
				status: "INFO",
				detail: "checked where the server keeps its data: this CLI sees no Crewship database, and the server answers at " + host,
				hint:   serverElsewhereHint,
			}
		}
	}
	return results, true
}

// dockerHostUnreachable explains a DOCKER_HOST that did not answer. The
// Compose file points the server at the docker-socket-proxy service, so a
// name with "proxy" in it gets the command that shows whether it runs.
func dockerHostUnreachable(host string, err error) checkResult {
	shown := redactDockerHost(host)
	detail := "Docker API at " + shown + " did not answer"
	if err != nil {
		// The client repeats the address twice; keep only the cause.
		msg := err.Error()
		msg = strings.Replace(msg, "docker ping (DOCKER_HOST="+host+"): ", "", 1)
		msg = strings.Replace(msg, "failed to connect to the docker API at "+host+": ", "", 1)
		// Whatever else still names the address must not carry its user
		// information (tcp://user:password@…, ssh://user@…).
		msg = strings.ReplaceAll(msg, host, shown)
		detail += ": " + msg
	}
	hint := "check that the Docker daemon behind DOCKER_HOST runs and that the address is right"
	if strings.Contains(strings.ToLower(host), "proxy") {
		hint = "the server reaches Docker through the socket proxy; on the Docker host check it runs: docker compose ps docker-socket-proxy (start it: docker compose up -d docker-socket-proxy)"
	}
	return checkResult{name: "container runtime", status: "FAIL", detail: detail, hint: hint}
}

// networkDockerHost reports whether DOCKER_HOST names a daemon reached over
// the network (tcp, ssh, http) rather than a local socket or pipe.
func networkDockerHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	for _, p := range []string{"tcp://", "ssh://", "http://", "https://"} {
		if strings.HasPrefix(h, p) {
			return true
		}
	}
	return false
}

// serverOnLoopback reports whether the server this CLI uses listens on this
// machine.
func serverOnLoopback() bool {
	u, err := url.Parse(cli.EffectiveServer(flagServer, flagProfile, cliCfg))
	if err != nil {
		return false
	}
	h := u.Hostname()
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// redactDockerHost drops user information from a DOCKER_HOST before it is
// printed: a password in tcp://user:password@host must not land in a report
// someone pastes into an issue. An address that does not parse is not shown.
func redactDockerHost(host string) string {
	u, err := url.Parse(host)
	if err != nil {
		return "DOCKER_HOST"
	}
	u.User = nil
	return u.String()
}
