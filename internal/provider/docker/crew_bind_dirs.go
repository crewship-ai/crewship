package docker

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/provider/runtimestage"
	"github.com/crewship-ai/crewship/internal/safepath"
)

func crewBindComponents(id string) [][]string {
	return [][]string{{id}, {"workspaces", id}, {"crews", id}, {"crews", id, "shared"}, {"crews", id, "agents"}}
}

// The output directory is a direct child of the configured base. It must
// never name a shared parent that contains other crews or runtime assets.
func crewBindLayout(base, id string) (crewDirs, error) {
	if base == "" || strings.EqualFold(id, "crews") || strings.EqualFold(id, "workspaces") ||
		strings.EqualFold(id, "secrets") || strings.EqualFold(id, runtimestage.DirName) {
		return crewDirs{}, fmt.Errorf("%w: invalid crew bind root", safepath.ErrUnsafe)
	}
	var paths []string
	for _, parts := range crewBindComponents(id) {
		path, err := safepath.JoinUnder(base, parts...)
		if err != nil {
			return crewDirs{}, err
		}
		paths = append(paths, path)
	}
	return crewDirs{crewID: id, output: paths[0], workspace: paths[1], crew: paths[2], all: paths}, nil
}

type pinnedCrewBinds []*os.Root

func (dirs pinnedCrewBinds) close() {
	for _, dir := range dirs {
		_ = dir.Close()
	}
}

// Validate the entire set before changing any ownership. Keep handles open
// across helper creation so a fallback never reopens a replaced pathname.
func (p *Provider) pinCrewBinds(dirs crewDirs, create bool) (pinnedCrewBinds, error) {
	if !create && dirs.crewID == "" && dirs.output == "" && dirs.workspace == "" && dirs.crew == "" && len(dirs.all) == 0 {
		return nil, nil // named volumes only
	}
	base := p.cfg.OutputBasePath
	want, err := crewBindLayout(base, dirs.crewID)
	if err != nil {
		return nil, err
	}
	if dirs.output != want.output || dirs.workspace != want.workspace || dirs.crew != want.crew || !slices.Equal(dirs.all, want.all) {
		return nil, fmt.Errorf("%w: unexpected crew bind directory", safepath.ErrUnsafe)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var pinned pinnedCrewBinds
	for i, parts := range crewBindComponents(want.crewID) {
		child, err := openCrewBind(root, parts, create)
		if err != nil {
			pinned.close()
			return nil, fmt.Errorf("open crew bind %q: %w", want.all[i], err)
		}
		pinned = append(pinned, child)
	}
	return pinned, nil
}

// OpenRoot confines traversal but permits in-tree symlinks. Check each
// component without following links and compare it to the opened directory.
func openCrewBind(parent *os.Root, parts []string, create bool) (*os.Root, error) {
	name := parts[0]
	info, err := parent.Lstat(name)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := parent.Mkdir(name, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, safepath.ErrUnsafe
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		child.Close()
		return nil, fmt.Errorf("%w: crew directory changed during open", safepath.ErrUnsafe)
	}
	if len(parts) == 1 {
		return child, nil
	}
	defer child.Close()
	return openCrewBind(child, parts[1:], create)
}

// A runtime accepts pathnames, not host descriptors. Check their identity
// again after image inspection and after the helper returns.
func (p *Provider) checkCrewBinds(dirs crewDirs, pinned pinnedCrewBinds) error {
	current, err := p.pinCrewBinds(dirs, false)
	if err != nil {
		return err
	}
	defer current.close()
	for i, dir := range current {
		before, err := pinned[i].Stat(".")
		if err != nil {
			return err
		}
		after, err := dir.Stat(".")
		if err != nil {
			return err
		}
		if !os.SameFile(before, after) {
			return fmt.Errorf("%w: crew bind replaced", safepath.ErrUnsafe)
		}
	}
	return nil
}
