package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// maxArtifactFormBytes is a little under what the server accepts in one form.
const maxArtifactFormBytes = 255 << 10

// newArtifactFormCommand fills in a form of an App:
//
//	page artifact form send <slug> <form>   POST …/artifact/forms/{form}
func newArtifactFormCommand() *cobra.Command {
	form := &cobra.Command{Use: "form", Short: "Fill in a form of an App made of blocks (owner or Edit)"}
	send := &cobra.Command{Use: "send <slug> <form>", Args: cobra.ExactArgs(2), Short: "Save one entry; the server checks every answer", RunE: func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt64("version")
		file, _ := cmd.Flags().GetString("file")
		key, _ := cmd.Flags().GetString("key")
		if version < 1 || version > artifacts.MaxDataVersion {
			return fmt.Errorf("--version must be the shared or the latest code version")
		}
		if file == "" || key == "" {
			return errors.New("--file and --key are required")
		}
		values, err := readArtifactFormValues(cmd, file)
		if err != nil {
			return err
		}
		return artifactCLIRequest(cmd, http.MethodPost, "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/forms/"+pagePathEscape(args[1]), map[string]any{"version": version, "key": key, "values": values})
	}}
	send.Example = `  echo '{"house":"Lake","day":"2026-12-20","people":4,"done":true}' \
    | crewship page artifact form send site-visits new-visit --version 3 --key visit-2026-12-20-lake --file -`
	send.Flags().Int64("version", 0, "Shared or latest code version whose form is filled in (required)")
	send.Flags().String("file", "", "JSON object of answers by field name; - reads stdin (required)")
	send.Flags().String("key", "", "16 to 64 letters, digits, _ or -; the same key and answers are saved once (required)")
	form.AddCommand(send)
	return form
}

// readArtifactFormValues reads the answers by field name; - is standard input.
func readArtifactFormValues(cmd *cobra.Command, file string) (map[string]any, error) {
	var reader io.Reader = cmd.InOrStdin()
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		reader = f
	}
	raw, err := io.ReadAll(io.LimitReader(reader, maxArtifactFormBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxArtifactFormBytes {
		return nil, fmt.Errorf("the answers exceed %d KiB", maxArtifactFormBytes>>10)
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, errors.New("the file must hold one JSON object: {\"field\": answer}")
	}
	return values, nil
}

// newArtifactDataDeleteCommand deletes one row: DELETE …/artifact/data/{collection}/{document}.
func newArtifactDataDeleteCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "delete <slug> <collection> <document>", Args: cobra.ExactArgs(3), Short: "Delete one document for good (owner or Edit)", RunE: func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt64("version")
		ifVersion, _ := cmd.Flags().GetInt64("if-version")
		if version < 1 || version > artifacts.MaxDataVersion || ifVersion < 1 || ifVersion > artifacts.MaxDataVersion {
			return errors.New("--version (the latest code version) and --if-version (the document's version) are required")
		}
		return artifactCLIRequest(cmd, http.MethodDelete, "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/data/"+pagePathEscape(args[1])+"/"+pagePathEscape(args[2])+"?version="+strconv.FormatInt(version, 10)+"&if_version="+strconv.FormatInt(ifVersion, 10), nil)
	}}
	cmd.Example = "  crewship page artifact data delete sales-dashboard sales north --version 1 --if-version 1"
	cmd.Flags().Int64("version", 0, "Latest code version, which declares the collection (required)")
	cmd.Flags().Int64("if-version", 0, "Version of the document as you read it (required)")
	return cmd
}
