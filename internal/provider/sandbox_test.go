package provider

import (
	"errors"
	"fmt"
	"testing"
)

func TestSandboxErrorFormatting(t *testing.T) {
	cause := errors.New("private daemon output")
	err := &SandboxError{Phase: "start", Field: "ContainerStart", Err: cause}
	for _, format := range []string{"%v", "%+v", "%s"} {
		if got := fmt.Sprintf(format, err); got != "sandbox start: ContainerStart" {
			t.Errorf("%s exposed unexpected details", format)
		}
	}
	if !errors.Is(err, cause) {
		t.Fatal("lost wrapped error")
	}
}
