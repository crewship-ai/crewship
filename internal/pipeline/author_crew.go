package pipeline

import (
	"context"
	"errors"
	"time"
)

// checkAuthorCrew refuses to start a routine whose author crew belongs to
// another workspace. Every run passes it: started, called by another routine,
// resumed or fired by a trigger. A save refuses such a routine too; this one
// also covers rows that were stored or restored without that check.
func (e *Executor) checkAuthorCrew(ctx context.Context, in RunInput) error {
	if e.store == nil || e.store.db == nil {
		return nil // no database, so no crew to read either
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return authorCrewInWorkspace(ctx, e.store.db, in.WorkspaceID, in.AuthorCrewID)
}

// checkAuthorCrewOfRun is checkAuthorCrew at the start of a whole run. A run
// cancelled before the check could answer goes on to its body, which starts no
// step under a cancelled context and records the run as cancelled instead of
// failed.
func (e *Executor) checkAuthorCrewOfRun(ctx context.Context, in RunInput) error {
	err := e.checkAuthorCrew(ctx, in)
	if err != nil && !errors.Is(err, ErrAuthorCrewUnknown) && errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	return err
}
