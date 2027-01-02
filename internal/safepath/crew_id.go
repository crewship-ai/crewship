package safepath

import (
	"fmt"
	"strings"
)

// sharedStorageFolders are the folders directly in the storage directory that
// belong to the server and not to one crew, in lower case. A crew's output
// folder lies beside them under the crew id. TestSharedStorageFoldersAreListed
// fails when the code starts to use one that is missing here. Names that start
// with a dot (.runtime, .memory-locks) need no entry.
var sharedStorageFolders = map[string]bool{
	"attachments":     true,
	"avatars":         true,
	"catalog-cache":   true,
	"conversations":   true,
	"crews":           true,
	"feature-cache":   true,
	"homes":           true,
	"secrets":         true,
	"shared":          true,
	"workspace":       true,
	"workspace-logos": true,
	"workspaces":      true,
}

// ValidateCrewID accepts an id that names a folder of its own in the storage
// directory: one safe path component that is neither hidden nor the name of a
// shared folder. Case does not matter, because it does not on every disk.
func ValidateCrewID(id string) (string, error) {
	if _, err := ValidateComponent(id); err != nil {
		return "", err
	}
	if strings.HasPrefix(id, ".") || sharedStorageFolders[strings.ToLower(id)] {
		return "", fmt.Errorf("%w: %q is a reserved storage folder", ErrUnsafe, id)
	}
	return id, nil
}
