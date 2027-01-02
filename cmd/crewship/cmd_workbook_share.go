package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
)

func newWorkbookShareCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "share <page-slug|@ID>", Args: cobra.ExactArgs(1), Short: "Name a workspace member as an editor of your workbook (revoke with page revoke --user)",
		Long: `Name a workspace member as an editor of your workbook.

A private workbook also needs --publish, which ends its privacy. The command
then prints who can open it, the new editor included, and asks. --yes confirms
exactly what was printed; without a terminal it is required. Public and client
links from before are listed and turned off for good.

If the list changes before the share is done, nothing is shared and the command
fails. Run it again to read the new list.`,
		Example: "  crewship workbook share budget --editor ada@example.com --publish\n  crewship workbook share budget --editor ada@example.com --dry-run",
		RunE:    runWorkbookShare}
	cmd.Flags().String("editor", "", "Workspace member to name as editor, by email or user ID")
	cmd.Flags().Bool("publish", false, "End the private audience: the editor sees and edits the current contents. Workspace owners and admins can read it already; each read is recorded")
	cmd.Flags().Bool("dry-run", false, "Only show who can open the workbook once it is shared")
	cmd.Flags().Bool("yes", false, "Confirm the printed list without asking")
	_ = cmd.MarkFlagRequired("editor")
	return cmd
}

func runWorkbookShare(cmd *cobra.Command, args []string) error {
	if os.Getenv("CREWSHIP_AGENT_TOKEN") != "" {
		return errors.New("human workbook operations require a human credential; use workbook agent for an admitted run")
	}
	editor, _ := cmd.Flags().GetString("editor")
	publish, _ := cmd.Flags().GetBool("publish")
	dry, _ := cmd.Flags().GetBool("dry-run")
	client, err := pageClient()
	if err != nil {
		return err
	}
	path := "/api/v1/pages/" + pagePathEscape(args[0]) + "/workbook/editors"
	send := func(body map[string]any) error {
		response, err := client.Post(path, body)
		if err != nil {
			return err
		}
		return printPageArtifactResponse(cmd, response)
	}
	plain := map[string]any{"editor": editor, "publish": publish}
	if !publish && !dry {
		return send(plain)
	}
	ask := map[string]any{"editor": editor, "publish": publish, "dry_run": true}
	confirm := map[string]any{"editor": editor, "publish": publish, "confirm": true}
	resp, err := client.Post(path, ask)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err = pageCheckError(resp); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 9<<20))
	if err != nil {
		return err
	}
	review := artifactShareReview{workbook: true}
	if err = json.Unmarshal(raw, &review); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	// --yes confirms what was printed, so a list that was not printed is not confirmed.
	if review.EndsPrivate {
		if _, err = fmt.Fprint(cmd.ErrOrStderr(), review); err != nil {
			return fmt.Errorf("nothing was shared; the list could not be printed: %w", err)
		}
	}
	if dry {
		return pageEmitMachine(resolvedFormatter(cmd), raw, "{}")
	}
	if !review.EndsPrivate {
		return send(plain)
	}
	if yes, _ := cmd.Flags().GetBool("yes"); !yes && !confirmInteractive("Share it?") {
		return errors.New("nothing was shared; confirm the list, or pass --yes")
	}
	confirm["review_token"] = review.ReviewToken
	return send(confirm)
}
