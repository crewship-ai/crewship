package main

import (
	"strings"
	"testing"
)

// The four-eyes notice names the agent that ASKED, and on a keeper credential
// escalation that is not the sender: the keeper raises the item, so SenderName
// reads "Keeper".
//
// On dev2 the CLI printed "whoever owns Keeper cannot resolve it", which names
// nobody — the Keeper has no owner, and Riley does. A security notice pointing
// at the wrong party is as bad as one that never renders: it sends the reader to
// the wrong person.
func TestFourEyesAgent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload map[string]any
		sender  string
		want    string
	}{
		{
			"the keeper raised it, so the payload names the real agent",
			map[string]any{"agent_name": "Riley", "request_type": "access"},
			"Keeper",
			"Riley",
		},
		{
			"escalations-backed flow: sender IS the agent",
			map[string]any{"escalation_type": "CREDENTIAL"},
			"casey",
			"casey",
		},
		{
			"an empty agent_name is not an answer",
			map[string]any{"agent_name": ""},
			"casey",
			"casey",
		},
		{
			"a non-string agent_name is not an answer either",
			map[string]any{"agent_name": 42},
			"casey",
			"casey",
		},
		{
			"neither known: describe rather than name nobody",
			nil,
			"",
			"the agent that raised this",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := fourEyesAgent(tc.payload, tc.sender); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFourEyesNote(t *testing.T) {
	for _, tc := range []struct {
		noRequester, nobody bool
		want, not           string
	}{
		{false, false, "answers for casey cannot approve it, only reject it", "nobody can approve"},
		{false, true, "crewship agent approval-owner set", "someone else has to approve"},
		{true, false, "save it again first", "approval-owner"},
		{true, true, "save it again first", "approval-owner"},
	} {
		if got := fourEyesNote("casey", tc.noRequester, tc.nobody); !strings.Contains(got, tc.want) || strings.Contains(got, tc.not) {
			t.Errorf("%v/%v: %s", tc.noRequester, tc.nobody, got)
		}
	}
}
