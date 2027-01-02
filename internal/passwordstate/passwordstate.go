// Package passwordstate says what users.hashed_password holds when it is not
// a password hash.
package passwordstate

import "strings"

// Unset is stored for a person a backup brought here. No password matches it,
// and unlike an empty column it does not read as an account nobody has claimed
// yet: a setup link for such an account goes to whoever asks for it, so an
// empty column would hand the person's name and work to them.
const Unset = "!"

// Usable reports whether stored can match a password at all.
func Usable(stored string) bool {
	return stored != "" && !strings.HasPrefix(stored, Unset)
}
