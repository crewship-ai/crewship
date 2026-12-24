package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// `crewship page preview <slug>` reads the small preview a library card draws:
//
//	GET /api/v1/pages/{slug}/preview   page preview <slug>
//
// It asks once. A preview that is still being prepared is an answer, not
// something to wait for.

type pagePreviewJSON struct {
	State   string `json:"state" yaml:"state"`
	Kind    string `json:"kind" yaml:"kind"`
	Version string `json:"version" yaml:"version"`
	Body    *struct {
		Sheet     string     `json:"sheet" yaml:"sheet"`
		Rows      [][]string `json:"rows" yaml:"rows"`
		Truncated bool       `json:"truncated" yaml:"truncated"`
	} `json:"body" yaml:"body"`
}

var pagePreviewCmd = &cobra.Command{
	Use:   "preview <slug>",
	Short: "Show the preview a library card draws: the first cells of a Sheet",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := pageClient()
		if err != nil {
			return err
		}
		resp, err := client.WithContext(cmd.Context()).Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/preview")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		raw, err := pageFolderRead(resp)
		if err != nil {
			return err
		}
		f := newFormatter()
		switch f.Format {
		case "json", "yaml", "ndjson":
			return pageEmitMachine(f, raw, "{}")
		}
		var doc pagePreviewJSON
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		if f.Format == "quiet" {
			fmt.Println(sanitizeTerminal(doc.State))
			return nil
		}
		if doc.State != "ready" || doc.Body == nil {
			fmt.Println(pagePreviewSentence(args[0], doc.State))
			return nil
		}
		if doc.Kind != "sheet" {
			fmt.Printf("The preview of %s, version %s, is not text. --format json returns it.\n", args[0], pagePreviewCell(doc.Version))
			return nil
		}
		fmt.Printf("%s, version %s\n", pagePreviewCell(doc.Body.Sheet), pagePreviewCell(doc.Version))
		if len(doc.Body.Rows) == 0 {
			fmt.Println("The worksheet is empty.")
		} else {
			headers, rows := pagePreviewTable(doc.Body.Rows)
			f.Table(headers, rows)
		}
		if doc.Body.Truncated {
			fmt.Println("The worksheet has more rows or columns.")
		}
		return nil
	},
}

// pagePreviewSentence says why there are no cells to show.
func pagePreviewSentence(slug, state string) string {
	switch state {
	case "pending":
		return fmt.Sprintf("The preview of %s is being prepared. Run the command again in a few seconds.", slug)
	case "unsupported":
		return fmt.Sprintf("There is no preview for %s.", slug)
	case "failed":
		return fmt.Sprintf("The preview of %s could not be prepared from this version.", slug)
	default:
		return fmt.Sprintf("The preview of %s is not available (state %q).", slug, state)
	}
}

// pagePreviewTable labels the cells as the worksheet does: the preview always
// starts at A1.
func pagePreviewTable(cells [][]string) (headers []string, rows [][]string) {
	width := 0
	for _, row := range cells {
		width = max(width, len(row))
	}
	headers = []string{""}
	for column := range width {
		headers = append(headers, string(rune('A'+column%26)))
	}
	for i, row := range cells {
		line := []string{strconv.Itoa(i + 1)}
		for _, cell := range row {
			line = append(line, pagePreviewCell(cell))
		}
		rows = append(rows, line)
	}
	return headers, rows
}

// pagePreviewCell keeps text from a workbook on one line and free of terminal
// control characters.
func pagePreviewCell(s string) string {
	return strings.Join(strings.Fields(sanitizeTerminal(s)), " ")
}

func init() { pageCmd.AddCommand(pagePreviewCmd) }
