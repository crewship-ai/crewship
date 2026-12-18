package devcontainer

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// allowedMountSources is the allowlist of host paths that features are
// permitted to bind-mount into the runtime container. Restrictive by
// default — add entries only when a community feature genuinely needs them.
//
// SECURITY: the Docker socket (/var/run/docker.sock, /var/run/docker-host.sock)
// and the daemon storage dir (/var/lib/docker/) are deliberately NOT listed.
// Granting any of them to a non-privileged crew is a container-escape primitive:
// a process that can talk to the socket can launch a privileged container, mount
// the host root, and take over the box; the storage dir exposes every other
// tenant's image layers and volumes. Crewship has no operator "privileged crew"
// concept, so these are rejected outright. If one is ever introduced, gate these
// behind it explicitly rather than re-adding them to the default allowlist.
// SECURITY: /tmp is deliberately NOT listed. docker_container.go turns any
// non-volume allowed source into a mount.TypeBind, so {"source":"/tmp",
// "target":"/tmp"} bind-mounts the DAEMON's host /tmp into the container —
// cross-tenant/host exposure — while buying nothing, since the runtime
// container already has its own /tmp tmpfs. A feature that genuinely wants
// scratch space gets it from that tmpfs, not from a host bind.
var allowedMountSources = map[string]bool{
	"/dev/fuse": true, // FUSE-based features
}

// volumeNameRE matches a valid Docker named volume: it must start with an
// alphanumeric character and may then contain alphanumerics, '_', '.' or '-'.
// This deliberately rejects path-like sources ("../../etc", "./secrets",
// "~root/.ssh", "C:\\Windows") that the old "no leading slash" heuristic let
// through as bogus "volume names".
var volumeNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// maxVolumeNameLen bounds named-volume sources to Docker's documented limit.
const maxVolumeNameLen = 255

// ReservedVolumePrefix starts the name of every volume Crewship itself creates
// (crew home and tools, service data). A devcontainer config must not name one:
// the volumes belong to a specific crew and are attached by the runtime, never
// by configuration. A custom container prefix is enforced again by the provider.
const ReservedVolumePrefix = "crewship-"

// IsReservedVolumeName reports whether a named-volume source falls in the
// namespace Crewship manages, for the default prefix or the given one.
func IsReservedVolumeName(source, prefix string) bool {
	lower := strings.ToLower(source)
	if strings.HasPrefix(lower, ReservedVolumePrefix) {
		return true
	}
	return prefix != "" && strings.HasPrefix(lower, strings.ToLower(prefix)+"-")
}

// CrewVolumeToken is the devcontainer variable a named-volume mount source
// must end with. The runtime expands it to devcontainerIDFor(crewID), so the
// Docker volume a crew mounts always carries its own crew's identifier and
// can never be another crew's volume, another workspace's volume, or a volume
// some other software (a Compose project's database, for instance) owns.
const CrewVolumeToken = "${devcontainerId}"

// devcontainerIDLen is the length of the expanded CrewVolumeToken.
const devcontainerIDLen = 16

// IsAllowedMountSource reports whether a mount source, as written in a
// devcontainer config, is acceptable: an allowlisted host path, or a crew
// volume "<name>${devcontainerId}". A bare volume name ("data") is refused:
// Docker would attach whichever volume of that name exists on the host.
func IsAllowedMountSource(source string) bool {
	if source == "" {
		return false
	}
	// Exact-match allowlist of safe host paths.
	if allowedMountSources[source] {
		return true
	}
	// Anything else that looks like a host path (leading "/") is rejected.
	if source[0] == '/' {
		return false
	}
	name, ok := strings.CutSuffix(source, CrewVolumeToken)
	if !ok {
		return false
	}
	return isCrewVolumeName(name + strings.Repeat("0", devcontainerIDLen))
}

// IsCrewVolumeName reports whether an expanded named-volume source belongs to
// crewID: it must end with that crew's devcontainer id and be a valid volume
// name outside Crewship's managed namespace.
func IsCrewVolumeName(source, crewID string) bool {
	if crewID == "" || !strings.HasSuffix(source, devcontainerIDFor(crewID)) {
		return false
	}
	return isCrewVolumeName(source)
}

