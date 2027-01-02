package main

import (
	"net/url"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// Shared attachments are addressed by attachment ID. They are separate from
// the paths on the crew volume handled by "crew files".
func crewSharedFilesClient(args []string) (*cli.Client, string, error) {
	for _, id := range args {
		if err := validateEntityCLIIdentifier(id); err != nil {
			return nil, "", err
		}
	}
	client, err := requireAuthAndWorkspace()
	if err != nil {
		return nil, "", err
	}
	id, err := resolveCrewID(client, args[0])
	if err != nil {
		return nil, "", err
	}
	return client, id, nil
}

func crewSharedFilesPath(id string) string {
	return "/api/v1/crews/" + url.PathEscape(id) + "/shared-files"
}

func newCrewSharedFilesCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "shared-files",
		Short: "Work with chat attachments shared with a crew",
	}
	list := &cobra.Command{
		Use:   "list <crew>",
		Short: "List shared attachments and document availability",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, id, err := crewSharedFilesClient(args)
			if err != nil {
				return err
			}
			var result map[string]any
			if err := getJSON(client, crewSharedFilesPath(id), &result); err != nil {
				return err
			}
			return resolvedFormatter(cmd).Machine(result)
		},
	}
	get := &cobra.Command{
		Use:   "get <crew> <attachment-id>",
		Short: "Download a shared attachment to a local file",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			output, _ := cmd.Flags().GetString("output")
			if output == "" || output == "-" {
				return apiValidation("--output must name a local file")
			}
			client, id, err := crewSharedFilesClient(args)
			if err != nil {
				return err
			}
			return downloadBoundedFile(client, crewSharedFilesPath(id)+"/"+url.PathEscape(args[1]), output, "shared attachment", 32<<20)
		},
	}
	get.Flags().String("output", "", "Destination file (atomic, owner-only)")
	_ = get.MarkFlagRequired("output")
	document := &cobra.Command{
		Use:   "document <crew> <attachment-id>",
		Short: "Create or retrieve the crew's Sheet for a shared workbook",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if yes, _ := cmd.Flags().GetBool("yes"); !yes {
				return apiValidation("opening a shared file can create a crew document; confirm with --yes")
			}
			client, id, err := crewSharedFilesClient(args)
			if err != nil {
				return err
			}
			// A first open may also return an editor session. Only print document metadata.
			var result struct {
				PageID      string `json:"page_id" yaml:"page_id"`
				Slug        string `json:"slug,omitempty" yaml:"slug,omitempty"`
				Application string `json:"application,omitempty" yaml:"application,omitempty"`
				State       string `json:"state,omitempty" yaml:"state,omitempty"`
			}
			if err := postJSON(client, crewSharedFilesPath(id)+"/"+url.PathEscape(args[1])+"/document", nil, &result); err != nil {
				return err
			}
			return resolvedFormatter(cmd).Machine(result)
		},
	}
	document.Flags().Bool("yes", false, "Allow creation of the crew document on first open")
	root.AddCommand(list, get, document)
	return root
}

func init() { crewCmd.AddCommand(newCrewSharedFilesCommand()) }
