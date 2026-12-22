package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"

	"github.com/spf13/cobra"
)

func newCraftPresenceCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "presence <page>", Args: cobra.ExactArgs(1), Short: "Show who has a native Word or Sheet open and who edits it (one presence heartbeat)", RunE: func(cmd *cobra.Command, args []string) error {
		id, _ := cmd.Flags().GetString("client")
		if id == "" {
			raw := make([]byte, 8)
			if _, err := rand.Read(raw); err != nil {
				return err
			}
			id = "cli-" + hex.EncodeToString(raw)
		}
		if !docPresenceClient.MatchString(id) {
			return fmt.Errorf("--client must be 8 to 64 letters, digits, - or _")
		}
		body := map[string]any{"client": id}
		if leave, _ := cmd.Flags().GetBool("leave"); leave {
			body["leave"] = true
		}
		c, err := pageClient()
		if err != nil {
			return err
		}
		r, err := c.WithContext(cmd.Context()).Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/presence", body)
		return craftResponse(cmd, r, err, "")
	}}
	cmd.Flags().String("client", "", "Tab id to heartbeat as (8-64 of A-Z a-z 0-9 - _); default: a new random id")
	cmd.Flags().Bool("leave", false, "Remove this tab from the document's presence")
	return cmd
}
