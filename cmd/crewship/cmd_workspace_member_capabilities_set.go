package main

import "github.com/spf13/cobra"

var workspaceMemberCapsSetCmd = &cobra.Command{
	Use:   "set <user-id> <capability> [<capability>...]",
	Short: "Replace a member's capability grants in one request",
	Long: `Replace all individual grants for this workspace member. Omitted
grants are removed. Chat is always included. Specify chat alone to clear
all other grants. The member's role stays the same.`,
	Example: `  crewship workspace member capabilities set ludmila routine.run issue.create -f json
  crewship workspace member capabilities set ludmila chat`,
	Args: cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return patchCaps(args[0], map[string][]string{"set": args[1:]})
	},
}
