package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/spf13/cobra"
)

const craftNativeJSONLimit = 45 << 20
const craftNativeBytesLimit = 32 << 20

type craftDocumentSnapshot struct {
	WorkspaceID    string `json:"workspaceId" yaml:"workspaceId"`
	PageID         string `json:"pageId" yaml:"pageId"`
	ApplicationID  string `json:"applicationId" yaml:"applicationId"`
	EnginePin      string `json:"enginePin" yaml:"enginePin"`
	SessionID      string `json:"sessionId" yaml:"sessionId"`
	Generation     string `json:"generation" yaml:"generation"`
	BaseVersion    string `json:"baseVersion" yaml:"baseVersion"`
	EditorRevision string `json:"editorRevision,omitempty" yaml:"editorRevision,omitempty"`
	ContentHash    string `json:"contentHash,omitempty" yaml:"contentHash,omitempty"`
	Bytes          []byte `json:"bytes,omitempty" yaml:"bytes,omitempty"`
	TargetVersion  string `json:"targetVersion,omitempty" yaml:"targetVersion,omitempty"`
	AttemptID      string `json:"attemptId,omitempty" yaml:"attemptId,omitempty"`
}

// craftAttemptID is the server's opaque attempt format: 8 to 64 of [A-Za-z0-9_-].
func craftAttemptID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func craftPositiveVersion(raw string) bool {
	n, e := strconv.ParseInt(raw, 10, 64)
	return e == nil && n > 0 && strconv.FormatInt(n, 10) == raw
}
func craftDocumentDigest(raw string) bool {
	if len(raw) != 64 || strings.ToLower(raw) != raw {
		return false
	}
	_, err := hex.DecodeString(raw)
	return err == nil
}
func craftDocumentMutation(action string) bool {
	return action == "share" || action == "save" || action == "import" || action == "restore" || action == "reconcile"
}
func craftKnownApplication(id string) bool { _, ok := craftapps.Lookup(id); return ok }
func craftValidateDocumentAction(a craftAction, session string) error {
	s := a.Snapshot
	if s == nil || s.SessionID != session || !craftPositiveVersion(s.Generation) || !craftPositiveVersion(s.BaseVersion) || !craftDocumentDigest(s.EnginePin) || !craftKnownApplication(s.ApplicationID) || len(s.Bytes) > craftNativeBytesLimit {
		return fmt.Errorf("invalid native snapshot binding")
	}
	for _, id := range []string{s.WorkspaceID, s.PageID, s.SessionID} {
		if id == "" || len(id) > 256 || strings.ContainsRune(id, 0) {
			return fmt.Errorf("invalid native snapshot binding")
		}
	}
	if s.AttemptID != "" && (a.Action == "share" || a.Action == "restore" || !craftAttemptID(s.AttemptID)) {
		return fmt.Errorf("attemptId belongs on save, import or reconcile: 8 to 64 of A-Z a-z 0-9 - _")
	}
	if a.Action == "share" {
		if !craftPositiveVersion(s.TargetVersion) || len(s.Bytes) != 0 || s.EditorRevision != "" || s.ContentHash != "" {
			return fmt.Errorf("share requires an existing version selection without snapshot content")
		}
		return nil
	}
	if a.Action == "restore" {
		if !craftPositiveVersion(s.TargetVersion) {
			return fmt.Errorf("invalid native restore target")
		}
		return nil
	}
	if s.EditorRevision == "" || len(s.EditorRevision) > 256 || strings.ContainsRune(s.EditorRevision, 0) || !strings.HasPrefix(s.ContentHash, "sha256:") || !craftDocumentDigest(strings.TrimPrefix(s.ContentHash, "sha256:")) {
		return fmt.Errorf("invalid native snapshot binding")
	}
	if (a.Action == "save" || a.Action == "import") && len(s.Bytes) == 0 {
		return fmt.Errorf("native snapshot bytes required")
	}
	return nil
}

