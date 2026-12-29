package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/spf13/cobra"
)

func newCraftPresenceCommand() *cobra.Command {
	var id string
	var leave, watch bool
	cmd := &cobra.Command{Use: "presence <page>", Args: cobra.ExactArgs(1), Short: "Show who has a native Word or Sheet open and who edits it", RunE: func(cmd *cobra.Command, args []string) error {
		clientID := id
		if clientID == "" {
			if leave {
				return fmt.Errorf("--leave requires --client")
			}
			raw := make([]byte, 8)
			if _, err := rand.Read(raw); err != nil {
				return err
			}
			clientID = "cli-" + hex.EncodeToString(raw)
		}
		if !docPresenceClient.MatchString(clientID) {
			return fmt.Errorf("--client must be 8 to 64 letters, digits, - or _")
		}
		c, err := pageClient()
		if err != nil {
			return err
		}
		path := "/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/presence"
		heartbeat := func(ctx context.Context, leaving bool) (json.RawMessage, error) {
			body := map[string]any{"client": clientID}
			if leaving {
				body["leave"] = true
			}
			r, err := c.WithContext(ctx).Post(path, body)
			return craftResponseRaw(r, err, "", 64<<10)
		}
		ctx := cmd.Context()
		if watch {
			interrupted, stop := signal.NotifyContext(ctx, os.Interrupt)
			defer stop()
			ctx = interrupted
			defer func() {
				if ctx.Err() != nil {
					cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
					defer cancel()
					_, _ = heartbeat(cleanup, true)
				}
			}()
		}
		for {
			raw, err := heartbeat(ctx, leave)
			if ctx.Err() != nil {
				return cmd.Context().Err()
			}
			if err != nil {
				return err
			}
			if err := craftEmit(cmd, raw, ""); err != nil {
				return err
			}
			if !watch {
				return nil
			}
			var timing struct {
				Interval int64 `json:"interval_ms" yaml:"interval_ms"`
				TTL      int64 `json:"ttl_ms" yaml:"ttl_ms"`
			}
			if json.Unmarshal(raw, &timing) != nil || timing.Interval < 1000 || timing.Interval >= timing.TTL || timing.Interval > 60000 {
				return fmt.Errorf("invalid presence interval")
			}
			select {
			case <-ctx.Done():
				return cmd.Context().Err()
			case <-time.After(time.Duration(timing.Interval) * time.Millisecond):
			}
		}
	}}
	cmd.Flags().StringVar(&id, "client", "", "Tab id to heartbeat as (8-64 of A-Z a-z 0-9 - _); default: a new random id")
	cmd.Flags().BoolVar(&leave, "leave", false, "Remove the tab identified by --client from the document's presence")
	cmd.Flags().BoolVar(&watch, "watch", false, "Keep this tab present and print one update per heartbeat until interrupted")
	cmd.MarkFlagsMutuallyExclusive("leave", "watch")
	return cmd
}
