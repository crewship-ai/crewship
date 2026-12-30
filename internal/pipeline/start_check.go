package pipeline

import (
	"context"
	"errors"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// StartCheckFailed means that nobody could tell whether a routine may start:
// its approval or its crew's integrations could not be read. It is no answer
// about the routine, so nothing starts and the routine is not to blame.
type StartCheckFailed struct {
	// Temporary is set when the database was busy or did not answer in time. The
	// same start may then be tried again. Anything else needs a repair.
	Temporary bool
	err       error
}

func (f *StartCheckFailed) Error() string {
	return "could not check whether the routine may start: " + f.err.Error()
}

func (f *StartCheckFailed) Unwrap() error { return f.err }

// NewStartCheckFailed wraps an error of a check, unless the caller gave up.
func NewStartCheckFailed(err error) error {
	var known *StartCheckFailed
	if err == nil || errors.Is(err, context.Canceled) || errors.As(err, &known) {
		return err
	}
	temporary := errors.Is(err, context.DeadlineExceeded)
	var db *sqlite.Error
	if errors.As(err, &db) {
		code := db.Code() & 0xff
		temporary = temporary || code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
	}
	return &StartCheckFailed{Temporary: temporary, err: err}
}

// insideRun is err for a routine called by a step. The run has started by then,
// so the error is that step's failure and no longer a start to try again.
func insideRun(err error) error {
	var unchecked *StartCheckFailed
	if errors.As(err, &unchecked) {
		return errors.New(err.Error())
	}
	return err
}

// isVersionAnswer says whether err of a version check is an answer.
func isVersionAnswer(err error) bool {
	for _, answer := range []error{ErrVersionNotApproved, ErrVersionUnreadable, ErrPinnedVersionNotFound, ErrRoutineNotActive, ErrRoutineChanged} {
		if errors.Is(err, answer) {
			return true
		}
	}
	return false
}
