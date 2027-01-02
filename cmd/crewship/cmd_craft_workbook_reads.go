package main

import (
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func addCraftWorkbookReads(craft *cobra.Command) {
	export := &cobra.Command{Use: "export-workbook <page>", Short: "Save a Sheet as an Excel workbook and report its formula status", Args: cobra.ExactArgs(1), RunE: craftExportWorkbook}
	export.Flags().StringP("output", "o", "", "Destination .xlsx or .xlsm file (replaced on success)")
	export.Flags().String("version", "", "Saved version to export (default latest)")
	_ = export.MarkFlagRequired("output")
	word := &cobra.Command{Use: "export-word <page>", Short: "Save a Word document as a .docx file and report what its import left out", Args: cobra.ExactArgs(1), RunE: craftExportWord}
	word.Flags().StringP("output", "o", "", "Destination .docx file (replaced on success)")
	word.Flags().String("version", "", "Saved version to export (default latest)")
	_ = word.MarkFlagRequired("output")
	operations := &cobra.Command{Use: "operations <page>", Short: "List workbook changes after a saved version", Args: cobra.ExactArgs(1), RunE: craftOperations}
	operations.Flags().String("from", "", "Base version, up to 50 versions behind the latest")
	_ = operations.MarkFlagRequired("from")
	craft.AddCommand(export, word, operations, &cobra.Command{Use: "undo-receipt <page> <operation-id>", Short: "Read the saved result of an undo without changing the Sheet", Args: cobra.ExactArgs(2), RunE: craftUndoReceipt})
}

func craftOperations(cmd *cobra.Command, args []string) error {
	from, _ := cmd.Flags().GetString("from")
	if !craftPositiveVersion(from) {
		return apiValidation("--from requires a positive version number")
	}
	c, token, err := craftReadOnlyAdmission(cmd, args[0])
	if err != nil {
		return err
	}
	r, err := c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document/operations?from=" + from)
	return craftResponseLimit(cmd, r, err, token, craftNativeBytesLimit)
}

func craftUndoReceipt(cmd *cobra.Command, args []string) error {
	if args[1] == "" || len(args[1]) > 300 {
		return apiValidation("operation ID must be 1 to 300 bytes")
	}
	c, err := pageClient()
	if err != nil {
		return err
	}
	c = c.WithContext(cmd.Context())
	hc := *c.HTTPClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.HTTPClient = &hc
	r, err := c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document/undo?operation_id=" + url.QueryEscape(args[1]))
	return craftResponse(cmd, r, err, "")
}

func craftExportWorkbook(cmd *cobra.Command, args []string) error {
	output, _ := cmd.Flags().GetString("output")
	ext := strings.ToLower(filepath.Ext(output))
	if ext != ".xlsx" && ext != ".xlsm" {
		return apiValidation("--output requires an .xlsx or .xlsm file")
	}
	r, version, err := craftDownload(cmd, args[0], "/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/export.xlsx", "workbook")
	if err != nil {
		return err
	}
	defer r.Body.Close()
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return fmt.Errorf("invalid workbook export media type")
	}
	var format string
	switch {
	case strings.EqualFold(media, mooring.WorkbookMediaTypeXLSX):
		format = "xlsx"
	case strings.EqualFold(media, mooring.WorkbookMediaTypeXLSM):
		format = "xlsm"
	default:
		return fmt.Errorf("unexpected workbook export media type")
	}
	if ext != "."+format {
		return fmt.Errorf("this Sheet requires a .%s output file", format)
	}
	saved := r.Header.Get("X-Craft-Version")
	calculation := r.Header.Get("X-Craft-Calculation")
	if !craftPositiveVersion(saved) || version != "" && saved != version {
		return fmt.Errorf("invalid workbook export metadata")
	}
	switch calculation {
	case "current", "pending", "unchecked", "incomplete", "failed":
	default:
		return fmt.Errorf("invalid workbook calculation status")
	}
	n, err := craftSaveDownload(r, output, craftWorkbookLimit, "workbook")
	if err != nil {
		return err
	}
	f := resolvedFormatter(cmd)
	f.Writer = cmd.OutOrStdout()
	return f.Machine(map[string]any{"version": saved, "calculation": calculation, "format": format, "bytes": n})
}

// craftExportWord saves a native Word document as the .docx the Word engine writes.
func craftExportWord(cmd *cobra.Command, args []string) error {
	output, _ := cmd.Flags().GetString("output")
	if strings.ToLower(filepath.Ext(output)) != ".docx" {
		return apiValidation("--output requires a .docx file")
	}
	r, version, err := craftDownload(cmd, args[0], "/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/export.docx", "document")
	if err != nil {
		return err
	}
	defer r.Body.Close()
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(media, docExportFormats["docx"].media) {
		return fmt.Errorf("unexpected document export media type")
	}
	saved := r.Header.Get("X-Craft-Version")
	if !craftPositiveVersion(saved) || version != "" && saved != version {
		return fmt.Errorf("invalid document export metadata")
	}
	// What the import of the original file left out, so this file lacks it too.
	loss := []string{}
	for _, kind := range strings.Split(r.Header.Get("X-Craft-Import-Loss"), ",") {
		switch kind = strings.TrimSpace(kind); kind {
		case "":
		case "table-changes", "extension", "unchecked", "unknown":
			loss = append(loss, kind)
		default:
			return fmt.Errorf("invalid document export metadata")
		}
	}
	n, err := craftSaveDownload(r, output, mooring.MaxWordExportBytes, "document")
	if err != nil {
		return err
	}
	f := resolvedFormatter(cmd)
	f.Writer = cmd.OutOrStdout()
	return f.Machine(map[string]any{"version": saved, "import_loss": loss, "format": "docx", "bytes": n})
}

// craftDownload asks path for one export of a Craft document under a read-only session.
// The caller spells the whole path out, so the route contract test can check it.
// It returns the answer with its body open and the version asked for ("" is the latest).
func craftDownload(cmd *cobra.Command, page, path, what string) (*http.Response, string, error) {
	version, _ := cmd.Flags().GetString("version")
	if cmd.Flags().Changed("version") {
		if !craftPositiveVersion(version) {
			return nil, "", apiValidation("--version requires a positive version number")
		}
		path += "?version=" + version
	}
	c, token, err := craftReadOnlyAdmission(cmd, page)
	if err != nil {
		return nil, "", err
	}
	c.HTTPClient = uploadHTTPClient(c)
	r, err := c.Get(path)
	if err != nil {
		return nil, "", craftTransportError(what + " export request failed")
	}
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		defer r.Body.Close()
		return nil, "", craftHTTPError(r, token)
	}
	if r.StatusCode != http.StatusOK {
		_ = r.Body.Close()
		return nil, "", fmt.Errorf("unexpected %s export HTTP %d", what, r.StatusCode)
	}
	return r, version, nil
}

// craftSaveDownload replaces output only once the whole file has arrived.
func craftSaveDownload(r *http.Response, output string, limit int64, what string) (int64, error) {
	if r.ContentLength == 0 || r.ContentLength > limit {
		return 0, fmt.Errorf("invalid %s export size", what)
	}
	file, err := cli.NewAtomicFile(output)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	n, err := io.Copy(file, io.LimitReader(r.Body, limit+1))
	if err != nil || n == 0 || n > limit || r.ContentLength >= 0 && n != r.ContentLength {
		return 0, fmt.Errorf("cannot transfer %s export", what)
	}
	return n, file.Commit()
}
