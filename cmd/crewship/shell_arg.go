package main

import "strings"

// shellArg renders s as one POSIX shell word for a command the CLI suggests:
// a name made only of safe characters stays bare, anything else is single-
// quoted, which leaves $, backticks and backslashes inert. Control characters
// are dropped first so the suggestion cannot rewrite the terminal.
func shellArg(s string) string {
	s = sanitizeTerminal(s)
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_./:@%+=,", c) >= 0) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
