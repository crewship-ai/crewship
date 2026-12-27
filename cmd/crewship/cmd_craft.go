package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// Native HUMAN sessions are process-local. Nothing stores or prints their bearer.
func init() { rootCmd.AddCommand(newCraftCommand()) }
func newCraftCommand() *cobra.Command {
	craft := &cobra.Command{Use: "craft", Short: "Use a native document's human edit session"}
	craft.AddCommand(&cobra.Command{Use: "availability <page>", Args: cobra.ExactArgs(1), Short: "Show whether you can open and edit this document and give the reason for refusal when available", RunE: func(cmd *cobra.Command, args []string) error {
		c, e := pageClient()
		if e != nil {
			return e
		}
		r, e := c.WithContext(cmd.Context()).Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/availability")
		return craftResponse(cmd, r, e, "")
	}})
	access := &cobra.Command{Use: "agent-access <page>", Args: cobra.ExactArgs(1), Short: "Say whether the agent of your private chat may change this document, and why not; --edits off for one it created", RunE: func(cmd *cobra.Command, args []string) error {
		chat, _ := cmd.Flags().GetString("chat")
		edits, _ := cmd.Flags().GetString("edits")
		if cmd.Flags().Changed("edits") && edits != "off" {
			return fmt.Errorf("--edits takes only off; turn the agent's edits back on in the browser")
		}
		c, e := pageClient()
		if e != nil {
			return e
		}
		if edits != "" {
			r, e := c.WithContext(cmd.Context()).Put("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/agent-access", map[string]any{"chat_id": chat, "allowed": false})
			return craftResponse(cmd, r, e, "")
		}
		r, e := c.WithContext(cmd.Context()).Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/agent-access?chat_id=" + url.QueryEscape(chat))
		return craftResponse(cmd, r, e, "")
	}}
	access.Flags().String("chat", "", "Your private chat with the agent")
	access.Flags().String("edits", "", "off: stop the agent changing a document it created in this chat (owner only); back on only in the browser")
	_ = access.MarkFlagRequired("chat")
	craft.AddCommand(access)
	craft.AddCommand(&cobra.Command{Use: "preview <page>", Args: cobra.ExactArgs(1), Short: "Read only the published native preview without opening an editor session", RunE: craftPreview})
	craft.AddCommand(&cobra.Command{Use: "versions <page>", Args: cobra.ExactArgs(1), Short: "List saved native versions, newest first; read-only (restore through connect)", RunE: craftVersions})
	version := &cobra.Command{Use: "version <page> <version>", Args: cobra.ExactArgs(2), Short: "Read one saved native version's bytes, read-only (preview or diagnose; restore through connect)", RunE: craftVersion}
	version.Flags().StringP("output", "o", "", "Write the decoded native document to this file (- for stdout) and print only its metadata")
	craft.AddCommand(version)
	view := &cobra.Command{Use: "view <page>", Args: cobra.ExactArgs(1), Short: "Read a PDF or drawing as a PDF without opening an editor session", RunE: craftView}
	view.Flags().String("output", "", "Save the PDF to this file (- for standard output)")
	craft.AddCommand(view)
	original := &cobra.Command{Use: "original-workbook <page>", Args: cobra.ExactArgs(1), Short: "Download a legacy Sheet's original JSON", RunE: craftOriginalWorkbook}
	original.Flags().StringP("output", "o", "-", "Write the original bytes to a private file or - for stdout")
	craft.AddCommand(original)
	addCraftWorkbookReads(craft)
	calculation := &cobra.Command{Use: "calculation <page>", Args: cobra.ExactArgs(1), Short: "Say whether a Sheet's formula results can be used; calculate again after a failure", RunE: craftCalculation}
	calculation.Flags().Bool("retry", false, "Calculate the Sheet again after a failure")
	calculation.Flags().Bool("calculate-signed", false, "Calculate a digitally signed Sheet; the new version no longer matches the signature")
	craft.AddCommand(calculation)
	craft.AddCommand(&cobra.Command{Use: "connect <page>", Args: cobra.ExactArgs(1), Short: "Read bounded NDJSON actions; watch keeps the lease stream alive", Long: "Read bounded NDJSON actions; watch keeps the lease stream alive.\n\nThe first row has the session_id and page_id a snapshot takes. When an action fails, the command ends and gives the edit lease back.\n\nThe share action needs the page's owner: Edit rights or a workspace role exit 4. Each lease row says so in can_share.\n\nA Sheet with formulas Crewship cannot calculate: calculation says which, edit-anyway and share-anyway accept that for the version you name. Both hold only in this connection.\n\nA Sheet that could not be calculated cannot be edited, but an earlier version can be restored: acquire with purpose restore, then restore.\n\nFor Sheets, undo takes operation_id and the generation held by this session. If the undo response is lost, do not repeat the POST blindly. Check the result with the same operation_id using crewship craft undo-receipt <page> <operation-id>.\n\nmigrate-workbook reads an older Sheet, converts it if needed and reads it again. Plain read never converts. Neither undo nor restore can reverse the format conversion. After conversion, you can still download the exact original JSON with crewship craft original-workbook <page> --output FILE.", RunE: craftConnect})
	initialize := &cobra.Command{Use: "initialize <page>", Args: cobra.ExactArgs(1), Short: "Initialize an existing empty owned Page as native Word or Sheet; keep its admission in this process", RunE: craftInitialize}
	initialize.Flags().String("application", "word", `Application to create: "word" or "sheet"`)
	initialize.Flags().String("file", "", "Word native JSON or Sheet workbook (.xlsx/.xlsm), or - for stdin")
	_ = initialize.MarkFlagRequired("file")
	craft.AddCommand(initialize)
	imp := &cobra.Command{Use: "import <page>", Args: cobra.ExactArgs(1), Short: "Import an .xlsx workbook into an existing empty owned Page as a native Sheet", RunE: craftImport}
	imp.Flags().String("file", "", "The .xlsx workbook to import (never modified)")
	imp.Flags().Duration("wait", 10*time.Minute, "How long to wait for the conversion")
	_ = imp.MarkFlagRequired("file")
	craft.AddCommand(imp)
	craft.AddCommand(newCraftAgentTaskCommand())
	craft.AddCommand(newCraftPresenceCommand())
	return craft
}

