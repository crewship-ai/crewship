package docker

import (
	"bytes"
	"os"
	"testing"
)

func TestSandboxKeeperPidfd(t *testing.T) {
	data, err := readKeeperStatus(os.Getpid())
	if err != nil || !bytes.Contains(data, []byte("CapEff:")) {
		t.Fatalf("live process: %v", err)
	}
	if _, err := readKeeperStatus(-1); err == nil {
		t.Fatal("invalid PID accepted")
	}
}
