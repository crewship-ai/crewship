package safepath

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// CrewRunOutputSegment separates the agent root from per-run output.
const CrewRunOutputSegment = "runs"

// CrewConfigScanTimeout bounds the identity scan on either download path.
// The container fallback's outer execution timeout leaves time to report failure.
const CrewConfigScanTimeout = 25 * time.Second

// MissingConfigCandidate reports when a generated file cannot exist at the
// checked path. A regular file in place of its parent also rules it out.
// Other lookup errors must stop the read.
func MissingConfigCandidate(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// VisitCrewConfigDirs visits agent output roots and their immediate run
// directories. The caller supplies fenced lookups for its storage system.
func VisitCrewConfigDirs(ctx context.Context, open func(string) (*os.File, error), stat func(string) (fs.FileInfo, error), visit func(string) error) error {
	return walkConfigDirs(ctx, open, stat, ".", func(agent string) error {
		if err := visit(agent); err != nil {
			return err
		}
		return walkConfigDirs(ctx, open, stat, filepath.Join(agent, CrewRunOutputSegment), visit)
	})
}

// OpenCrewConfigDirectory opens a directory by pinned descriptor. A file
// replacing a directory concurrently cannot turn this into a blocking read.
func OpenCrewConfigDirectory(root *os.Root, name string) (*os.File, error) {
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.Open(".")
}

func walkConfigDirs(ctx context.Context, open func(string) (*os.File, error), stat func(string) (fs.FileInfo, error), path string, visit func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := stat(path)
	if errors.Is(err, fs.ErrNotExist) && path != "." {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	f, err := open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		dirs, readErr := f.ReadDir(128)
		for _, dir := range dirs {
			if err := ctx.Err(); err != nil {
				return err
			}
			child := filepath.Join(path, dir.Name())
			if !dir.IsDir() {
				if dir.Type()&os.ModeSymlink == 0 {
					continue
				}
				target, err := stat(child)
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				if !target.IsDir() {
					continue
				}
			}
			if err := visit(child); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return ctx.Err()
		}
		if readErr != nil {
			return readErr
		}
	}
}
