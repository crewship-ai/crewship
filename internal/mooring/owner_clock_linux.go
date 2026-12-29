//go:build linux

package mooring

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const suspendAwareClock = unix.CLOCK_BOOTTIME

// NewBootOwnerClock supplies the trusted Linux boot identity and a clock which
// advances while the system is suspended. It does not read document content.
func NewBootOwnerClock() (OwnerClock, error) {
	data, e := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if e != nil {
		return nil, e
	}
	return newBootOwnerClock(strings.TrimSpace(string(data)))
}
