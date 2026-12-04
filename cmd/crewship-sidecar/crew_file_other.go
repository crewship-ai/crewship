//go:build !linux

package main

import (
	"io/fs"
	"os"
)

const crewFileNonblock = 0

func openCrewFileRoot(string) (*os.Root, error) { return nil, fs.ErrInvalid }
