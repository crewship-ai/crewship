package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitHubBrokerSetting(t *testing.T) {
	cases := []struct {
		name, file, env string
		setEnv          bool
		want            bool
		wantErr         string
	}{
		{name: "off by default"},
		{name: "on in the file", file: "true", want: true},
		{name: "on in the environment", env: " TRUE ", setEnv: true, want: true},
		{name: "the environment wins", file: "true", env: "off", setEnv: true},
		{name: "a typo in the environment", file: "true", env: "ture", setEnv: true, wantErr: "CREWSHIP_GITHUB_BROKER must be true or false"},
		{name: "empty in the environment", file: "true", setEnv: true, wantErr: "CREWSHIP_GITHUB_BROKER must be true or false"},
		{name: "a typo in the file", file: "ture", wantErr: "ture"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(githubBrokerEnv, c.env)
			if !c.setEnv {
				os.Unsetenv(githubBrokerEnv)
			}
			cfg := Default()
			var err error
			if c.file != "" {
				path := filepath.Join(t.TempDir(), "crewship.yaml")
				if werr := os.WriteFile(path, []byte("credentials:\n  github_broker: "+c.file+"\n"), 0o600); werr != nil {
					t.Fatal(werr)
				}
				err = loadFromFile(cfg, path)
			}
			if err == nil {
				applyEnvOverrides(cfg)
				err = cfg.Validate()
			}
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("error %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Credentials.GitHubBroker != c.want {
				t.Errorf("got %v, want %v", cfg.Credentials.GitHubBroker, c.want)
			}
		})
	}
}
