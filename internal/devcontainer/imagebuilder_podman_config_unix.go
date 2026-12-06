//go:build unix

package devcontainer

import (
	"os"
	"syscall"
)

func openPodmanBaseConfig(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
}
