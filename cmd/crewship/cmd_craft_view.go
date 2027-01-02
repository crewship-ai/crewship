package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// craftViewLimit is above the largest file a document may hold.
const craftViewLimit = 64 << 20

// craftView says whether a PDF or drawing can be read without its editor, and
// with --output saves that PDF. The server picks the version for this person
// and checks the page again for the bytes.
func craftView(cmd *cobra.Command, args []string) error {
	output, _ := cmd.Flags().GetString("output")
	if cmd.Flags().Changed("output") && output == "" {
		return cli.WithExitCode(fmt.Errorf("output must be a file path or -"), cli.ExitValidation)
	}
	client, err := pageClient()
	if err != nil {
		return err
	}
	client = client.WithContext(cmd.Context())
	httpClient := *client.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.HTTPClient = &httpClient
	path := "/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/view"
	response, err := client.Get(path)
	if output == "" {
		return craftResponseLimit(cmd, response, err, "", craftNativeJSONLimit)
	}
	raw, err := craftResponseRaw(response, err, "", craftNativeJSONLimit)
	if err != nil {
		return err
	}
	var view struct {
		State string `json:"state" yaml:"state"`
		PDF   string `json:"pdf" yaml:"pdf"`
	}
	if json.Unmarshal(raw, &view) != nil {
		return fmt.Errorf("invalid document view response")
	}
	switch {
	case view.State == "pending":
		return fmt.Errorf("the PDF is still being prepared; run this again in a moment")
	case view.State != "ready":
		return fmt.Errorf("this document has no PDF to read; open it in its editor")
	case !craftDocumentDigest(view.PDF):
		return fmt.Errorf("invalid document view response")
	}
	response, err = client.Get(path + "?pdf=" + view.PDF)
	if err != nil {
		return craftTransportError("document view request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return craftHTTPError(response, "")
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, craftViewLimit+1))
	if err != nil || len(content) > craftViewLimit {
		return fmt.Errorf("cannot read the PDF")
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != view.PDF {
		return fmt.Errorf("the PDF arrived damaged; run this again")
	}
	if output == "-" {
		_, err = cmd.OutOrStdout().Write(content)
		return err
	}
	return craftWritePrivateFile(output, content)
}
