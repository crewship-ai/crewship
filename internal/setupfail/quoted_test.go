package setupfail

import (
	"database/sql"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestRunTextOfEarlierVersions(t *testing.T) {
	const secret = "MARK-token"
	command := "postCreateCommand \"curl -H 'x: " + secret + "' example.com\" exited with code 7: curl: (6) Could not resolve host\nline two " + secret
	for name, c := range map[string]struct{ stored, want string }{
		"command and output": {"ensure container: provisioning crew c1 failed: " + command,
			"ensure container: provisioning crew c1 failed: environment setup failed: " + KindText(Network)},
		"script step": {"script runner: ensure container: provisioning crew c-1 failed: docker build failed for x: " + secret,
			"script runner: ensure container: provisioning crew c-1 failed: environment setup failed: " + KindText(Unknown)},
		"nested routine": {`nested pipeline "deploy" failed at step "build": ensure container: provisioning crew c1 failed: ` + command,
			`nested pipeline "deploy" failed at step "build": ensure container: provisioning crew c1 failed: environment setup failed: ` + KindText(Network)},
		"service": {"ensure container: start crew sidecar services for crew ops: postgres: PASSWORD=" + secret + " permission denied",
			"ensure container: start crew sidecar services for crew ops: " + KindText(Denied)},
		"cut by the journal": {"ensure container: provisioning crew c1 failed: install.sh " + secret + "...(truncated)",
			"ensure container: provisioning crew c1 failed: environment setup failed: " + KindText(Unknown)},
		"card": {"Schedule **n** fired `r` and it failed — ensure container: provisioning crew c1 failed: " + secret + ".",
			"Schedule **n** fired `r` and it failed — ensure container: provisioning crew c1 failed: environment setup failed: " + KindText(Unknown) + "."},
	} {
		got := RunText(c.stored)
		if got != c.want || strings.Contains(got, secret) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
		if again := RunText(got); again != got {
			t.Errorf("%s: a second pass changed %q to %q", name, got, again)
		}
	}
}

func TestRunTextKeepsEveryOtherError(t *testing.T) {
	now := "ensure container: provisioning crew c1 failed: " + Exit("postCreateCommand", "", 7, "", nil).At(1, 2).Error()
	service := "start crew sidecar services for crew c1: " + KindText(Memory)
	for _, text := range []string{
		"", "step \"fetch\" got http 500: provider said no", "exit code 2: make: *** [test] Error 1",
		"validation failed: must_not_contain matched", "context deadline exceeded",
		"provisioning crew c1 did not finish within 10m0s", "ensure container: crew runtime not cleared to run",
		"The agent wrote: we are provisioning crew members failed: nobody came",
		now, now + ".", now[:len(now)-20] + truncated[0], service, service + ".", service[:len(service)-9] + truncated[0],
		"provisioning crew c1 failed: " + NoBuildSlot, "provisioning crew c1 failed: " + KeptChanging,
	} {
		if got := RunText(text); got != text {
			t.Errorf("changed\n%q\nto\n%q", text, got)
		}
	}
}

// The search conditions agree with what RunText shows.
func TestQuotedSQL(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range []struct {
		text   any
		quoted bool
		before string
	}{
		{nil, false, ""}, {"exit code 2", false, "exit code 2"},
		{"step a: provisioning crew c1 failed: MARK", true, "step a: "},
		{"step b: start crew sidecar services for crew ops: MARK", true, "step b: "},
	} {
		var quoted bool
		var before string
		if err := db.QueryRow(`SELECT `+QuotedSQL("t")+`,`+BeforeQuotedSQL("t")+` FROM (SELECT ? AS t)`, c.text).Scan(&quoted, &before); err != nil {
			t.Fatal(err)
		}
		if quoted != c.quoted || before != c.before {
			t.Errorf("%v: %v %q", c.text, quoted, before)
		}
	}
}

func TestWorkTextTouchesOnlyWhatCrewshipWrote(t *testing.T) {
	raw := "preparing the crew container failed: provisioning crew c1 failed: install MARK"
	want := "preparing the crew container failed: provisioning crew c1 failed: environment setup failed: " + KindText(Unknown)
	failed := "**Atlas encountered an issue.** Error: "
	for stored, shown := range map[string]string{
		failed + raw:                   failed + want,
		"The brief\n" + failed + raw:   "The brief\n" + failed + want,
		"I saw this: " + raw:           "I saw this: " + raw,
		failed + "exit code 2: MARK":   failed + "exit code 2: MARK",
		"**Atlas completed their work": "**Atlas completed their work",
	} {
		if got := WorkText(stored); got != shown || WorkText(got) != got {
			t.Errorf("WorkText(%q) = %q", stored, got)
		}
		if got := AgentWorkText("user", stored); got != stored {
			t.Errorf("a person's text changed: %q", got)
		}
		if got := AgentWorkText("agent", stored); got != shown {
			t.Errorf("AgentWorkText(%q) = %q", stored, got)
		}
	}
	summary := "a → b: FAILED (container error: start crew sidecar services for crew c1: " + KindText(Memory) + ")"
	if got := RunText(summary); got != summary {
		t.Errorf("a safe summary changed to %q", got)
	}
}
