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
	operations := &cobra.Command{Use: "operations <page>", Short: "List workbook changes after a saved version", Args: cobra.ExactArgs(1), RunE: craftOperations}
	operations.Flags().String("from", "", "Base version, up to 50 versions behind the latest")
	_ = operations.MarkFlagRequired("from")
	craft.AddCommand(export, operations, &cobra.Command{Use: "undo-receipt <page> <operation-id>", Short: "Read the saved result of an undo without changing the Sheet", Args: cobra.ExactArgs(2), RunE: craftUndoReceipt})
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
	path := "/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document/export.xlsx"
	version, _ := cmd.Flags().GetString("version")
	if cmd.Flags().Changed("version") {
		if !craftPositiveVersion(version) {
			return apiValidation("--version requires a positive version number")
		}
		path += "?version=" + version
	}
	c, token, err := craftReadOnlyAdmission(cmd, args[0])
	if err != nil {
		return err
	}
	c.HTTPClient = uploadHTTPClient(c)
	r, err := c.Get(path)
	if err != nil {
		return craftTransportError("workbook export request failed")
	}
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		return craftHTTPError(r, token)
	}
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected workbook export HTTP %d", r.StatusCode)
	}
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
	if r.ContentLength == 0 || r.ContentLength > craftWorkbookLimit {
		return fmt.Errorf("invalid workbook export size")
	}
	file, err := cli.NewAtomicFile(output)
	if err != nil {
		return err
	}
	defer file.Close()
	n, err := io.Copy(file, io.LimitReader(r.Body, craftWorkbookLimit+1))
	if err != nil || n == 0 || n > craftWorkbookLimit || r.ContentLength >= 0 && n != r.ContentLength {
		return fmt.Errorf("cannot transfer workbook export")
	}
	if err := file.Commit(); err != nil {
		return err
	}
	f := resolvedFormatter(cmd)
	f.Writer = cmd.OutOrStdout()
	return f.Machine(map[string]any{"version": saved, "calculation": calculation, "format": format, "bytes": n})
}
