package kinds

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCrewKindNetworkFields(t *testing.T) {
	var d CrewDocument
	src := `apiVersion: crewship/v1
kind: Crew
metadata: {name: Ops, slug: ops}
spec:
  runtime_image: mcr.microsoft.com/devcontainers/base:bookworm
  devcontainer:
    network_mode: restricted
    allowed_domains: [httpbin.org, "*.github.com"]
`
	if err := yaml.Unmarshal([]byte(src), &d); err != nil {
		t.Fatal(err)
	}
	body, err := d.createBody()
	if err != nil {
		t.Fatal(err)
	}
	if body["network_mode"] != "restricted" || len(body["allowed_domains"].([]string)) != 2 {
		t.Fatalf("create body %v", body)
	}
	if _, ok := body["devcontainer_config"]; ok {
		t.Fatalf("network-only block wrote devcontainer_config: %v", body["devcontainer_config"])
	}

	mode := "restricted"
	remote := &CrewRemote{Name: "Ops", Slug: "ops", RuntimeImage: &d.Spec.RuntimeImage, NetworkMode: &mode, AllowedDomains: []string{"httpbin.org", "*.github.com"}}
	if patch, err := d.updatePatch(remote); err != nil || len(patch) != 0 {
		t.Fatalf("converged crew patched: %v %v", patch, err)
	}

	d.Spec.Devcontainer.AllowedDomains = []string{}
	patch, err := d.updatePatch(remote)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := patch["allowed_domains"].([]string); !ok || len(got) != 0 {
		t.Fatalf("empty list did not clear: %v", patch)
	}

	d.Spec.Devcontainer.AllowedDomains = nil
	if patch, _ := d.updatePatch(remote); len(patch) != 0 {
		t.Fatalf("omitted list changed the crew: %v", patch)
	}
}
