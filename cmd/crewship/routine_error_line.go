package main

import "strings"

// runErrorLine prints what the server recorded as a run's error message. A
// completed run whose agent handed back no outcome did not fail, so it is not
// called an error; the run's status and machine output are unchanged.
func runErrorLine(status, message string) string {
	if strings.EqualFold(status, "completed") && message == "no outcome reported" {
		return "Outcome: the agent did not report one"
	}
	return "Error: " + message
}
