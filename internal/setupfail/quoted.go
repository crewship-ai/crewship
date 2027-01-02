package setupfail

import (
	"regexp"
	"strings"
)

// A run that could not start its crew stores the reason inside its own error,
// after one of these words of Crewship. Earlier versions put the command and
// what it printed there.
const (
	crewMark    = "provisioning crew "
	serviceMark = "start crew sidecar services for crew "

	// endedWork is how Crewship itself reports failed work under an issue.
	endedWork = " encountered an issue.** "
)

// How the journal ends a shortened text.
var truncated = []string{"...(truncated)", "…)"}

// The words count only where an error starts: at the beginning, after the text that
// wraps it, or after the dash of a card. An agent can write them in a sentence.
var quotedMark = regexp.MustCompile(`(?:^|\n|: |— )(?:` + crewMark + `[A-Za-z0-9_-]{1,128} failed: |(` + serviceMark + `)[A-Za-z0-9_-]{1,128}: )`)

// RunText is a stored error of a run, a step or a card about them as a reader
// gets it. What comes before the crew's setup stays, such as the step or a nested
// routine, and so does every error that is not about it. The rest is reduced the
// way Text does it. A second pass changes nothing.
func RunText(stored string) string {
	m := quotedMark.FindStringSubmatchIndex(stored)
	if m == nil {
		return stored
	}
	return stored[:m[1]] + quotedTail(stored[m[1]:], m[2] >= 0)
}

func quotedTail(tail string, service bool) string {
	if quotedSafe(tail, service, false) {
		return tail
	}
	for _, end := range truncated {
		if cut, ok := strings.CutSuffix(tail, end); ok && quotedSafe(cut, service, true) {
			return tail
		}
	}
	// A summary puts the error in brackets.
	if cut, ok := strings.CutSuffix(tail, ")"); ok && quotedSafe(cut, service, false) {
		return tail
	}
	// A card ends the sentence with a full stop.
	cut, stop := strings.CutSuffix(tail, ".")
	if stop && quotedSafe(cut, service, false) {
		return tail
	}
	out := KindText(kindOf(tail))
	if !service {
		out = Text(tail)
	}
	if stop {
		out += "."
	}
	return out
}

// WorkText is a comment under an issue, its activity or a task made from one, as a
// reader gets it. Only the sentence Crewship writes about failed work is touched.
// What a person or an agent wrote themselves stays, also when it quotes a setup.
func WorkText(stored string) string {
	i := strings.Index(stored, endedWork)
	if i < 0 {
		return stored
	}
	i += len(endedWork)
	return stored[:i] + RunText(stored[i:])
}

// AgentWorkText is WorkText for a text with a known author.
func AgentWorkText(authorType, stored string) string {
	if authorType != "agent" {
		return stored
	}
	return WorkText(stored)
}

// Optional is RunText for a text that may be missing.
func Optional(stored *string) *string {
	if stored == nil {
		return nil
	}
	text := RunText(*stored)
	return &text
}

// quotedSafe reports text this package wrote. With partial the end may be missing.
func quotedSafe(text string, service, partial bool) bool {
	if !service {
		if Text(text) == text {
			return true
		}
		m := canonical.FindStringSubmatch(text)
		if m == nil || !partial {
			return false
		}
		text = m[1]
	}
	for _, known := range kindText {
		if text == known || partial && strings.HasPrefix(known, text) {
			return true
		}
	}
	return false
}

// QuotedSQL is true for an SQL text that can hold what RunText takes out. It is
// never NULL.
func QuotedSQL(text string) string {
	return `(instr(COALESCE(` + text + `,''),'` + crewMark + `')>0 OR instr(COALESCE(` + text + `,''),'` + serviceMark + `')>0)`
}

// BeforeQuotedSQL is the part of an SQL text a search may match: all of it, or
// what comes before the words RunText looks for.
func BeforeQuotedSQL(text string) string {
	out := `COALESCE(` + text + `,'')`
	for _, mark := range []string{crewMark, serviceMark} {
		out = `CASE WHEN instr(` + out + `,'` + mark + `')>0 THEN substr(` + out + `,1,instr(` + out + `,'` + mark + `')-1) ELSE ` + out + ` END`
	}
	return out
}
