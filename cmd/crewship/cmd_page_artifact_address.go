package main

import (
	"github.com/spf13/cobra"
)

// newArtifactAddressCommand manages the short address of an artifact:
//
//	page artifact address show <slug>          GET    …/artifact/address
//	page artifact address set <slug> <name>    PUT    …/artifact/address
//	page artifact address remove <slug>        DELETE …/artifact/address
//	page artifact address open <name>          GET    /api/v1/artifact-addresses/{name}
func newArtifactAddressCommand() *cobra.Command {
	address := &cobra.Command{Use: "address", Short: "Give an artifact a short address, /artifacts/<name> (whoever may share it)"}
	show := &cobra.Command{Use: "show <slug>", Args: cobra.ExactArgs(1), Short: "Read the address and the earlier ones that still open the artifact", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/address", nil)
	}}
	set := &cobra.Command{Use: "set <slug> <name>", Args: cobra.ExactArgs(2), Short: "Set or change the address; the earlier one keeps working", RunE: func(cmd *cobra.Command, args []string) error {
		reassign, _ := cmd.Flags().GetBool("reassign")
		return artifactCLIRequest(cmd, "PUT", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/address", map[string]any{"name": args[1], "reassign": reassign})
	}}
	set.Flags().Bool("reassign", false, "Take a name another artifact of this workspace had (workspace owner or admin)")
	remove := &cobra.Command{Use: "remove <slug>", Args: cobra.ExactArgs(1), Short: "Stop every address of the artifact from opening it", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "DELETE", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/address", nil)
	}}
	open := &cobra.Command{Use: "open <name>", Args: cobra.ExactArgs(1), Short: "Read which artifact an address opens for you", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "GET", "/api/v1/artifact-addresses/"+pagePathEscape(args[0]), nil)
	}}
	address.AddCommand(show, set, remove, open)
	return address
}
