package manifest

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestManifestNetworkFields(t *testing.T) {
	for _, tc := range []struct {
		name        string
		yaml        string
		wantDomains any
		wantPrivate any
	}{
		{"list", "allowed_domains: [api.github.com]\nallow_private_endpoints: true\n", []string{"api.github.com"}, true},
		{"empty list clears", "network_mode: restricted\nallowed_domains: []\n", []string{}, nil},
		{"omitted keeps", "network_mode: restricted\n", nil, nil},
		{"private off", "allow_private_endpoints: false\n", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dc Devcontainer
			if err := yaml.Unmarshal([]byte(tc.yaml), &dc); err != nil {
				t.Fatal(err)
			}
			body, err := buildCrewBody("Ops", "ops", &CrewSpec{Devcontainer: &dc})
			if err != nil {
				t.Fatal(err)
			}
			domains, has := body["allowed_domains"]
			switch want := tc.wantDomains.(type) {
			case nil:
				if has {
					t.Fatalf("allowed_domains sent: %v", domains)
				}
			case []string:
				got, ok := domains.([]string)
				if !ok || len(got) != len(want) || (len(want) > 0 && got[0] != want[0]) {
					t.Fatalf("allowed_domains = %#v, want %#v", domains, want)
				}
			}
			private, has := body["allow_private_endpoints"]
			if tc.wantPrivate == nil {
				if has {
					t.Fatalf("allow_private_endpoints sent: %v", private)
				}
			} else if private != tc.wantPrivate {
				t.Fatalf("allow_private_endpoints = %v, want %v", private, tc.wantPrivate)
			}
		})
	}
}
