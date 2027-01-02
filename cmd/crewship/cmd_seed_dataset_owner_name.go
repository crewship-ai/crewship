package main

import (
	"errors"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
)

// datasetOwnerName gives the demo owner the shop owner's name when the
// account still carries a placeholder ("Demo", "Demo Owner" or none), so
// inbox cards and chats read "New message from Clara Weiss". A name the
// operator chose is left as it is.
func datasetOwnerName(admin, actor *cli.Client, email string) (datasetStepResult, error) {
	r := datasetStepResult{Step: "users.demo-owner-name", Status: "EXISTING"}
	members, err := teamSeedMembers(admin, admin.GetWorkspaceID())
	if err != nil {
		r.Status = "FAILED"
		return r, err
	}
	m := teamSeedFindMember(members, email)
	if m == nil {
		r.Status = "FAILED"
		return r, errDatasetOwnerMissing
	}
	r.ID = m.UserID
	switch strings.ToLower(strings.TrimSpace(m.name())) {
	case "", "demo", "demo owner":
	default:
		return r, nil
	}
	if err := teamSeedJSON(actor, http.MethodPatch, "/api/v1/users/me", map[string]string{"full_name": seeddata.DemoOwnerName}, nil); err != nil {
		r.Status = "FAILED"
		return r, err
	}
	r.Status, r.Detail = "CREATED", seeddata.DemoOwnerName
	return r, nil
}

var errDatasetOwnerMissing = errors.New("demo owner is not a member of the workspace")
