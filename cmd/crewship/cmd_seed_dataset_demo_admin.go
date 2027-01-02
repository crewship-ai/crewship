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
// recipient and the demo owner can open the instance administration pages.
// It only ever names demo@crewship.ai and leaves an existing grant alone, so
// a repeated seed writes no new audit entry. The full dataset runs only
// against a development installation, so the grant does not depend on the
// demo password.
func datasetEnsureDemoInstanceAdmin(instance *cli.Client, demoID string) (datasetStepResult, error) {
	r := datasetStepResult{Step: "inbox.demo-instance-admin", Status: "FAILED", ID: demoID}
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
