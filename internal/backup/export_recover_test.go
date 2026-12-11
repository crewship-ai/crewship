package backup

// SetAfterRecoveryHeldForTest installs the seam and returns its undo.
func SetAfterRecoveryHeldForTest(f func() error) func() {
	prev := afterRecoveryHeld
	afterRecoveryHeld = f
	return func() { afterRecoveryHeld = prev }
}