// LooksLikeCrewVolumeName reports whether an expanded named-volume source has
// the shape of some crew's volume ("<name>-" plus a 16-hex devcontainer id),
// without saying which crew. Used to name the owner in error messages only.
func LooksLikeCrewVolumeName(source string) bool {
	i := len(source) - devcontainerIDLen
	if i < 2 || source[i-1] != '-' || !isCrewVolumeName(source) {
		return false
	}
	for _, c := range source[i:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// IsAnonymousVolumeName reports the engine-generated name of an anonymous
// volume: 64 lowercase hex characters. No crew volume has that shape.
func IsAnonymousVolumeName(name string) bool {
	if len(name) != 64 {
		return false
	}
	for _, c := range name {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isCrewVolumeName(source string) bool {
	// Non-path sources are only accepted if they are syntactically valid
	// Docker named volumes — strict charset, bounded length. This blocks
	// relative-traversal, drive-letter, and home-relative forms that are not
	// real volume names.
	if len(source) > maxVolumeNameLen || IsReservedVolumeName(source, "") || IsAnonymousVolumeName(strings.ToLower(source)) {
		return false
	}
	return volumeNameRE.MatchString(source)
}

// protectedMountTargets are container paths a configured mount may not cover,
// shadow or sit inside: the runtime's own mounts (workspace, output, crew
// data, home, tools, the in-memory secrets directory), the image's system
// directories, the kernel filesystems, and the container's /tmp tmpfs.
//
// containerTmpDir is the container's own /tmp, not a host path. It is joined
// rather than written as one literal because scripts/host-paths, the ratchet
// on host filesystem roots, matches literals by prefix and cannot tell the
// two sides apart.
var containerTmpDir = path.Join("/", "tmp")

var protectedMountTargets = []string{
	containerTmpDir,
	"/bin", "/boot", "/crew", "/dev", "/etc", "/home/agent", "/lib", "/lib32",
	"/lib64", "/libx32", "/opt/crew-tools", "/opt/crewship", "/opt/mise",
	"/output", "/proc", "/root", "/run", "/sbin", "/secrets", "/sys", "/usr",
	"/var/run", "/workspace",
}

// ValidateMountTarget checks where a configured mount lands in the container.
// The target must be a clean absolute path that neither equals nor lies under
// nor contains a protected path. An allowlisted host device keeps its own
// path (source "/dev/fuse" at target "/dev/fuse").
func ValidateMountTarget(source, target string) error {
	if allowedMountSources[source] && target == source {
		return nil
	}
	if target == "" || target[0] != '/' || path.Clean(target) != target || target == "/" {
		return fmt.Errorf("%w: %q (use a clean absolute path such as /mnt/data)", ErrMountTargetNotAllowed, target)
	}
	for _, protected := range protectedMountTargets {
		if target == protected || strings.HasPrefix(target, protected+"/") || strings.HasPrefix(protected, target+"/") {
			return fmt.Errorf("%w: %q overlaps %s, which the runtime manages", ErrMountTargetNotAllowed, target, protected)
		}
	}
	return nil
}

// MountTypeFor is the mount type a source implies: a path is a bind, anything
// else a named volume. The runtime uses it instead of the declared type.
func MountTypeFor(source string) string {
	if strings.HasPrefix(source, "/") {
		return "bind"
	}
	return "volume"
}

// ValidateMount checks one mount as written in a devcontainer config, before
// variable expansion. Called at save time.
func ValidateMount(m FeatureMount) error {
	if !IsAllowedMountSource(m.Source) {
		return fmt.Errorf("%w: %q (use /dev/fuse, or a crew volume named like \"data-%s\")", ErrMountNotAllowed, m.Source, CrewVolumeToken)
	}
	if t := strings.ToLower(m.Type); t != "" && t != MountTypeFor(m.Source) {
		return fmt.Errorf("%w: %q is a %s source but the mount says type %q; leave type out or set it to %q", ErrMountNotAllowed, m.Source, MountTypeFor(m.Source), m.Type, MountTypeFor(m.Source))
	}
	return ValidateMountTarget(m.Source, m.Target)
}

// ValidateRuntimeMount checks one mount after variable expansion, when the
// crew container is created. It repeats the save-time rules against the crew
// that is starting, so a config stored before these rules existed, or one
// that reached the database another way, fails instead of attaching a volume
// the crew does not own.
func ValidateRuntimeMount(source, target, crewID string) error {
	if !allowedMountSources[source] && !IsCrewVolumeName(source, crewID) {
		return fmt.Errorf("%w: %s", ErrMountNotAllowed, LegacyVolumeRepair(source, crewID))
	}
	return ValidateMountTarget(source, target)
}

// LegacyVolumeRepair explains how to fix a mount whose source is not the
// crew's own volume, typically a config saved before the rule: which source
// to write instead, which Docker volume that becomes, and that the old volume
// and its data stay where they are.
func LegacyVolumeRepair(source, crewID string) string {
	if strings.HasPrefix(source, "/") || !volumeNameRE.MatchString(source) || crewID == "" {
		return fmt.Sprintf("%q is not this crew's volume; a named volume must be written as \"<name>-%s\" in the crew's devcontainer config, which keeps it private to the crew", source, CrewVolumeToken)
	}
	template := source + "-" + CrewVolumeToken
	return fmt.Sprintf("%q is not this crew's volume. Named volumes are now private to each crew: change the mount source to \"%s\" in the crew's devcontainer config "+
		"(the crew's volume will be %q). The volume %q is left as it is and nothing is deleted. To keep its data, have an administrator copy it into %q "+
		"before the next start (\"Moving data from an older volume mount\" in the devcontainer guide)",
		source, template, ExpandVars(template, crewID), source, ExpandVars(template, crewID))
}
