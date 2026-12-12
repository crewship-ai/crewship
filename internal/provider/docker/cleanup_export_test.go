package docker

import "testing"

// Use the production transports without New's discovery and startup sweeps.
func NewCleanupInspectorForTest(t *testing.T, host string) *Provider {
	t.Helper()
	t.Setenv("DOCKER_HOST", host)
	t.Setenv("DOCKER_API_VERSION", "1.43")
	t.Setenv("DOCKER_CERT_PATH", "")
	cli, tr, err := providerClient(host)
	if err != nil {
		t.Fatal(err)
	}
	if tr == nil {
		t.Fatal("missing production transport")
	}
	p := &Provider{client: cli, inspectTransport: tr}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	return p
}
