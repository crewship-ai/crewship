package main

import (
	"net/http"
	"net/url"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// changedInvite is the answer to sending an invitation again or revoking it.
type changedInvite struct {
	PendingInvite `yaml:",inline"`
	OK            bool `json:"ok,omitempty" yaml:"ok,omitempty"`
}

func init() {
	for _, action := range []string{"reissue", "revoke"} {
		command := &cobra.Command{Use: action + " <invitation-id>", Short: map[string]string{"reissue": "Send a pending invitation again; the earlier link stops working", "revoke": "Revoke a pending invitation without changing memberships"}[action], Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			if err := requireWorkspace(); err != nil {
				return err
			}
			client := newAPIClient()
			path := "/api/v1/workspaces/" + url.PathEscape(client.GetWorkspaceID()) + "/invitations/" + url.PathEscape(args[0])
			var result changedInvite
			var response *http.Response
			var err error
			if action == "reissue" {
				response, err = client.Post(path+"/reissue", nil)
			} else {
				response, err = client.Delete(path)
			}
			if err != nil {
				return err
			}
			defer response.Body.Close()
			if err := cli.CheckError(response); err != nil {
				return err
			}
			if err := cli.ReadJSON(response, &result); err != nil {
				return err
			}
			return resolvedFormatter(cmd).AutoHuman(result, func() {
				if action == "revoke" {
					cli.PrintSuccess("Pending invitation revoked. Existing memberships are unchanged.")
					return
				}
				result.print()
			})
		}}
		if action == "reissue" {
			command.Aliases = []string{"resend"}
		}
		workspaceInviteCmd.AddCommand(command)
	}
}