var craftUndoOperationID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,300}$`)

type craftAction struct {
	OperationID string                 `json:"operation_id,omitempty" yaml:"operation_id,omitempty"`
	Action      string                 `json:"action" yaml:"action"`
	Generation  string                 `json:"generation,omitempty" yaml:"generation,omitempty"`
	RequestID   string                 `json:"request_id,omitempty" yaml:"request_id,omitempty"`
	Purpose     string                 `json:"purpose,omitempty" yaml:"purpose,omitempty"`
	ProposalID  string                 `json:"proposal_id,omitempty" yaml:"proposal_id,omitempty"`
	Version     string                 `json:"version,omitempty" yaml:"version,omitempty"`
	Snapshot    *craftDocumentSnapshot `json:"snapshot,omitempty" yaml:"snapshot,omitempty"`
}

func craftConnect(cmd *cobra.Command, args []string) error {
	c, e := pageClient()
	if e != nil {
		return e
	}
	c = c.WithContext(cmd.Context())
	r, e := c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/sessions", struct{}{})
	if e != nil {
		return craftTransportError("native session request failed")
	}
	defer r.Body.Close()
	if r.StatusCode != 201 {
		if r.StatusCode < 200 || r.StatusCode >= 300 {
			return craftHTTPError(r, "")
		}
		return fmt.Errorf("native session HTTP %d", r.StatusCode)
	}
	return craftUseAdmission(cmd, args, c, r, "")
}

// craftUseAdmission runs the action loop on a new admission. A nonempty
// initialized names the application that craft initialize asked for.
func craftUseAdmission(cmd *cobra.Command, args []string, c *cli.Client, r *http.Response, initialized string) error {
	raw, e := craftReadJSON(r.Body)
	if e != nil {
		return e
	}
	var admission struct {
		Token       string `json:"session_token" yaml:"session_token"`
		ID          string `json:"session_id" yaml:"session_id"`
		Application string `json:"application_id" yaml:"application_id"`
		Page        string `json:"page_id" yaml:"page_id"`
		Generation  string `json:"generation" yaml:"generation"`
		Version     string `json:"version" yaml:"version"`
	}
	if e = json.Unmarshal(raw, &admission); e != nil || len(admission.Token) != 64 || admission.ID == "" || admission.ID == admission.Token {
		return fmt.Errorf("invalid native session response")
	}
	decoded, err := hex.DecodeString(admission.Token)
	if err != nil || len(decoded) != 32 || strings.ToLower(admission.Token) != admission.Token {
		return fmt.Errorf("invalid native session response")
	}
	token := admission.Token
	c = c.WithHeader("X-Craft-Session", token)
	// The scoped connection is a one-attempt transport. A same-origin307/308
	// must not replay a native mutation with its private admission header.
	httpClient := *c.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.HTTPClient = &httpClient
	fields := map[string]string{"session_id": admission.ID}
	if admission.Page != "" {
		fields["page_id"] = admission.Page
	}
	if admission.Application != "" {
		fields["application_id"] = admission.Application
	}
	// held is the generation of this session's edit lease, "" without one.
	held := ""
	if initialized != "" {
		if !craftPositiveVersion(admission.Generation) || admission.Version != "1" || admission.Application != initialized || admission.Page == "" {
			return fmt.Errorf("invalid native initialization response")
		}
		held = admission.Generation
		fields["generation"] = admission.Generation
		fields["version"] = admission.Version
	}
	public, _ := json.Marshal(fields)
	if e = craftEmit(cmd, public, token); e == nil {
		e = craftActions(cmd, args, c, admission.ID, token, admission.Application, &held)
	}
	if e != nil && held != "" {
		// Nobody can use the lease once this process and its session end.
		craftGiveBack(cmd, c, args[0], held)
	}
	return e
}

// craftActions reads and runs the actions; held follows the session's lease.
func craftActions(cmd *cobra.Command, args []string, c *cli.Client, sessionID, token, application string, held *string) error {
	var r *http.Response
	var e error
	scanner := bufio.NewScanner(cmd.InOrStdin())
	scanner.Buffer(make([]byte, 1024), craftNativeJSONLimit)
	for n := 0; scanner.Scan(); n++ {
		if n >= 4096 {
			return fmt.Errorf("native action limit exceeded")
		}
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var a craftAction
		d := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
		d.DisallowUnknownFields()
		if e = d.Decode(&a); e != nil {
			return fmt.Errorf("invalid native action")
		}
		var extra any
		if d.Decode(&extra) != io.EOF {
			return fmt.Errorf("invalid native action")
		}
		if a.Action == "undo" {
			if application != "gridcraft" || !craftUndoOperationID.MatchString(a.OperationID) || a.RequestID != "" {
				return fmt.Errorf("undo requires a Sheet and a valid operation_id")
			}
			if !craftPositiveVersion(a.Generation) || a.Generation != *held {
				return fmt.Errorf("undo requires the current edit generation held by this session")
			}
		} else if a.OperationID != "" {
			return fmt.Errorf("operation_id is only valid for undo")
		}
		if a.Action == "migrate-workbook" && (application != "gridcraft" || a.Generation != "" || a.RequestID != "") {
			return fmt.Errorf("migrate-workbook requires a Sheet and takes no additional fields")
		}
		if craftDocumentMutation(a.Action) {
			if e = craftValidateDocumentAction(a, sessionID); e != nil {
				return e
			}
		} else if a.Snapshot != nil || len(scanner.Bytes()) > 16<<10 {
			return fmt.Errorf("invalid or oversized native action")
		}
		if a.Action == "proposal" || a.Action == "accept-proposal" || a.Action == "reject-proposal" {
			if !craftProposalID(a.ProposalID) {
				return fmt.Errorf("invalid proposal_id")
			}
		} else if a.ProposalID != "" {
			return fmt.Errorf("invalid native action")
		}
		if decides := a.Action == "edit-anyway" || a.Action == "share-anyway"; decides != (a.Version != "") || decides && !craftPositiveVersion(a.Version) {
			return fmt.Errorf("invalid native version")
		}
		if a.Action == "renew" || a.Action == "release" || a.Action == "handoff" || a.Action == "accept-proposal" {
			v, err := strconv.ParseInt(a.Generation, 10, 64)
			if err != nil || v < 1 || strconv.FormatInt(v, 10) != a.Generation {
				return fmt.Errorf("invalid native generation")
			}
		}
		body := map[string]string{}
		if a.Generation != "" {
			body["generation"] = a.Generation
		}
		if a.RequestID != "" {
			body["request_id"] = a.RequestID
		}
		if a.Purpose != "" {
			if a.Purpose != "restore" || a.Action != "acquire" && a.Action != "acquire-explicit" {
				return fmt.Errorf("invalid native action")
			}
			body["purpose"] = a.Purpose
		}
		switch a.Action {
		case "undo":
			r, e = c.WithHeader("X-Craft-Generation", a.Generation).Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/undo", map[string]string{"operation_id": a.OperationID})
		case "read", "migrate-workbook":
			r, e = c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document")
		case "save":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/save", a.Snapshot)
		case "import":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/import", a.Snapshot)
		case "share":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/share", craftShareSelection{a.Snapshot.WorkspaceID, a.Snapshot.PageID, a.Snapshot.ApplicationID, a.Snapshot.EnginePin, a.Snapshot.SessionID, a.Snapshot.Generation, a.Snapshot.BaseVersion, a.Snapshot.TargetVersion})
		case "restore":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/restore", a.Snapshot)
		case "reconcile":
			// Reconcile asks by hash; the server reads no document bytes (and caps the body at 16 MiB).
			ask := *a.Snapshot
			ask.Bytes = nil
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/reconcile", &ask)
		case "versions":
			r, e = c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document/versions")
		case "status":
			r, e = c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/lease")
		case "acquire":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/lease", body)
		case "acquire-explicit":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/lease/acquire", body)
		case "renew":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/lease/renew", body)
		case "release":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/lease/release", body)
		case "request-handoff":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/lease/request-handoff", body)
		case "handoff":
			if a.RequestID == "" {
				return fmt.Errorf("handoff requires request_id")
			}
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/lease/handoff", body)
		case "reauthorize":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/sessions/reauthorize", struct{}{})
		case "end-session":
			// Ends this connection's own session; the lease is not released.
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/sessions/end", nil)
			raw, e := craftResponseRaw(r, e, token, 64<<10)
			if e != nil {
				return e
			}
			return craftEmit(cmd, raw, token)
		case "proposals":
			r, e = c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/proposals")
		case "proposal":
			r, e = c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/proposals/" + a.ProposalID)
		case "accept-proposal":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/proposals/"+a.ProposalID+"/accept", map[string]string{"sessionId": sessionID, "generation": a.Generation})
		case "reject-proposal":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/proposals/"+a.ProposalID+"/reject", struct{}{})
		case "calculation":
			r, e = c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document/calculation")
		case "edit-anyway", "share-anyway":
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/calculation", map[string]string{"action": strings.ReplaceAll(a.Action, "-", "_"), "version": a.Version})
		case "watch":
			return craftWatch(cmd, c, args[0], token)
		default:
			return fmt.Errorf("unknown native action")
		}
		limit := int64(64 << 10)
		if a.Action == "read" || a.Action == "migrate-workbook" || a.Action == "proposal" {
			limit = craftNativeJSONLimit
		} else if a.Action == "versions" {
			limit = craftNativeVersionsLimit
		}
		raw, e := craftResponseRaw(r, e, token, limit)
		// The conversion is opt-in. Only an explicit legacy response permits
		// one conversion and a single fresh read in the same human session.
		var conflict *cli.APIError
		if a.Action == "migrate-workbook" && errors.As(e, &conflict) && conflict.Status == http.StatusConflict && conflict.Extensions["code"] == "legacy_workbook" {
			r, e = c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/document/migrate-workbook", nil)
			if _, err := craftResponseRaw(r, e, token, 64<<10); err != nil {
				return err
			}
			r, e = c.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/craft/document")
			raw, e = craftResponseRaw(r, e, token, limit)
		}
		if e != nil {
			if craftLeaseAction(a.Action) {
				return craftWithLeaseHolder(c, args[0], e, token)
			}
			return e
		}
		if craftLeaseAction(a.Action) {
			craftFollowLease(a.Action, raw, held)
		}
		if e = craftEmit(cmd, raw, token); e != nil {
			return e
		}
	}
	return scanner.Err()
}

// craftFollowLease keeps held at the generation this session holds after a
// lease action the server accepted. A Sheet edited together has no lease.
func craftFollowLease(action string, raw json.RawMessage, held *string) {
	var lease struct {
		Realtime   bool    `json:"realtime_sheet" yaml:"realtime_sheet"`
		Mine       bool    `json:"mine" yaml:"mine"`
		Generation *string `json:"generation" yaml:"generation"`
	}
	switch {
	case action == "release" || action == "handoff":
		*held = ""
	case json.Unmarshal(raw, &lease) == nil && lease.Mine && !lease.Realtime && lease.Generation != nil && craftPositiveVersion(*lease.Generation):
		*held = *lease.Generation
	}
}

// craftGiveBack releases the lease after a failed action, once, also when the
// command was interrupted. It never changes the error the command ends with.
func craftGiveBack(cmd *cobra.Command, c *cli.Client, page, generation string) {
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	r, e := c.WithContext(ctx).Post("/api/v1/pages/"+pagePathEscape(page)+"/craft/lease/release", map[string]string{"generation": generation})
	if e == nil {
		defer r.Body.Close()
		if r.StatusCode >= 200 && r.StatusCode < 300 || r.StatusCode == http.StatusConflict {
			return // released, or no longer this session's
		}
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "The edit lease could not be given back. It ends by itself.")
}

// craftProposalID accepts only the server's opaque ncp_ identifier, so an
// action line cannot steer the request to another route.
func craftProposalID(id string) bool {
	rest, ok := strings.CutPrefix(id, "ncp_")
	if !ok || len(rest) != 24 {
		return false
	}
	_, err := hex.DecodeString(rest)
	return err == nil && strings.ToLower(rest) == rest
}
func craftReadJSON(r io.Reader) (json.RawMessage, error) { return craftReadJSONLimit(r, 64<<10) }
func craftReadJSONLimit(r io.Reader, limit int64) (json.RawMessage, error) {
	b, e := io.ReadAll(io.LimitReader(r, limit+1))
	if e != nil || int64(len(b)) > limit || !json.Valid(b) {
		return nil, fmt.Errorf("invalid or oversized native JSON response")
	}
	return b, nil
}
func craftEmit(cmd *cobra.Command, raw json.RawMessage, secret string) error {
	var value any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if e := d.Decode(&value); e != nil {
		return fmt.Errorf("invalid native JSON")
	}
	var clean func(any) any
	clean = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, item := range x {
				if k == "session_token" || secret != "" && strings.Contains(k, secret) {
					delete(x, k)
				} else {
					x[k] = clean(item)
				}
			}
		case []any:
			for i := range x {
				x[i] = clean(x[i])
			}
		case string:
			if secret != "" {
				return strings.ReplaceAll(x, secret, "[redacted]")
			}
		}
		return v
	}
	formatter := resolvedFormatter(cmd)
	formatter.Writer = cmd.OutOrStdout()
	switch cmd.Name() {
	case "availability", "versions", "version", "operations", "undo-receipt":
		return formatter.Machine(clean(value))
	}
	return formatter.WriteStreamRow(clean(value))
}
func craftResponse(cmd *cobra.Command, r *http.Response, err error, secret string) error {
	return craftResponseLimit(cmd, r, err, secret, 64<<10)
}
func craftResponseLimit(cmd *cobra.Command, r *http.Response, err error, secret string, limit int64) error {
	raw, err := craftResponseRaw(r, err, secret, limit)
	if err != nil {
		return err
	}
	return craftEmit(cmd, raw, secret)
}

// craftResponseRaw is the body as sent: only craftEmit may print it.
func craftResponseRaw(r *http.Response, err error, secret string, limit int64) (json.RawMessage, error) {
	if err != nil {
		return nil, craftTransportError("native request failed")
	}
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		return nil, craftHTTPError(r, secret)
	}
	return craftReadJSONLimit(r.Body, limit)
}
func craftWatch(cmd *cobra.Command, c *cli.Client, page, secret string) error {
	// The shared WithTimeout(0) retains the ordinary timeout. Clone only this
	// stream HTTP client, preserving its original same-origin redirect policy.
	stream := *c
	hc := *c.HTTPClient
	hc.Timeout = 0
	stream.HTTPClient = &hc
	r, e := stream.Get("/api/v1/pages/" + pagePathEscape(page) + "/craft/events")
	if e != nil {
		return craftTransportError("native stream failed")
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		if r.StatusCode < 200 || r.StatusCode >= 300 {
			return craftHTTPError(r, secret)
		}
		return fmt.Errorf("native stream HTTP %d", r.StatusCode)
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "text/event-stream") {
		return fmt.Errorf("invalid native stream type")
	}
	scanner := bufio.NewScanner(r.Body)
	scanner.Buffer(make([]byte, 1024), 64<<10)
	var data strings.Builder
	var event string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if data.Len() > 0 {
				raw := json.RawMessage(strings.TrimSuffix(data.String(), "\n"))
				if !json.Valid(raw) {
					return fmt.Errorf("invalid native stream JSON")
				}
				if e = craftEmit(cmd, raw, secret); e != nil {
					return e
				}
				data.Reset()
				if event == "session_retired" {
					var retired struct {
						Delivery string `json:"delivery" yaml:"delivery"`
						Draft    string `json:"draft" yaml:"draft"`
					}
					if json.Unmarshal(raw, &retired) != nil || retired.Delivery != "stopped" || (retired.Draft != "retain" && retired.Draft != "purge") {
						return fmt.Errorf("invalid native retirement event")
					}
					return nil
				}
			}
			event = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			part := strings.TrimPrefix(line, "data:")
			part = strings.TrimPrefix(part, " ")
			if data.Len()+len(part) > 64<<10 {
				return fmt.Errorf("native stream event exceeds limit")
			}
			data.WriteString(part)
			data.WriteByte('\n')
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if ctx := cmd.Context(); ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return fmt.Errorf("native stream disconnected: session state unconfirmed")
}
