package main

// crewship agent approval-owner: /api/v1/agents/{agentId}/approval-owner

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

type agentApprovalOwner struct {
	AgentID      string  `json:"agent_id" yaml:"agent_id"`
	CreatorKnown bool    `json:"creator_known" yaml:"creator_known"`
	UserID       *string `json:"user_id" yaml:"user_id"`
	UserName     *string `json:"user_name" yaml:"user_name"`
	UserEmail    *string `json:"user_email" yaml:"user_email"`
	SetByUserID  *string `json:"set_by_user_id" yaml:"set_by_user_id"`
	SetAt        *string `json:"set_at" yaml:"set_at"`
}

func showApprovalOwner(res agentApprovalOwner) error {
	str := func(p *string) string {
		if p == nil || *p == "" {
			return "-"
		}
		return *p
	}
	who := "nobody: requests that need a second approver can only be rejected"
	switch {
	case res.CreatorKnown:
		who = "the person who created the agent"
	case res.UserID != nil:
		who = str(res.UserName) + " <" + str(res.UserEmail) + ">"
	}
	return newFormatter().AutoDetail(res, [][]string{
		{"Agent", res.AgentID}, {"Responsible for approvals", who}, {"Set by", str(res.SetByUserID)}, {"Set at", str(res.SetAt)},
	})
}

// approvalOwnerTarget opens the client and finds the agent.
func approvalOwnerTarget(agent string) (*cli.Client, string, error) {
	client, err := requireAuthAndWorkspace()
	if err != nil {
		return nil, "", err
	}
	agentID, err := resolveAgentID(client, agent)
	if err != nil {
		return nil, "", err
	}
	return client, "/api/v1/agents/" + url.PathEscape(agentID) + "/approval-owner", nil
}

// memberUserID turns an email address into the user id of a member. Anything
// else is sent as it is and the server decides.
func memberUserID(client *cli.Client, who string) (string, error) {
	if !strings.Contains(who, "@") {
		return who, nil
	}
	var members []workspaceMemberRow
	if err := getJSON(client, "/api/v1/workspaces/"+url.PathEscape(client.GetWorkspaceID())+"/members", &members); err != nil {
		return "", err
	}
	for _, m := range members {
		if strings.EqualFold(m.email(), who) {
			return m.UserID, nil
		}
	}
	return "", fmt.Errorf("no member of this workspace has the address %q", who)
}

var agentApprovalOwnerCmd = &cobra.Command{
	Use:   "approval-owner",
	Short: "Show or set who is responsible for an agent's approvals",
	Long: `Where a second approver is required, whoever answers for an agent may not approve
the credentials it asks for. That is the person who created the agent. For an agent
without a recorded creator an Owner or Admin sets the person here.

It gives them no right to the agent. It applies to requests made from then on: a
request that was already waiting has to be rejected and asked for again.`,
}

var agentApprovalOwnerGetCmd = &cobra.Command{
	Use: "get <agent-slug-or-id>", Short: "Show who is responsible for the agent's approvals",
	Args: cobra.ExactArgs(1), ValidArgsFunction: completeAgentSlug,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, path, err := approvalOwnerTarget(args[0])
		if err != nil {
			return err
		}
		var res agentApprovalOwner
		if err := getJSON(client, path, &res); err != nil {
			return err
		}
		return showApprovalOwner(res)
	},
}

var agentApprovalOwnerSetCmd = &cobra.Command{
	Use: "set <agent-slug-or-id> <email-or-user-id>", Short: "Set who is responsible for the agent's approvals (Owner or Admin)",
	Args: cobra.ExactArgs(2), ValidArgsFunction: completeAgentSlug,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, path, err := approvalOwnerTarget(args[0])
		if err != nil {
			return err
		}
		userID, err := memberUserID(client, args[1])
		if err != nil {
			return err
		}
		var res agentApprovalOwner
		if err := putJSON(client, path, map[string]string{"user_id": userID}, &res); err != nil {
			return err
		}
		return showApprovalOwner(res)
	},
}

var agentApprovalOwnerClearCmd = &cobra.Command{
	Use: "clear <agent-slug-or-id>", Short: "Remove the person responsible for the agent's approvals (Owner or Admin)",
	Args: cobra.ExactArgs(1), ValidArgsFunction: completeAgentSlug,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, path, err := approvalOwnerTarget(args[0])
		if err != nil {
			return err
		}
		if err := deleteJSON(client, path); err != nil {
			return err
		}
		cli.PrintSuccess("Nobody is set as responsible for the agent's approvals.")
		return nil
	},
}

func init() {
	agentApprovalOwnerCmd.AddCommand(agentApprovalOwnerGetCmd, agentApprovalOwnerSetCmd, agentApprovalOwnerClearCmd)
	agentCmd.AddCommand(agentApprovalOwnerCmd)
}
