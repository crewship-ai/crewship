package devcontainer

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/setupfail"
)

// The setup scripts print sentences of our own. They hold nothing private, so each
// must reach the person who manages the crew as a cause, not as a hidden one.
func TestOurOwnSetupSentencesKeepTheirCause(t *testing.T) {
	var mise, verify, github, clis string
	run := func(last *[]string) ExecFunc {
		return func(_ context.Context, _ string, cmd []string, _ string, _ []string) (string, int, error) {
			*last = append(*last, strings.Join(cmd, " "))
			return "", 0, nil
		}
	}
	var calls []string
	if err := InstallMise(t.Context(), "c", run(&calls)); err != nil || len(calls) != 2 {
		t.Fatal(calls, err)
	}
	mise, verify = calls[0], calls[1]
	calls = nil
	if err := installGitHubMCPServer(t.Context(), "c", run(&calls)); err != nil {
		t.Fatal(err)
	}
	github, calls = calls[0], nil
	if err := verifyBinariesResolveWithEnv(t.Context(), "c", []string{"claude", "opencode"}, nil, run(&calls)); err != nil {
		t.Fatal(err)
	}
	clis = calls[0]
	quoted := regexp.MustCompile(`(?:printf '%s\\n'|echo) ['"]([^'"]+)['"] >&2`)
	for name, tc := range map[string]struct {
		script string
		want   int
	}{"mise": {mise, 3}, "mise version": {verify, 1}, "github": {github, 5}, "agent CLIs": {clis, 2}} {
		found := quoted.FindAllStringSubmatch(tc.script, -1)
		if len(found) != tc.want {
			t.Errorf("%s: %d sentences, want %d: %q", name, len(found), tc.want, found)
		}
		for _, m := range found {
			if e := setupfail.Exit("step", "", 1, m[1], nil); e.Kind == setupfail.Unknown {
				t.Errorf("%s: %q says only %v", name, m[1], e)
			}
		}
	}

	// What a manager has to tell apart.
	for output, want := range map[string]setupfail.Kind{
		"mise bootstrap checksum mismatch":                                       setupfail.Checksum,
		"GitHub MCP release archive checksum mismatch":                           setupfail.Checksum,
		"could not download pinned mise bootstrap":                               setupfail.Network,
		"mise installed version did not match the pinned release":                setupfail.Version,
		"pinned mise installer could not verify and install the release archive": setupfail.Unverified,
	} {
		err := InstallMise(t.Context(), "c", func(context.Context, string, []string, string, []string) (string, int, error) {
			return output + "\nMARK", 1, nil
		})
		if err == nil || !strings.HasSuffix(err.Error(), setupfail.KindText(want)) || strings.Contains(err.Error(), "MARK") {
			t.Errorf("%q becomes %v", output, err)
		}
	}
	err := verifyMiseShims(t.Context(), "c", func(context.Context, string, []string, string, []string) (string, int, error) {
		return " terraform", 1, nil
	})
	if err == nil || !strings.HasSuffix(err.Error(), setupfail.KindText(setupfail.NotFound)) {
		t.Errorf("a broken shim becomes %v", err)
	}
}
