package docker

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"strings"
)

// DeniedSocket returns the path of a local Docker-compatible socket that is
// there but that this user may not open, or "". Detect reports such a host like
// one without a runtime; the remedy is access to the socket, not starting or
// installing anything. Ask only after Detect found no live runtime.
func DeniedSocket(ctx context.Context) string {
	return deniedSocketIn(os.Getenv("DOCKER_HOST"), candidateSockets(), pathExists, func(path string) error {
		dialCtx, cancel := context.WithTimeout(ctx, socketPingTimeout)
		defer cancel()
		conn, err := (&net.Dialer{}).DialContext(dialCtx, "unix", path)
		if err != nil {
			return err
		}
		return conn.Close()
	})
}

func deniedSocketIn(dockerHost string, candidates []socketCandidate, exists func(path string) bool, dial func(path string) error) string {
	if dockerHost != "" {
		// The server uses this endpoint and no other.
		candidates = []socketCandidate{{host: dockerHost}}
	}
	for _, c := range candidates {
		path, local := strings.CutPrefix(c.host, "unix://")
		// A folder this user may not read refuses the dial the same way, whether
		// or not a socket is in it. Like Detect, count only a socket that is seen.
		if local && exists(path) && errors.Is(dial(path), fs.ErrPermission) {
			return path
		}
	}
	return ""
}
