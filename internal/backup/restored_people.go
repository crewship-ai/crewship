package backup

import (
	"time"

	"github.com/crewship-ai/crewship/internal/passwordstate"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

const (
	restoredPersonReason          = "Restored from a backup. Check who this is before you reactivate the account."
	restoredSuspendedPersonReason = restoredPersonReason + " It was suspended where the backup was made."
)

// restoredPerson is the account a restore creates for a person this server
// does not have yet. The rows of a bundle name people as authors and members;
// that is no proof that whoever holds the address may sign in here. So only
// who they are is taken from the bundle, whatever else an older one carries,
// and the account starts suspended with no password. An instance administrator
// reactivates it, and the person then chooses a password through the link sent
// to their own address.
//
// A person already on this server keeps their own row: INSERT OR IGNORE does
// not touch it.
func restoredPerson(row map[string]any, now time.Time) map[string]any {
	out := make(map[string]any, len(exportColumns["users"])+2)
	for _, column := range exportColumns["users"] {
		if value, ok := row[column]; ok {
			out[column] = value
		}
	}
	out["suspended_reason"] = restoredPersonReason
	if at, ok := row["suspended_at"].(string); ok && at != "" {
		out["suspended_reason"] = restoredSuspendedPersonReason
	} else {
		out["suspended_at"] = tsformat.Format(now)
	}
	out["hashed_password"] = passwordstate.Unset
	return out
}
