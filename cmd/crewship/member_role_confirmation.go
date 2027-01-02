package main

import (
	"fmt"

	"github.com/crewship-ai/crewship/internal/cli"
)

// patchMemberRole preserves the human output for older servers with empty
// responses. Scripts need a confirmed role, including an explicit empty
// string when the crew override was cleared.
func patchMemberRole(client *cli.Client, path, memberID, role, message string) error {
	f := newFormatter()
	body := map[string]string{"role": role}
	if f.RoutesToHuman() {
		if err := patchJSON(client, path, body, nil); err != nil {
			return err
		}
		cli.PrintSuccess(message)
		return nil
	}
	var result struct {
		Status   string  `json:"status" yaml:"status"`
		MemberID string  `json:"member_id" yaml:"member_id"`
		Role     *string `json:"role" yaml:"role"`
	}
	if err := patchJSON(client, path, body, &result); err != nil {
		return err
	}
	if result.Status != "updated" || result.Role == nil || *result.Role != role || (result.MemberID != "" && result.MemberID != memberID) {
		return fmt.Errorf("could not confirm the role change; check the member before retrying")
	}
	// The crew endpoint returns only status and role. Use the membership
	// identifier from the PATCH path for a consistent result across commands.
	result.MemberID = memberID
	return f.Machine(result)
}
