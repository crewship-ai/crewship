package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// pageArchiveDeleteLimit is the library's limit for one bulk action.
const pageArchiveDeleteLimit = 200

type pageArchiveDeleteItem struct {
	Page         string `json:"page" yaml:"page"`
	PageID       string `json:"page_id,omitempty" yaml:"page_id,omitempty"`
	PagesVersion int64  `json:"pages_version" yaml:"pages_version"`
	ContentState string `json:"content_state,omitempty" yaml:"content_state,omitempty"`
	ClientLinks  int    `json:"client_links" yaml:"client_links"`
	// Deleted is what happened; a dry run never sets it.
	Deleted bool   `json:"deleted" yaml:"deleted"`
	Error   string `json:"error,omitempty" yaml:"error,omitempty"`
}

func pageDeleteArgs(cmd *cobra.Command, args []string) error {
	archived, _ := cmd.Flags().GetBool("archived")
	dry, _ := cmd.Flags().GetBool("dry-run")
	if !archived {
		if dry {
			return cli.WithExitCode(errors.New("--dry-run needs --archived"), cli.ExitValidation)
		}
		return cobra.ExactArgs(1)(cmd, args)
	}
	if len(args) == 0 || len(args) > pageArchiveDeleteLimit {
		return cli.WithExitCode(fmt.Errorf("name 1 to %d archived pages", pageArchiveDeleteLimit), cli.ExitValidation)
	}
	return nil
}

// runPageArchiveDelete previews every page, asks once, and deletes exactly the
// previewed ones by their immutable id. The server checks each one again.
func runPageArchiveDelete(cmd *cobra.Command, args []string) error {
	client, err := pageClient()
	if err != nil {
		return err
	}
	send := func(ref string, body map[string]any) ([]byte, error) {
		resp, err := client.Post("/api/v1/pages/"+pagePathEscape(ref)+"/archive/delete", body)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		return pageFolderRead(resp)
	}
	dry, _ := cmd.Flags().GetBool("dry-run")
	items, seen := make([]pageArchiveDeleteItem, 0, len(args)), map[string]bool{}
	ready, links := 0, 0
	for _, ref := range args {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		item := pageArchiveDeleteItem{Page: ref}
		raw, err := send(ref, map[string]any{"dry_run": true})
		if err == nil {
			err = json.Unmarshal(raw, &item)
		}
		switch {
		case err != nil:
			item = pageArchiveDeleteItem{Page: ref, Error: err.Error()}
		case item.PageID == "":
			item.Error = "the server sent no page id; nothing was deleted"
		case seen["@"+item.PageID]:
			continue
		default:
			seen["@"+item.PageID] = true
			ready++
			links += item.ClientLinks
		}
		items = append(items, item)
	}
	if !dry && ready > 0 {
		names := make([]string, 0, ready)
		for _, item := range items {
			if item.Error == "" {
				names = append(names, item.Page)
			}
		}
		question := fmt.Sprintf("Permanently delete %d archived page(s) with all versions, data and comments: %s?", ready, strings.Join(names, ", "))
		if links > 0 {
			question += fmt.Sprintf(" %d client link(s) end for good.", links)
		}
		if skipped := len(items) - ready; skipped > 0 {
			question += fmt.Sprintf(" %d page(s) cannot be deleted and are skipped.", skipped)
		}
		if err := confirmAction(cmd, question); err != nil {
			return err
		}
		for i := range items {
			if items[i].Error != "" {
				continue
			}
			if _, err := send("@"+items[i].PageID, map[string]any{"confirm": true, "pages_version": items[i].PagesVersion, "content_state": items[i].ContentState}); err != nil {
				items[i].Error = err.Error()
				continue
			}
			items[i].Deleted = true
		}
	}
	failed := 0
	for _, item := range items {
		if item.Error != "" {
			failed++
		}
	}
	if f := newFormatter(); f.Format != "table" && f.Format != "" {
		if err := f.Machine(map[string]any{"dry_run": dry, "items": items}); err != nil {
			return err
		}
	} else {
		for _, item := range items {
			switch {
			case item.Error != "":
				fmt.Printf("%s: not deleted: %s\n", item.Page, item.Error)
			case item.Deleted:
				fmt.Printf("%s: deleted\n", item.Page)
			default:
				fmt.Printf("%s: would be deleted, %d client link(s) would end\n", item.Page, item.ClientLinks)
			}
		}
	}
	if failed > 0 {
		if dry {
			return fmt.Errorf("%d of %d pages cannot be deleted", failed, len(items))
		}
		return fmt.Errorf("%d of %d pages were not deleted", failed, len(items))
	}
	return nil
}

func init() {
	pageDeleteCmd.Flags().Bool("archived", false, "Delete only pages that are in the archive; takes up to 200 pages, previews each and asks once")
	pageDeleteCmd.Flags().Bool("dry-run", false, "With --archived: show what would be deleted and change nothing")
}
