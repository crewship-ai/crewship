package devcontainer

import (
	"fmt"
	"sync/atomic"
)

// PrivilegedCrewsEnv is the server setting that allows privileged crews at
// all. A privileged crew container can reach the host's devices, so on a
// rootful runtime it can become root on the host and read every workspace's
// data. The workspace flag alone is therefore not enough: the operator of the
// server has to allow it too.
const PrivilegedCrewsEnv = "CREWSHIP_ALLOW_PRIVILEGED_CREWS"

var privilegedCrewsAllowed atomic.Bool

// SetPrivilegedCrewsAllowed records the server setting. The server calls it
// once at startup; the default is false.
func SetPrivilegedCrewsAllowed(allowed bool) { privilegedCrewsAllowed.Store(allowed) }

// PrivilegedCrewsAllowed reports the server setting.
func PrivilegedCrewsAllowed() bool { return privilegedCrewsAllowed.Load() }

// ErrPrivilegedCrewsDisabled is returned when a crew asks for privileged mode
// on a server that does not allow privileged crews. It wraps
// ErrPrivilegedNotAllowed so callers that map that error keep working.
var ErrPrivilegedCrewsDisabled = fmt.Errorf("%w: this server does not allow privileged crews (set %s=true on the server to allow them)", ErrPrivilegedNotAllowed, PrivilegedCrewsEnv)

// CheckPrivilegedStart decides whether a crew container may start privileged.
// It runs when the container is created or reused, so a crew saved while
// privileged mode was allowed cannot keep starting privileged after the
// server setting or the workspace flag is turned off.
func CheckPrivilegedStart(privileged, workspaceAllows bool) error {
	if !privileged {
		return nil
	}
	if !PrivilegedCrewsAllowed() {
		return fmt.Errorf("crew requests privileged mode, but %w. Remove \"privileged\": true from the crew's configuration, or allow it on the server and the workspace", ErrPrivilegedCrewsDisabled)
	}
	if !workspaceAllows {
		return fmt.Errorf("crew requests privileged mode, but %w. Remove \"privileged\": true from the crew's configuration, or ask an instance administrator to allow it for this workspace", ErrPrivilegedNotAllowed)
	}
	return nil
}
