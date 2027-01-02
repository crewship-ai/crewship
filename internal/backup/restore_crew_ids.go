package backup

import (
	"fmt"
	"regexp"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// crewIDShape is what a crew id may look like in a bundle. A crew id names
// folders in the storage directory (<id>, crews/<id>, workspaces/<id>), a
// container and its volumes, so it is one plain word. Every id Crewship
// generates has this shape.
var crewIDShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// checkPayloadCrewIDs requires every crew in the payload to carry an id that
// names a folder of its own. A restore keeps the ids of the bundle, so this is
// where they are checked. It runs on the ids as the bundle carries them, also
// for a fork, and before anything is written.
func checkPayloadCrewIDs(dump *DBDump) error {
	if dump == nil {
		return nil
	}
	for _, row := range dump.Tables["crews"] {
		id := rowString(row, "id")
		if _, err := safepath.ValidateCrewID(id); err != nil || !crewIDShape.MatchString(id) {
			return fmt.Errorf("%w: the crew id %q cannot be used. Nothing was restored. Restore an unmodified copy of the bundle", ErrInvalidManifest, id)
		}
	}
	return nil
}
