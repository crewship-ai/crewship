//go:build !linux && !darwin

package mooring

// NewBootOwnerClock fails closed where no suspend-aware native clock is provided.
func NewBootOwnerClock() (OwnerClock, error) {
	return nil, ErrOwnerClockUnsupported
}
