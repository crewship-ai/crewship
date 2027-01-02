//go:build !unix

package devcontainer

import "os"

func openPodmanBaseConfig(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}
