// Package textblock keeps the text blocks of one streamed agent reply apart.
//
// Text events are deltas. A tool step between two of them ends one block and
// the next text starts another, so joining them as they come glues the end of
// a sentence to the start of the next.
package textblock

import "strings"

// Separator is what belongs between two blocks: a blank line, less any line
// breaks already there, and nothing before the first text.
func Separator(last, next string) string {
	switch {
	case strings.TrimSpace(last) == "",
		strings.HasPrefix(next, "\n\n"), strings.HasSuffix(last, "\n\n"):
		return ""
	case strings.HasSuffix(last, "\n") || strings.HasPrefix(next, "\n"):
		return "\n"
	}
	return "\n\n"
}

// Joiner finds the block borders of one reply from its events.
type Joiner struct {
	last  string
	ended bool
}

// EndBlock says that something other than text came: a tool step or thinking.
func (j *Joiner) EndBlock() { j.ended = true }

// Next returns what to write before this text delta.
func (j *Joiner) Next(text string) string {
	if text == "" {
		return ""
	}
	separator := ""
	if j.ended {
		separator = Separator(j.last, text)
	}
	j.ended = false
	// Blank deltas alone are no text yet; after text only the tail matters.
	if strings.TrimSpace(text) != "" || strings.TrimSpace(j.last) == "" {
		j.last = text
	} else {
		j.last += text
	}
	return separator
}
