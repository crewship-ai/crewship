package main

import (
	"errors"
	"net/url"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
)

// datasetEnsureDemoInstanceAdmin makes the demo owner an instance
// administrator through the instance owner's API, so the instance-level demo
// scenarios (backup incident, provider login, audit notice) have their one
// recipient. It only ever names demo@crewship.ai and leaves an existing grant
// alone, so a repeated seed writes no new audit entry. An account that still
// signs in with the published development password is never made an
// instance administrator.
func datasetEnsureDemoInstanceAdmin(instance *cli.Client, demoID string, defaultPassword bool) (datasetStepResult, error) {
	r := datasetStepResult{Step: "inbox.demo-instance-admin", Status: "FAILED", ID: demoID}
	if defaultPassword {
		r.Status, r.Detail = "PREREQ", "set SEED_DEMO_PASSWORD before granting instance administration"
		return r, nil
	}
	var users []struct {
		ID            string  `json:"id" yaml:"id"`
		Email         string  `json:"email" yaml:"email"`
		InstanceAdmin bool    `json:"instance_admin" yaml:"instance_admin"`
		SuspendedAt   *string `json:"suspended_at" yaml:"suspended_at"`
	}
	if err := opsRequest(instance, "GET", "/api/v1/admin/users", nil, &users); err != nil {
		r.Detail = "instance people list unavailable"
		return r, errors.New("demo instance administrator: " + r.Detail)
	}
	for _, u := range users {
		if u.ID != demoID {
			continue
		}
		if !strings.EqualFold(u.Email, "demo@crewship.ai") || u.SuspendedAt != nil {
			r.Status, r.Detail = "PREREQ", "instance scenarios deliver only to an active demo@crewship.ai owner"
			return r, nil
		}
		if u.InstanceAdmin {
			r.Status = "EXISTING"
			return r, nil
		}
		if err := opsRequest(instance, "PUT", "/api/v1/admin/instance/admins/"+url.PathEscape(demoID), nil, nil); err != nil {
			r.Detail = "instance administrator grant refused"
			return r, errors.New("demo instance administrator: " + r.Detail)
		}
		r.Status = "CREATED"
		return r, nil
	}
	r.Detail = "demo owner not found among instance people"
	return r, errors.New("demo instance administrator: " + r.Detail)
}
