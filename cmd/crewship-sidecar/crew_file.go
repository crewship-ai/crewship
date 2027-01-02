package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// Root handles relative links itself. A link using an absolute in-tree
// spelling can also be followed, but its resolved name only supplies another
// relative lookup. The file is still opened through the pinned root.
func resolveCrewFileAlias(tree, name string) (string, error) {
	target, err := filepath.EvalSymlinks(filepath.Join(tree, name))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(tree, target)
	if err != nil || !filepath.IsLocal(relative) {
		return "", fs.ErrPermission
	}
	return relative, nil
}

func statCrewFile(root *os.Root, tree, name string) (fs.FileInfo, error) {
	info, err := root.Stat(name)
	if err == nil || safepath.MissingConfigCandidate(err) {
		return info, err
	}
	alias, err := resolveCrewFileAlias(tree, name)
	if err != nil {
		return nil, err
	}
	return root.Stat(alias)
}

func openCrewFile(root *os.Root, tree, name string, flags int) (*os.File, error) {
	file, err := root.OpenFile(name, flags, 0)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return file, err
	}
	alias, err := resolveCrewFileAlias(tree, name)
	if err != nil {
		return nil, err
	}
	return root.OpenFile(alias, flags, 0)
}

var errProtectedCrewFile = errors.New("protected crew file")

func readCrewFile(root *os.Root, tree, name string, protected []string, out io.Writer) int {
	file, err := openCrewFile(root, tree, name, os.O_RDONLY|crewFileNonblock)
	if errors.Is(err, fs.ErrNotExist) {
		return 4
	}
	if err != nil {
		return 3
	}
	return serveCrewFile(root, tree, file, protected, out)
}

// readDirectCrewFile is readCrewFile without following a symbolic link. For
// one it writes no content but the path it leads to below the tree, if any,
// and returns 6: who may read that file is the server's decision.
func readDirectCrewFile(root *os.Root, tree, name string, protected []string, out io.Writer) int {
	file, err := safepath.OpenUnlinkedPath(root, name)
	if errors.Is(err, safepath.ErrLink) {
		if target, rerr := resolveCrewFileAlias(tree, name); rerr == nil {
			_, _ = io.WriteString(out, filepath.ToSlash(target))
		}
		return 6
	}
	return serveOpened(root, tree, file, err, protected, out)
}

// readPlainCrewFile refuses hard links as well and names no target; 6 is a
// link.
func readPlainCrewFile(root *os.Root, tree, name string, protected []string, out io.Writer) int {
	file, err := safepath.OpenPlainFile(root, name)
	if errors.Is(err, safepath.ErrLink) {
		return 6
	}
	return serveOpened(root, tree, file, err, protected, out)
}

func serveOpened(root *os.Root, tree string, file *os.File, err error, protected []string, out io.Writer) int {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return 4
	case err != nil:
		return 3
	}
	return serveCrewFile(root, tree, file, protected, out)
}

func serveCrewFile(root *os.Root, tree string, file *os.File, protected []string, out io.Writer) int {
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 4
	}
	if len(protected) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), safepath.CrewConfigScanTimeout)
		defer cancel()
		open := func(name string) (*os.File, error) {
			dir, err := safepath.OpenCrewConfigDirectory(root, name)
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				return dir, err
			}
			alias, err := resolveCrewFileAlias(tree, name)
			if err != nil {
				return nil, err
			}
			return safepath.OpenCrewConfigDirectory(root, alias)
		}
		stat := func(name string) (fs.FileInfo, error) { return statCrewFile(root, tree, name) }
		err := safepath.VisitCrewConfigDirs(ctx, open, stat, func(dir string) error {
			for _, name := range protected {
				candidate, err := stat(filepath.Join(dir, name))
				if safepath.MissingConfigCandidate(err) {
					continue
				}
				if err != nil {
					return err
				}
				if os.SameFile(info, candidate) {
					return errProtectedCrewFile
				}
			}
			return nil
		})
		if errors.Is(err, errProtectedCrewFile) {
			return 5
		}
		if err != nil {
			return 3
		}
	}
	if _, err := io.Copy(out, file); err != nil {
		return 3
	}
	return 0
}

func runCrewFileRead(args []string, out io.Writer) int {
	return runCrewFileReader(args, out, readCrewFile)
}

func runDirectCrewFileRead(args []string, out io.Writer) int {
	return runCrewFileReader(args, out, readDirectCrewFile)
}

func runPlainCrewFileRead(args []string, out io.Writer) int {
	return runCrewFileReader(args, out, readPlainCrewFile)
}

func runCrewFileReader(args []string, out io.Writer, read func(*os.Root, string, string, []string, io.Writer) int) int {
	if len(args) < 2 || !filepath.IsLocal(args[1]) {
		return 3
	}
	root, err := openCrewFileRoot(args[0])
	if errors.Is(err, fs.ErrNotExist) {
		return 4
	}
	if err != nil {
		return 3
	}
	defer root.Close()
	return read(root, args[0], args[1], args[2:], out)
}
