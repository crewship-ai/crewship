package main

import (
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// newArtifactDataPhotoCommand adds and removes photos of one document:
//
//	page artifact data photo add <slug> <collection> <document> <file>       POST   …/artifact/data/{collection}/{document}/photos/add
//	page artifact data photo remove <slug> <collection> <document> <sha256>  DELETE …/artifact/data/{collection}/{document}/photos/{sha256}
func newArtifactDataPhotoCommand() *cobra.Command {
	photos := &cobra.Command{Use: "photo", Short: "Add photos from this computer to a document, or remove them (owner or Edit)"}

	add := &cobra.Command{Use: "add <slug> <collection> <document> <file>", Args: cobra.ExactArgs(4), Short: "Add one JPEG, PNG or WebP photo; the server removes its location", RunE: func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt64("version")
		alt, _ := cmd.Flags().GetString("alt")
		if version < 1 || version > artifacts.MaxDataVersion {
			return errors.New("--version must be the latest code version")
		}
		change, err := json.Marshal(map[string]any{"version": version, "alt": alt})
		if err != nil {
			return err
		}
		form, contentType, err := chatMultipartForm(args[3:], false, func(mw *multipart.Writer) { _ = mw.WriteField("change", string(change)) })
		if err != nil {
			return err
		}
		defer form.cleanup()
		client, err := pageClient()
		if err != nil {
			return err
		}
		response, err := postMultipart(cmd.Context(), client, "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/data/"+pagePathEscape(args[1])+"/"+pagePathEscape(args[2])+"/photos/add", contentType, form)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if err := pageCheckError(response); err != nil {
			return err
		}
		row, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		if err != nil {
			return err
		}
		return pageEmitMachine(resolvedFormatter(cmd), row, "{}")
	}}
	add.Example = `  crewship page artifact data photo add novak-garden diary 2026-12-22 ./beds.jpg --version 3 --alt "New beds"`
	add.Flags().Int64("version", 0, "Latest code version, which declares the collection (required)")
	add.Flags().String("alt", "", "What the photo shows, at most 300 characters")

	remove := &cobra.Command{Use: "remove <slug> <collection> <document> <sha256>", Args: cobra.ExactArgs(4), Short: "Remove one photo for good", RunE: func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt64("row-version")
		if version < 1 || version > artifacts.MaxDataVersion {
			return errors.New("--row-version must be the document's version as you read it")
		}
		return artifactCLIRequest(cmd, http.MethodDelete, "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/data/"+pagePathEscape(args[1])+"/"+pagePathEscape(args[2])+"/photos/"+pagePathEscape(args[3])+"?row_version="+strconv.FormatInt(version, 10), nil)
	}}
	remove.Example = "  crewship page artifact data photo remove novak-garden diary 2026-12-22 <sha256> --row-version 4"
	remove.Flags().Int64("row-version", 0, "Version of the document as you read it (required)")
	photos.AddCommand(add, remove)
	return photos
}
