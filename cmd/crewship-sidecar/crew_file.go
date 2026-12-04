package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

func readCrewFile(root *os.Root, name string, protected []string, out io.Writer) int {
	file, err := root.OpenFile(name, os.O_RDONLY|crewFileNonblock, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return 4
	}
	if err != nil {
		return 3
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 4
	}
	if len(protected) > 0 {
		dir, err := root.Open(".")
		if err != nil {
			return 3
		}
		agents, err := dir.ReadDir(-1)
		dir.Close()
		if err != nil {
			return 3
		}
		for _, agent := range agents {
			if !agent.IsDir() {
				if agent.Type()&os.ModeSymlink == 0 {
					continue
				}
				target, err := root.Stat(agent.Name())
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					return 3
				}
				if !target.IsDir() {
					continue
				}
			}
			for _, name := range protected {
				candidate, err := root.Stat(filepath.Join(agent.Name(), name))
				if err != nil {
					if !errors.Is(err, fs.ErrNotExist) {
						return 3
					}
					continue
				}
				if os.SameFile(info, candidate) {
					return 5
				}
			}
		}
	}
	if _, err := io.Copy(out, file); err != nil {
		return 3
	}
	return 0
}

func runCrewFileRead(args []string, out io.Writer) int {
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
	return readCrewFile(root, args[1], args[2:], out)
}
