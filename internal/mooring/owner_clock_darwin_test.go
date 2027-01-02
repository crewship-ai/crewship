//go:build darwin

package mooring

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func darwinClock(t *testing.T, id int32) time.Duration {
	t.Helper()
	var ts unix.Timespec
	if e := unix.ClockGettime(id, &ts); e != nil {
		t.Fatal(e)
	}
	return time.Duration(ts.Nano())
}

// The clock is the one that counts sleep: never behind the one that does not,
// and ahead of it by what this Mac has slept since it started. The identity is
// the kernel's, the same for every process of this boot.
func TestDarwinOwnerClockCountsSleepUnderTheKernelsBootIdentity(t *testing.T) {
	if suspendAwareClock != unix.CLOCK_MONOTONIC_RAW {
		t.Fatalf("clock %d: only CLOCK_MONOTONIC_RAW is mach_continuous_time", suspendAwareClock)
	}
	clock, e := NewBootOwnerClock()
	if e != nil {
		t.Fatal(e)
	}
	awake := darwinClock(t, unix.CLOCK_UPTIME_RAW)
	boot, now, e := clock.Now()
	if e != nil || now < awake {
		t.Fatalf("%v since boot, %v awake: %v", now, awake, e)
	}
	t.Logf("since boot %v, asleep %v", now, now-awake)
	out, e := exec.Command("/usr/sbin/sysctl", "-n", "kern.bootsessionuuid").Output()
	if e != nil || strings.TrimSpace(string(out)) != boot || len(boot) != 36 {
		t.Fatalf("boot identity %q, another process reads %q: %v", boot, out, e)
	}
	time.Sleep(20 * time.Millisecond)
	if _, later, e := clock.Now(); e != nil || later-now < 20*time.Millisecond || later-now > 10*time.Second {
		t.Fatalf("20 ms measured as %v: %v", later-now, e)
	}
}
