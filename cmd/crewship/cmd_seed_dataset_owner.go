package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

func datasetOwnerSession(ctx context.Context, admin *cli.Client, dir string) (*cli.Client, string, error) {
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
	receipt := filepath.Join(dir, "full-owner-setup.json")
	state := teamSeedState{Server: admin.BaseURL, WorkspaceID: admin.GetWorkspaceID(), OwnerID: resolveCurrentUserID(admin), Accounts: map[string]*teamSeedAccount{}}
	if state.OwnerID == "" {
		return nil, "", errors.New("cannot identify the provisioning owner")
	}
	var pending *teamSeedAccount
	f, readErr := openNoFollow(receipt)
	if readErr == nil {
		var saved teamSeedState
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() || !authFilePermOK(f, info) || json.NewDecoder(io.LimitReader(f, 1<<16)).Decode(&saved) != nil || saved.Server != state.Server || saved.WorkspaceID != state.WorkspaceID || saved.OwnerID != state.OwnerID {
			f.Close()
			return nil, "", errors.New("invalid private owner setup receipt")
		}
		f.Close()
		pending = saved.Accounts[email]
		if pending == nil || pending.Email != email || pending.UserID == "" || pending.SetupToken == "" {
			return nil, "", errors.New("owner setup receipt identity differs")
		}
	} else if !os.IsNotExist(readErr) {
		return nil, "", errors.New("cannot inspect private owner setup receipt")
	}
	if (member == nil || pending != nil) && (os.Getenv("SEED_DEMO_PASSWORD") == "" || account.Password == devDefaultPassword) {
		return nil, "", errors.New("new owner setup requires a private SEED_DEMO_PASSWORD distinct from the demo default")
	}
	if member == nil && pending == nil {
		var provision struct {
			UserID  string `json:"user_id"`
			Created bool   `json:"created_user"`
			Setup   string `json:"setup_url"`
		}
		err = teamSeedJSON(admin, "POST", "/api/v1/workspaces/"+url.PathEscape(admin.GetWorkspaceID())+"/members/provision", map[string]any{"email": email, "role": "MEMBER", "full_name": "Demo Owner", "create_only": true}, &provision)
		if err != nil || !provision.Created || provision.UserID == "" {
			return nil, "", errors.New("could not create a new demo account")
		}
		setup, err := url.Parse(provision.Setup)
		if err != nil || setup.Query().Get("token") == "" {
			return nil, "", errors.New("new account setup token missing")
		}
		pending = &teamSeedAccount{UserID: provision.UserID, Email: email, SetupToken: setup.Query().Get("token")}
		state.Accounts[email] = pending
		if err := teamSeedSave(receipt, &state); err != nil {
			return nil, "", err
		}
		members, err = teamSeedMembers(admin, admin.GetWorkspaceID())
		if err != nil {
			return nil, "", err
		}
		member = teamSeedFindMember(members, email)
	}
	if member == nil || (pending != nil && member.UserID != pending.UserID) {
		return nil, "", errors.New("cannot verify the provisioned demo membership")
	}
	if member.Role != "OWNER" && (pending == nil || member.Role != "MEMBER") {
		return nil, "", errors.New("configured demo identity must be a workspace owner")
	}
	actor, err := teamSeedLogin(ctx, admin, &account)
	if err != nil && pending != nil {
		if err := teamSeedJSON(teamSeedAuthClient(ctx, admin.BaseURL), "POST", "/api/v1/auth/reset", map[string]string{"token": pending.SetupToken, "new_password": account.Password}, nil); err != nil {
			return nil, "", errors.New("new account setup failed")
		}
		actor, err = teamSeedLogin(ctx, admin, &account)
	}
	if err != nil {
		return nil, "", err
	}
	if member.UserID == "" || resolveCurrentUserID(actor) != member.UserID {
		return nil, "", errors.Join(errors.New("demo owner identity mismatch"), closeDatasetSession(actor))
	}
	if pending != nil {
		if member.Role != "OWNER" {
			path := "/api/v1/admin/instance/workspaces/" + url.PathEscape(admin.GetWorkspaceID()) + "/members/" + url.PathEscape(member.UserID)
			if err := teamSeedJSON(admin, "PUT", path, map[string]string{"role": "OWNER"}, nil); err != nil {
				return nil, "", errors.Join(err, closeDatasetSession(actor))
			}
		}
		if err := requireSeedRBACOwner(actor); err != nil {
			return nil, "", errors.Join(err, closeDatasetSession(actor))
		}
		if err := os.Remove(receipt); err != nil {
			return nil, "", errors.Join(err, closeDatasetSession(actor))
		}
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
