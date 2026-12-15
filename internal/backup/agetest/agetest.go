// Package agetest holds age key helpers for tests.
package agetest

import "filippo.io/age"

// GenerateX25519Identity returns a fresh classic X25519 age identity.
//
// age 1.4 deprecates generating classic keys in favour of post-quantum
// ones, but existing installations hold classic recipients and backups, and
// the backup code must keep sealing and restoring them. Tests that exercise
// that path call this one helper, so the exception to the deprecation lives
// in one place. Tests about post-quantum keys use age.GenerateHybridIdentity.
func GenerateX25519Identity() (*age.X25519Identity, error) {
	return age.GenerateX25519Identity() //nolint:staticcheck // SA1019: classic keys stay supported; see the doc comment
}
