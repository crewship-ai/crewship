package main

import "testing"

func TestShellArg(t *testing.T) {
	for in, want := range map[string]string{
		"BAD_KEY":            "BAD_KEY",
		"Real ChatGPT login": "'Real ChatGPT login'",
		"x$(id)`ls`":         "'x$(id)`ls`'",
		"it's":               `'it'\''s'`,
		"":                   "''",
	} {
		if got := shellArg(in); got != want {
			t.Errorf("shellArg(%q) = %s, want %s", in, got, want)
		}
	}
}
