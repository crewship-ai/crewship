package memory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Line edits on a peer card, for what a person tells an agent to remember
// about them ("About you" in Chat v5's Remember from this chat).
//
// A peer card is markdown the agent reads at the start of a chat its subject
// opened (orchestrator buildPeerCardBlock). A person's own lines are "- "
// bullets appended to it; Undo takes exactly those bullets back out. Both
// helpers are pure so the caller can hold the card's lock, read, edit and
// write in one place, on the host or through the crew container.

// peerEntryKey is the comparison form of one bullet: its text without the
// marker, whitespace collapsed.
func peerEntryKey(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	for _, marker := range []string{"- ", "* "} {
		if strings.HasPrefix(trimmed, marker) {
			return strings.Join(strings.Fields(trimmed[len(marker):]), " "), true
		}
	}
	return "", false
}

// AddPeerEntries appends each entry as a "- " bullet unless the card already
// holds that exact bullet. added[i] reports whether entries[i] was appended,
// so an Undo removes only the lines this call wrote and never one that was
// there before.
func AddPeerEntries(content string, entries []string) (string, []bool) {
	have := map[string]bool{}
	for _, line := range strings.Split(content, "\n") {
		if key, ok := peerEntryKey(line); ok {
			have[key] = true
		}
	}
	added := make([]bool, len(entries))
	var b strings.Builder
	b.WriteString(content)
	if content != "" && !strings.HasSuffix(content, "\n") {
		b.WriteString("\n")
	}
	for i, entry := range entries {
		key := strings.Join(strings.Fields(entry), " ")
		if key == "" || have[key] {
			continue
		}
		have[key] = true
		added[i] = true
		b.WriteString("- " + key + "\n")
	}
	return b.String(), added
}

// RemovePeerEntries removes, for each entry, the newest "- " bullet with that
// text. It returns the edited card and how many bullets it removed; an entry
// no longer on the card is skipped.
func RemovePeerEntries(content string, entries []string) (string, int) {
	lines := strings.Split(content, "\n")
	removed := 0
	for _, entry := range entries {
		key := strings.Join(strings.Fields(entry), " ")
		for i := len(lines) - 1; i >= 0; i-- {
			if got, ok := peerEntryKey(lines[i]); ok && got == key {
				lines = append(lines[:i], lines[i+1:]...)
				removed++
				break
			}
		}
	}
	return strings.Join(lines, "\n"), removed
}

// EditPeerCard reads the (user, workspace) card, applies edit and writes the
// result, all under the card's lock, and returns the written content. An
// edit that leaves only whitespace removes the card file (its lock sentinel
// stays, as with any card that existed). The cap is enforced; consent is the
// caller's check, as for WritePeerCard.
func EditPeerCard(ctx context.Context, p PeerPaths, userID, workspaceID string, edit func(current string) (string, error)) (string, error) {
	slug := UserSlug(userID, workspaceID)
	if slug == "" {
		return "", errors.New("peers: user_id and workspace_id required")
	}
	path := p.CardPath(slug)
	if err := MkdirAllShared(filepath.Dir(path)); err != nil {
		return "", fmt.Errorf("peers: mkdir: %w", err)
	}
	lk := NewFileLock(path + lockSuffix)
	if err := lk.LockContext(ctx); err != nil {
		return "", fmt.Errorf("peers: lock: %w", err)
	}
	defer func() { _ = lk.Unlock() }()
	current, err := loadPeerFile(path)
	if err != nil {
		return "", fmt.Errorf("peers: read: %w", err)
	}
	next, err := edit(current)
	if err != nil {
		return "", err
	}
	if len(next) > PeerCapBytes {
		return "", fmt.Errorf("%w: %d bytes exceeds cap %d", ErrPeerCardFull, len(next), PeerCapBytes)
	}
	if next == current {
		return next, nil
	}
	if strings.TrimSpace(next) == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("peers: remove: %w", err)
		}
		return "", nil
	}
	if err := writeMemoryFileNoFollow(path, []byte(next), 0o644); err != nil {
		return "", fmt.Errorf("peers: write: %w", err)
	}
	return next, nil
}

// ErrPeerCardFull is an edit that would grow a card past PeerCapBytes.
var ErrPeerCardFull = errors.New("peers: card is full")

// ReadPeerCardForEdit reads through the storage root when a container must
// publish the edited card. A card with no file yet has empty content.
func ReadPeerCardForEdit(storageRoot, path string) (string, error) {
	file, err := openRootedMutationFile(storageRoot, path, false)
	if err != nil {
		return "", err
	}
	defer file.close()
	content, err := file.read()
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(content), err
}

// LockPeerCardEdit serializes chat edits through their file and index updates,
// including when the file is written through a rootless crew container.
func LockPeerCardEdit(ctx context.Context, storageRoot, path string) (func(), error) {
	sentinel := deniedLockPath(storageRoot, path)
	if err := os.MkdirAll(filepath.Dir(sentinel), 0o700); err != nil {
		return nil, err
	}
	lock := NewFileLock(sentinel)
	if err := lock.LockContext(ctx); err != nil {
		return nil, err
	}
	return func() { _ = lock.Unlock() }, nil
}
