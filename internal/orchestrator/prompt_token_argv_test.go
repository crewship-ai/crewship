package orchestrator

import (
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/untrusted"
)

// The agent's bearer token must never reach a command line.
//
// Every recipe in these prompts is a shell command an agent copies verbatim.
// When the recipe reads `-H "Authorization: Bearer $CREWSHIP_AGENT_TOKEN"` the
// shell expands the variable into curl's argv, and `/proc/<pid>/cmdline` is mode
// 0444 — world-readable regardless of uid, and printed by a bare `ps`. Crew
// members share one container, so any sibling that runs `ps` while a peer's curl
// is in flight lifts that peer's token; the sidecar derives the acting identity
// from exactly that token (internal/sidecar/identity.go), so the lift is a
// full impersonation.
//
// `hidepid` cannot close this for us: remounting /proc needs CAP_SYS_ADMIN,
// which CapDrop: ALL excludes, and Docker exposes no option (moby#9049). The
// only fix is to keep the token out of argv, so these tests guard that.
//
// The env var itself (/proc/<pid>/environ) is a separate, weaker exposure —
// same-uid only, no `ps` equivalent — and is the accepted baseline until agents
// get distinct uids. Argv is the one that leaks across uids.

// promptRecipes returns every generated prompt that contains shell recipes,
// keyed by the source that produced it.
func promptRecipes() map[string]string {
	members := []CrewMember{
		{Name: "Ada", Slug: "ada", RoleTitle: "engineer"},
		{Name: "Bo", Slug: "bo"},
	}
	return map[string]string{
		"crewshipSystemPreamble": crewshipSystemPreamble,
		"BuildLeadContext":       BuildLeadContext(members, nil, untrusted.New()),
		"BuildPeerContext":       BuildPeerContext(members, "ada", untrusted.New()),
	}
}

// authConfigLine is the one form in which the token may appear: the shell's own
// printf writes it into curl's config (-K -). A builtin starts no process, so
// the token is in nobody's argv.
var authConfigLine = regexp.MustCompile(`^printf 'header = "Authorization: Bearer %s"\\n' "\$CREWSHIP_AGENT_TOKEN" \|$`)

// argvFlag matches the curl (and shell) options that put their value straight
// into the child process's argv.
var argvFlag = regexp.MustCompile(`(^|\s)(-H|--header|-d|--data|--data-raw|--data-binary|--data-urlencode|-u|--user|-F|--form|--oauth2-bearer|--url)(\s|=)`)

func TestPromptRecipes_NeverInterpolateTheAgentTokenIntoArgv(t *testing.T) {
	for source, prompt := range promptRecipes() {
		for i, line := range strings.Split(prompt, "\n") {
			// Only an EXPANSION can leak. Prose may name the variable ("your token
			// is in CREWSHIP_AGENT_TOKEN"); a recipe that actually carries the value
			// has to write $NAME or ${NAME}, and that is what is scanned here.
			if !strings.Contains(line, "$CREWSHIP_AGENT_TOKEN") &&
				!strings.Contains(line, "${CREWSHIP_AGENT_TOKEN}") {
				continue
			}
			if argvFlag.MatchString(line) {
				t.Errorf("%s line %d passes the agent token as a command-line argument, "+
					"which publishes it in /proc/<pid>/cmdline to every sibling agent:\n\t%s",
					source, i+1, line)
				continue
			}
			// Belt and braces: even without a recognised flag, the token must sit
			// on a curl-config line and nothing else. A bare `export TOK=…` or a
			// `curl … $CREWSHIP_AGENT_TOKEN` positional would still be argv.
			if !authConfigLine.MatchString(line) {
				t.Errorf("%s line %d mentions the agent token outside the printf that "+
					"writes curl's config (sidecar_recipe.go):\n\t%s",
					source, i+1, line)
			}
		}
	}
}

// The exact regression this replaces, spelled out so a re-introduction fails
// loudly rather than sliding past the generic scan above.
func TestPromptRecipes_NoBearerHeaderFlag(t *testing.T) {
	banned := []string{
		`-H "Authorization: Bearer $CREWSHIP_AGENT_TOKEN"`,
		`-H 'Authorization: Bearer $CREWSHIP_AGENT_TOKEN'`,
		`-H "Authorization: Bearer ${CREWSHIP_AGENT_TOKEN}"`,
		`--header "Authorization: Bearer $CREWSHIP_AGENT_TOKEN"`,
		`--oauth2-bearer $CREWSHIP_AGENT_TOKEN`,
	}
	for source, prompt := range promptRecipes() {
		for _, b := range banned {
			if strings.Contains(prompt, b) {
				t.Errorf("%s reintroduced the argv-leaking recipe %q", source, b)
			}
		}
	}
}

// How many authenticated recipes each prompt is expected to carry. Every one has
// the whole form of sidecar_recipe.go; adding or removing one means changing the
// number here, deliberately.
var wantAuthenticatedRecipes = map[string]int{
	// The two SIDECAR AUTH examples, /keeper/execute, two /escalate,
	// /expose-port and /skills/author.
	"crewshipSystemPreamble": 7,
	// /assign, /results, /query, /standup, /mission/create, its start and its
	// status, cross-crew /assign, /connections, file delivery, /spawn.
	"BuildLeadContext": 11,
	// /query, /escalate, /assign and its /results.
	"BuildPeerContext": 4,
}

func TestPromptRecipes_EveryRecipeHasTheSafeForm(t *testing.T) {
	for source, prompt := range promptRecipes() {
		if got, want := strings.Count(prompt, sidecarCurlStart), wantAuthenticatedRecipes[source]; got != want {
			t.Errorf("%s carries %d authenticated recipes, want %d", source, got, want)
		}
		if got := strings.Count(prompt, "$CREWSHIP_AGENT_TOKEN"); got != wantAuthenticatedRecipes[source] {
			t.Errorf("%s sends the token %d times outside the shared form", source, got)
		}
		if bodies, ends := strings.Count(prompt, "9<<'CREWSHIP_BODY'\n"), strings.Count(prompt, "\nCREWSHIP_BODY\n"); bodies != ends {
			t.Errorf("%s opens %d bodies and ends %d", source, bodies, ends)
		}
		for _, line := range strings.Split(prompt, "\n") {
			if regexp.MustCompile(`(^|\s)(-d|--data|--data-raw) `).MatchString(line) && strings.Contains(line, "{") {
				t.Errorf("%s puts a body on the command line: %s", source, line)
			}
			if strings.Contains(line, "curl ") && strings.Contains(line, " http") && !strings.Contains(line, "--max-time") {
				t.Errorf("%s has a call without a time limit: %s", source, line)
			}
		}
	}
}
