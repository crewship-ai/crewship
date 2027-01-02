package orchestrator

import "strconv"

// chatFilesLine is the one line a chat turn gets about the files of its
// private chat: how many there are and the command that lists them. It names
// no file and carries no content — names are untrusted and the agent fetches
// them itself when the task needs them. Zero files: no line.
func chatFilesLine(n int) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "This chat has 1 file. List it with: crewship agent attachment list"
	}
	return "This chat has " + strconv.Itoa(n) + " files. List them with: crewship agent attachment list"
}