// The ordinary preview command has no editor admission or lease. Missing shared
// content is an error, never a fallback to the private latest document.
func craftPreview(cmd *cobra.Command, args []string) error {
	client, err := pageClient()
	if err != nil {
		return err
	}
	client = client.WithContext(cmd.Context())
	// An HTTP redirect cannot replace the explicit shared selector with latest.
	httpClient := *client.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.HTTPClient = &httpClient
	response, err := client.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/preview")
	return craftResponseLimit(cmd, response, err, "", craftNativeJSONLimit)
}

// Only existing-version selection fields travel to the share endpoint. The
// private X-Craft-Session remains bound to this connect process's client.
type craftShareSelection struct {
	WorkspaceID   string `json:"workspaceId" yaml:"workspaceId"`
	PageID        string `json:"pageId" yaml:"pageId"`
	ApplicationID string `json:"applicationId" yaml:"applicationId"`
	EnginePin     string `json:"enginePin" yaml:"enginePin"`
	SessionID     string `json:"sessionId" yaml:"sessionId"`
	Generation    string `json:"generation" yaml:"generation"`
	BaseVersion   string `json:"baseVersion" yaml:"baseVersion"`
	TargetVersion string `json:"targetVersion" yaml:"targetVersion"`
}

// craftNativeVersionsLimit bounds one history listing (the server returns at
// most 200 entries, metadata only).
const craftNativeVersionsLimit = 1 << 20

// craftReadOnlyAdmission opens one process-local native admission for a
// read-only command. It never acquires a lease and never prints the token.
func craftReadOnlyAdmission(cmd *cobra.Command, page string) (*cli.Client, string, error) {
	c, e := pageClient()
	if e != nil {
		return nil, "", e
	}
	return craftReadAdmission(c.WithContext(cmd.Context()), page)
}

func craftReadAdmission(c *cli.Client, page string) (*cli.Client, string, error) {
	httpClient := *c.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.HTTPClient = &httpClient
	r, e := c.Post("/api/v1/pages/"+pagePathEscape(page)+"/craft/sessions", struct{}{})
	if e != nil {
		return nil, "", craftTransportError("native session request failed")
	}
	defer r.Body.Close()
	if r.StatusCode != 201 {
		if r.StatusCode < 200 || r.StatusCode >= 300 {
			return nil, "", craftHTTPError(r, "")
		}
		return nil, "", fmt.Errorf("native session HTTP %d", r.StatusCode)
	}
	raw, e := craftReadJSON(r.Body)
	if e != nil {
		return nil, "", e
	}
	var admission struct {
		Token string `json:"session_token" yaml:"session_token"`
		ID    string `json:"session_id" yaml:"session_id"`
	}
	if e = json.Unmarshal(raw, &admission); e != nil || !craftDocumentDigest(admission.Token) || admission.ID == "" || admission.ID == admission.Token {
		return nil, "", fmt.Errorf("invalid native session response")
	}
	return c.WithHeader("X-Craft-Session", admission.Token), admission.Token, nil
}

// craftVersions opens one process-local native admission, reads the version
// list under it and exits. It never acquires a lease and never writes; the
// private session token is never printed.
func craftVersions(cmd *cobra.Command, args []string) error {
	c, token, e := craftReadOnlyAdmission(cmd, args[0])
	if e != nil {
		return e
	}
	response, e := c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document/versions")
	return craftResponseLimit(cmd, response, e, token, craftNativeVersionsLimit)
}

