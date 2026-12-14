package backup

// SetCarryRegenerableCachesForTest makes CreateInstanceBackup carry the
// regenerable caches, as releases before the change did, and returns its undo.
func SetCarryRegenerableCachesForTest(carry bool) func() {
	prev := carryRegenerableCaches
	carryRegenerableCaches = carry
	return func() { carryRegenerableCaches = prev }
}
