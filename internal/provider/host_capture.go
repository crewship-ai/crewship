package provider

// HostCapture is how a container's agent output can be kept on the host.
type HostCapture struct {
	Qualified bool
	// StartSession: the runtime leaves an exec in a session of somebody else
	// (crun before 1.20), so the agent must start through StartInSessionFlag.
	StartSession bool
}

// SidecarPath is where every crew container has the sidecar.
const SidecarPath = "/usr/local/bin/crewship-sidecar"

// StartInSessionFlag makes the sidecar become the command that follows, in a
// session of its own. It is a flag so that an older sidecar refuses it.
const StartInSessionFlag = "--start-in-session-v1"

// What the capture probe says of the session it was started in.
const (
	CaptureLeadsSession  = "leads-session"
	CaptureStartsSession = "starts-session"
)
