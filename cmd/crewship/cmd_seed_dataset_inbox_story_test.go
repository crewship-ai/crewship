package main

import (
	"regexp"
	"testing"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
)

// Inbox samples create their own routines. A slug shared with another catalog
// routine makes the seed find a foreign routine and report it as drift, and
// the routine definition name must stay a valid DSL identifier.
func TestInboxStorySlugsAreUniqueAndValidRoutineNames(t *testing.T) {
	dslName := regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	taken := map[string]string{}
	for _, r := range seeddata.TourRoutines {
		taken[r.Slug] = "ui tour routine"
	}
	for kind, copies := range inboxStories {
		for copy, story := range copies {
			slug := story.Slug()
			if !dslName.MatchString(slug) {
				t.Errorf("%s.%s: slug %q is not a valid routine name", kind, copy, slug)
			}
			if owner, ok := taken[slug]; ok {
				t.Errorf("%s.%s: slug %q already belongs to %s", kind, copy, slug, owner)
			}
			taken[slug] = kind + "." + copy
		}
	}
}
