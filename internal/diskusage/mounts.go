package diskusage

import (
	"path/filepath"
	"strings"
)

// CoveringMount returns the mount point in a /proc/<pid>/mountinfo listing
// whose filesystem holds path: the longest mount point that is path or one of
// its parents. It reads only the mount table, so it answers for a directory
// this process may not enter. "" when path is not absolute or nothing covers it.
func CoveringMount(mountinfo, path string) string {
	mount, _ := MountDevice(mountinfo, path)
	return mount
}

// MountDevice also returns the major:minor identity of the covering mount.
// A stacked mount with conflicting devices is ambiguous across namespaces.
func MountDevice(mountinfo, path string) (string, string) {
	device := ""
	if !filepath.IsAbs(path) {
		return "", ""
	}
	path = filepath.Clean(path)
	best := ""
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mount := unescapeMountPath(fields[4])
		if !filepath.IsAbs(mount) {
			continue
		}
		if mount != "/" && path != mount && !strings.HasPrefix(path, mount+"/") {
			continue
		}
		if len(mount) > len(best) {
			best, device = mount, fields[2]
		} else if mount == best && device != fields[2] {
			device = ""
		}
	}
	return best, device
}

// unescapeMountPath decodes the octal escapes mountinfo uses for space, tab,
// newline and backslash.
func unescapeMountPath(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctal(s[i+1]) && isOctal(s[i+2]) && isOctal(s[i+3]) {
			b.WriteByte((s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }
