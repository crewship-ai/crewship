package main

import (
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/toolchain"
)

// A completed build only tells us that provisioning finished. Use the same
// evidence as publication, without requiring another API call or launching an agent.
func (s provisionStatusResponse) cliStartup(crew string) doctorCheck {
	warn := func(reason string) doctorCheck {
		return doctorCheck{Name: "author_crew", Level: doctorWarn, Message: "CLI startup unverified: " + reason, Hint: "check the crew's adapter and install settings, then run `crewship crew rebuild " + crew + "`"}
	}
	if s.CachedImage == nil || *s.CachedImage == "" {
		return warn("no cached image")
	}
	tc := s.Toolchain
	if tc == nil || tc.Requested == nil {
		return doctorCheck{Name: "author_crew", Level: doctorWarn, Message: "CLI startup unverified: requested CLIs unavailable", Hint: "check the server version and crew configuration"}
	}
	if len(tc.Requested) == 0 {
		return doctorCheck{Name: "author_crew", Level: doctorOK, Message: "image cached, no adapter CLI requested"}
	}
	inv := tc.Built
	var bins []string
	for _, req := range tc.Requested {
		bins = append(bins, req.Binary)
	}
	names := strings.Join(bins, ", ")
	if inv == nil || inv.Status != "recorded" {
		return warn("no build inventory for " + names)
	}
	if !dockerutil.IsLocalImageID(*s.CachedImage) {
		return doctorCheck{Name: "author_crew", Level: doctorWarn, Message: "CLI startup unverified: cached image has no immutable ID", Hint: "compare the cached image with the toolchain image ID before running"}
	}
	if inv.ImageID != *s.CachedImage {
		return warn("cached image does not match the recorded image ID")
	}
	for _, req := range tc.Requested {
		bin := req.Binary
		found := false
		for _, tool := range inv.Tools {
			if tool.Binary != bin {
				continue
			}
			found = true
			if tool.Status != "observed" {
				return warn(fmt.Sprintf("%s installation unconfirmed (%s)", bin, tool.Status))
			}
			// RequireExactPins enforces mise policy. The status endpoint also
			// reports exact versions from the stock Claude Code feature.
			if req.Source == "devcontainer_feature" && req.Exact && strings.TrimPrefix(req.Selector, "v") != tool.Version {
				return warn(fmt.Sprintf("%s does not match requested version %s (observed %s)", bin, req.Selector, tool.Version))
			}
		}
		if !found {
			return warn(bin + " missing from build inventory")
		}
	}
	if err := toolchain.RequireExactPins(inv, tc.Requested); err != nil {
		return warn(err.Error())
	}
	q := inv.Qualification
	if q == nil {
		return warn("no offline --version check recorded for " + names)
	}
	if q.ImageID != inv.ImageID {
		return warn("offline check belongs to a different image")
	}
	if err := toolchain.RequirePassing(*s.CachedImage, inv, bins); err != nil {
		for _, probe := range q.Tools {
			if probe.Status != "passed" {
				return warn(fmt.Sprintf("%s offline --version check: %s", probe.Binary, probe.Status))
			}
		}
		if q.Status != "passed" {
			return warn("offline check: " + q.Status)
		}
		return warn("incomplete or inconsistent offline evidence for " + names)
	}
	return doctorCheck{Name: "author_crew", Level: doctorOK, Message: names + " passed offline --version in the built image. Authentication and tool execution unverified."}
}
