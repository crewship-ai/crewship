package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

func datasetOwnerSession(ctx context.Context, admin *cli.Client) (*cli.Client, string, error) {
	email := os.Getenv("SEED_DEMO_EMAIL")
	if email == "" {
		email = "demo@crewship.ai"
	}
	account := teamSeedAccount{Email: email, Password: os.Getenv("SEED_DEMO_PASSWORD")}
	if account.Password == "" && email == "demo@crewship.ai" {
		account.Password = devDefaultPassword
	}
	if account.Password == "" {
		return nil, "", errors.New("full requires SEED_DEMO_PASSWORD for the demo owner session")
	}
	members, err := teamSeedMembers(admin, admin.GetWorkspaceID())
	if err != nil {
		return nil, "", err
	}
	member := teamSeedFindMember(members, email)
	if member == nil {
		var provision struct {
			UserID  string `json:"user_id"`
			Created bool   `json:"created_user"`
			Setup   string `json:"setup_url"`
		}
		err = teamSeedJSON(admin, "POST", "/api/v1/workspaces/"+url.PathEscape(admin.GetWorkspaceID())+"/members/provision", map[string]any{"email": email, "role": "OWNER", "full_name": "Demo Owner", "create_only": true}, &provision)
		if err != nil || !provision.Created || provision.UserID == "" {
			return nil, "", errors.New("could not provision a new demo owner")
		}
		setup, err := url.Parse(provision.Setup)
		if err != nil || setup.Query().Get("token") == "" {
			return nil, "", errors.New("missing new owner setup token")
		}
		err = teamSeedJSON(teamSeedAuthClient(ctx, admin.BaseURL), "POST", "/api/v1/auth/reset", map[string]string{"token": setup.Query().Get("token"), "new_password": account.Password}, nil)
		if err != nil {
			return nil, "", errors.New("new owner setup failed")
		}
		members, err = teamSeedMembers(admin, admin.GetWorkspaceID())
		if err != nil {
			return nil, "", err
		}
		member = teamSeedFindMember(members, email)
		if member == nil || member.UserID != provision.UserID {
			return nil, "", errors.New("cannot verify newly provisioned owner")
		}
	}
	if member.Role != "OWNER" {
		return nil, "", errors.New("configured demo identity must be an existing workspace owner")
	}
	actor, err := teamSeedLogin(ctx, admin, &account)
	if err != nil {
		return nil, "", err
	}
	if member.UserID == "" || resolveCurrentUserID(actor) != member.UserID {
		return nil, "", errors.Join(errors.New("demo owner identity mismatch"), closeDatasetSession(actor))
	}
	return actor, member.UserID, nil
}

func closeDatasetSession(actor *cli.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	actor = actor.WithContext(ctx)
	var rows []struct {
		ID      string `json:"id"`
		Current bool   `json:"is_current"`
	}
	if err := teamSeedJSON(actor, "GET", "/api/v1/auth/sessions", nil, &rows); err != nil {
		return err
	}
	for _, r := range rows {
		if r.Current && strings.TrimSpace(r.ID) != "" {
			return teamSeedJSON(actor, "POST", "/api/v1/auth/sessions/"+url.PathEscape(r.ID)+"/revoke", map[string]string{}, nil)
		}
	}
	return errors.New("cannot identify temporary demo session for revocation")
}
