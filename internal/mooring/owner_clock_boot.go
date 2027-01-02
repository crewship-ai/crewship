//go:build linux || darwin

package mooring

import (
	"math"
	"time"

	"golang.org/x/sys/unix"
)

// bootOwnerClock measures with suspendAwareClock, which each system names in
// its own file, under the identity of this boot.
type bootOwnerClock struct{ bootID string }

func newBootOwnerClock(boot string) (OwnerClock, error) {
	if !ownerIDValid(boot) {
		return nil, ErrInvalid
	}
	c := &bootOwnerClock{bootID: boot}
	if _, _, e := c.Now(); e != nil {
		return nil, e
	}
	return c, nil
}
func (c *bootOwnerClock) Now() (string, time.Duration, error) {
	var ts unix.Timespec
	if e := unix.ClockGettime(suspendAwareClock, &ts); e != nil {
		return "", 0, e
	}
	sec, nsec := int64(ts.Sec), int64(ts.Nsec)
	if sec < 0 || sec > math.MaxInt64/int64(time.Second) || nsec < 0 || nsec >= int64(time.Second) {
		return "", 0, ErrInvalid
	}
	seconds := sec * int64(time.Second)
	if nsec > math.MaxInt64-seconds {
		return "", 0, ErrInvalid
	}
	return c.bootID, time.Duration(seconds + nsec), nil
}
