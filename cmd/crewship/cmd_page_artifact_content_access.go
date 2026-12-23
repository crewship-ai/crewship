package main

import (
	"net/url"

	"github.com/spf13/cobra"
)

// newArtifactContentAccessCommand shows and ends what agents may add to an App:
//
//	page artifact content-access list <slug>               GET    …/artifact/content-access
//	page artifact content-access remove <slug> <agent-id>  DELETE …/artifact/content-access
//
// Allowing an agent has no command: the server accepts it only from the owner
// signed in to the web, because an agent can hold the token this CLI uses.
func newArtifactContentAccessCommand() *cobra.Command {
	access := &cobra.Command{Use: "content-access", Short: "See and end which agents may add content to an App (owner, or workspace owner or admin)"}
	list := &cobra.Command{Use: "list <slug>", Args: cobra.ExactArgs(1), Short: "List the agents that may add content, and the permissions that ended", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/content-access", nil)
	}}
	remove := &cobra.Command{Use: "remove <slug> <agent-id>", Args: cobra.ExactArgs(2), Short: "End an agent's permission for good; what it added stays", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "DELETE", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/content-access?agent_id="+url.QueryEscape(args[1]), nil)
	}}
	access.AddCommand(list, remove)
	return access
}