// craftVersion reads the bytes of one saved native version under the same
// read-only admission (the authorized diagnostic read). With --output the
// decoded document is written to that file ("-" for stdout) and only the
// metadata is printed; otherwise the response, bytes in base64, is printed.
func craftVersion(cmd *cobra.Command, args []string) error {
	if _, e := strconv.ParseInt(args[1], 10, 64); e != nil || strings.HasPrefix(args[1], "0") || strings.HasPrefix(args[1], "-") || strings.HasPrefix(args[1], "+") {
		return cli.WithExitCode(fmt.Errorf("version must be a positive integer"), cli.ExitValidation)
	}
	output, _ := cmd.Flags().GetString("output")
	c, token, e := craftReadOnlyAdmission(cmd, args[0])
	if e != nil {
		return e
	}
	if output != "" {
		c = c.WithHeader("Accept", craftWorkbookMedia)
		c.HTTPClient = uploadHTTPClient(c)
	}
	response, e := c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document/versions/" + args[1])
	if output == "" {
		return craftResponseLimit(cmd, response, e, token, craftNativeJSONLimit)
	}
	if e != nil {
		return craftTransportError("native request failed")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return craftHTTPError(response, token)
	}
	if media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type")); media == craftWorkbookMedia {
		return craftWorkbookVersion(cmd, response, args[1], output, token)
	}
	raw, e := craftReadJSONLimit(response.Body, craftNativeJSONLimit)
	if e != nil {
		return e
	}
	var document map[string]json.RawMessage
	var content []byte
	if e = json.Unmarshal(raw, &document); e != nil || json.Unmarshal(document["bytes"], &content) != nil || len(content) == 0 || len(content) > craftNativeBytesLimit {
		return fmt.Errorf("invalid native version response")
	}
	if output == "-" {
		_, e = cmd.OutOrStdout().Write(content)
		return e
	}
	if e = craftWritePrivateFile(output, content); e != nil {
		return e
	}
	delete(document, "bytes")
	meta, e := json.Marshal(document)
	if e != nil {
		return e
	}
	return craftEmit(cmd, meta, token)
}

// craftCalculation reads the state of a Sheet's formula results and, with
// --retry, asks to calculate the version it just read again. A digitally signed
// one is calculated with --calculate-signed. A decision to go on
// without them belongs to one editor, so craft connect takes it.
func craftCalculation(cmd *cobra.Command, args []string) error {
	retry, _ := cmd.Flags().GetBool("retry")
	signed, _ := cmd.Flags().GetBool("calculate-signed")
	action := ""
	switch {
	case retry && signed:
		return cli.WithExitCode(fmt.Errorf("use --retry or --calculate-signed, not both"), cli.ExitValidation)
	case retry:
		action = "retry"
	case signed:
		action = "calculate_signed"
	}
	c, token, err := craftReadOnlyAdmission(cmd, args[0])
	if err != nil {
		return err
	}
	response, err := c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document/calculation")
	if err != nil || action == "" || response.StatusCode != http.StatusOK {
		return craftResponse(cmd, response, err, token)
	}
	defer response.Body.Close()
	raw, err := craftReadJSON(response.Body)
	if err != nil {
		return err
	}
	var state struct {
		Version string `json:"version" yaml:"version"`
	}
	if json.Unmarshal(raw, &state) != nil || !craftPositiveVersion(state.Version) {
		return fmt.Errorf("invalid Sheet calculation response")
	}
	response, err = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/calculation", map[string]string{"action": action, "version": state.Version})
	return craftResponse(cmd, response, err, token)
}

func craftOriginalWorkbook(cmd *cobra.Command, args []string) error {
	output, _ := cmd.Flags().GetString("output")
	if output == "" {
		return cli.WithExitCode(fmt.Errorf("output must be a file path or -"), cli.ExitValidation)
	}
	c, token, err := craftReadOnlyAdmission(cmd, args[0])
	if err != nil {
		return err
	}
	response, err := c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document/original-workbook")
	if err != nil {
		return craftTransportError("original Sheet request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return craftHTTPError(response, token)
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, craftNativeBytesLimit+1))
	if err != nil || len(content) > craftNativeBytesLimit || !json.Valid(content) {
		return fmt.Errorf("invalid original Sheet response")
	}
	if output == "-" {
		_, err = cmd.OutOrStdout().Write(content)
		return err
	}
	return craftWritePrivateFile(output, content)
}

// craftWritePrivateFile writes private document bytes to path as a new 0600
// file: a temporary file created 0600 in the same directory is renamed over
// the target, like `api request --output`. An existing file never keeps its
// old (possibly world-readable) mode, a symlink at path is replaced rather
// than followed, and an interrupted write leaves the previous file intact.
func craftWritePrivateFile(path string, content []byte) error {
	file, err := cli.NewAtomicFile(path)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer file.Close()
	if _, err = file.Write(content); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err = file.Commit(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
