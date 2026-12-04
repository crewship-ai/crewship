package memory

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// credentialPhrase finds a credential stated in words ("my password is
// hunter2", "API key: sk-…", "pin=1234"). The scrubber knows key formats, not
// a person telling the agent a password in a sentence, so a remembered line
// gets this check as well. The web client runs the same rule before it posts
// (components/features/chat/v5/panel/tabs/memory-tab.tsx statesCredential);
// keep the two in step.
var credentialPhrase = regexp.MustCompile(`(?i)\b(pass(?:word|code|phrase)|passwd|pin(?:\s+code)?|secret|api[\s_-]?key|access[\s_-]?key|(?:access|auth|bearer|api)?[\s_-]?token)\s*(?:is\b|was\b|:|=)\s*["'“]?([^\s"'”,;.]+)`)

// credentialValueWords are words that follow "token is" in a remark, not a
// value ("the token is valid"): they never make an entry a credential.
var credentialValueWords = map[string]bool{
	"a": true, "an": true, "the": true, "not": true, "valid": true, "invalid": true, "expired": true, "required": true,
	"missing": true, "set": true, "stored": true, "saved": true, "kept": true, "in": true, "on": true, "rotated": true,
	"changed": true, "empty": true, "needed": true, "wrong": true, "correct": true, "to": true, "that": true,
}

// StatesCredential reports whether a line states a password, PIN, secret, key
// or token value in words. It is the memory write paths' guard for what a
// person or an agent proposes to remember; key formats are the scrubber's job.
func StatesCredential(line string) bool {
	for _, m := range credentialPhrase.FindAllStringSubmatch(line, -1) {
		if !credentialValueWords[strings.ToLower(m[2])] {
			return true
		}
	}
	return false
}

// GuardForm is a line as the memory secret guards read it: without format
// characters (zero-width characters, soft hyphens, bidi controls), which a
// reader does not see, and with compatibility forms folded (full-width
// letters, digits and colons become their ASCII forms). Every guard reads both
// the line and this form, so a credential hidden with invisible or full-width
// characters is caught; the stored line itself is unchanged.
func GuardForm(line string) string {
	visible := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, line)
	return norm.NFKC.String(visible)
}
