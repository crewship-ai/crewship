//go:build !linux

package docker

func readKeeperStatus(int) ([]byte, error) {
	return nil, sandboxDenied("ProcStatus")
}
