// Package blobhold keeps unreferenced attachment files on disk while a restore
// is landing.
//
// A restore writes files into the content-addressed attachment tree before it
// commits the rows that name them, and it relies on files that are already
// there. Until the commit no other connection sees those rows, so every one of
// these files looks unreferenced. A restore takes a Hold for that time, and
// code that removes unreferenced files asks BeginRemoval first.
//
// The hold lives in memory. That covers every writer: a restore runs in the
// server process, the server is the only process that may write the database
// (internal/writerlease), and `crewship recover` works on a private copy that
// no server has open. A crash ends the hold together with the restore.
package blobhold

import "sync"

var (
	mu    sync.RWMutex
	holds int
)

// Hold stops removals until release is called. It waits for a removal already
// under way, so take it before opening a write transaction. Holds may overlap;
// extra releases do nothing.
func Hold() (release func()) {
	mu.Lock()
	holds++
	mu.Unlock()
	return sync.OnceFunc(func() {
		mu.Lock()
		holds--
		mu.Unlock()
	})
}

// BeginRemoval admits one check-and-remove of an unreferenced file. ok is
// false while a Hold is taken: leave the file, the hourly collector returns to
// it. Otherwise call done after the removal. The reference check belongs
// between the two, or a restore could start relying on the file in the gap.
func BeginRemoval() (done func(), ok bool) {
	mu.RLock()
	if holds > 0 {
		mu.RUnlock()
		return nil, false
	}
	return mu.RUnlock, true
}
