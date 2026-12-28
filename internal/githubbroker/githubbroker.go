// Package githubbroker names what the crew sidecar's GitHub broker and the
// agents that use it have to agree on. The broker itself is in the sidecar.
package githubbroker

import "github.com/crewship-ai/crewship/internal/config"

// Provider marks a GitHub token in the sidecar's credentials.
const Provider = "GITHUB"

const (
	// Dir holds what gh and git need to find the broker: a
	// socket and a certificate. Neither is a secret and neither grants anything.
	// It is inside the crew container, never on the host.
	Dir = config.ContainerTempMount + "/crewship-github"
	// Socket is where gh sends its requests.
	Socket = "gh.sock"
	// CA is the certificate git trusts for github.com alone.
	CA = "github-ca.pem"
	// GHConfig is the gh configuration that names the socket.
	GHConfig = "gh"
	// GitAddr is the proxy git uses for https://github.com/.
	GitAddr = "127.0.0.1:9122"
)

// AgentSettings is what an agent's gh and git need to use the broker:
// gh's configuration folder, and git's settings. tokenVar names the variable
// with the placeholder.
func AgentSettings(tokenVar string) (ghConfigDir string, gitConfig [][2]string) {
	return Dir + "/" + GHConfig, [][2]string{
		{"http.https://github.com/.proxy", "http://" + GitAddr},
		{"http.https://github.com/.sslCAInfo", Dir + "/" + CA},
		// The empty value drops helpers set elsewhere, which could answer first.
		{"credential.https://github.com.helper", ""},
		{"credential.https://github.com.helper", `!f() { test "$1" = get && printf 'username=x-access-token\npassword=%s\n' "$` + tokenVar + `"; }; f`},
	}
}
