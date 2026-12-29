//go:build darwin

package mooring

import "golang.org/x/sys/unix"

// suspendAwareClock is mach_continuous_time: it counts from boot, goes on while
// the Mac sleeps and is not moved by setting the time (clock_gettime(3); Libc
// gen/clock_gettime.c). The other two do not fit. CLOCK_MONOTONIC is, on
// Darwin, the wall clock minus the boot time, so a change of the time moves
// it. CLOCK_UPTIME_RAW stands still during sleep.
const suspendAwareClock = unix.CLOCK_MONOTONIC_RAW

// NewBootOwnerClock supplies the identity macOS gives to each boot and a clock
// which advances while the Mac sleeps. The kernel makes kern.bootsessionuuid
// once, when it starts (xnu IOPMrootDomain::initializeBootSessionUUID); sleep
// and wake keep it. It does not read document content.
func NewBootOwnerClock() (OwnerClock, error) {
	boot, e := unix.Sysctl("kern.bootsessionuuid")
	if e != nil {
		return nil, e
	}
	return newBootOwnerClock(boot)
}
