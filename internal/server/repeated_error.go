package server

import (
	"sort"
	"strings"
)

// repeatedError keeps a loop from logging a lasting failure on every pass.
type repeatedError struct{ last string }

// changed returns the text of err when it differs from that of the last pass.
// The order of joined errors does not count, it varies between passes.
func (r *repeatedError) changed(err error) string {
	text := ""
	if err != nil {
		lines := strings.Split(err.Error(), "\n")
		sort.Strings(lines)
		text = strings.Join(lines, "\n")
	}
	if text == r.last {
		return ""
	}
	r.last = text
	return text
}
