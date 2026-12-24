package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// craft_create with from_doc makes a PDF from a Word document of the run: from
// one saved version of it, drawn by the Word engine and stored like any other
// new document, private to the person.

// craftMadeFrom names the saved version a new document was made from. The PDF
// is older than its Word document when that one has a later version.
type craftMadeFrom struct {
	PageID  string `json:"page_id"`
	Name    string `json:"name,omitempty"`
	Version int64  `json:"version"`
	// check is how a PDF compared with that version, kept so that a repeat of
	// the request gets the same answer.
	check *craftPDFCheck
}

// craftPDFCheck is what was compared: numbers only, none of the text. What it
// says of the Word document itself is only in the first answer, not in the
// audit, which others read.
type craftPDFCheck struct {
	Pages    int  `json:"pages"`
	Pieces   int  `json:"pieces"`  // of the Word document's text
	Checked  int  `json:"checked"` // looked for in the PDF
	Found    int  `json:"found"`
	Headers  bool `json:"headers,omitempty"` // the page header and footer are among them
	Rest     bool `json:"rest,omitempty"`    // there is other text, which was not looked for
	Comments int  `json:"-"`
	Changes  int  `json:"-"`
	Editing  bool `json:"-"` // somebody had the Word document open
	repeated bool // read from the audit
}

// createPDFFromWord serves op create with from_doc. The right to read the Word
// document is checked before it is read and again in the transaction that
// stores the PDF. Whatever stands in the way of reading it, the answer is the
// same: no such document.
func (m *craftNativeAgentManager) createPDFFromWord(r *http.Request, a *artifactRunAuthority, name string, req craftAgentToolsRequest) (*craftCreated, error) {
	var source *craftMadeFrom
	var bound context.Context
	var host *craftAgentHost
	notBound := craftCreateRefuse(craftagent.ReasonNotBound, nil)

	content := func() ([]byte, func(), error) {
		none := func() {}
		svc, b, adapter, ctx, refusal := m.bindCraftAgent(r, a, req.FromDoc)
		if refusal != nil {
			return nil, none, notBound
		}
		if b.Document.App != craftapps.Word {
			return nil, none, craftCreateRefuse(craftagent.ReasonInvalid, map[string]string{"need": "from_doc", "why": "from_doc is a Word document"})
		}
		word, scoped := adapter.(craftagent.EngineScoped)
		var ok bool
		if host, ok = svc.Store.(*craftAgentHost); !ok || !scoped || !svc.Flags.Enabled(ctx, b.WorkspaceID, craftapps.Word) {
			return nil, none, craftCreateRefuse(craftagent.ReasonFeatureOff, nil)
		}
		bound = ctx
		limit := int64(crewSharedDocumentMaxBytes)
		if !reserveUpload(limit) {
			return nil, none, craftCreateRefuse(craftagent.ReasonBusy, nil)
		}
		release := func() { releaseUpload(limit) }
		pdf, err := func() ([]byte, error) {
			saved, err := host.ReadVersion(ctx, b, b.Document.Head)
			if err != nil {
				return nil, notBound
			}
			drawn, ok, err := word.ExportPDF(ctx, b.Document, saved)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, craftCreateRefuse(craftagent.ReasonFeatureOff, nil)
			}
			if int64(len(drawn.PDF)) > limit {
				return nil, craftCreateRefuse(craftagent.ReasonTooLarge, map[string]int64{"max_bytes": limit})
			}
			check, err := m.checkCraftPDF(ctx, host, drawn)
			if err != nil {
				return nil, err
			}
			source = &craftMadeFrom{PageID: b.Document.PageID, Name: b.Document.Name, Version: b.Document.Head, check: check}
			return drawn.PDF, nil
		}()
		if err != nil {
			release()
			return nil, none, err
		}
		return pdf, release, nil
	}
	from := func(_ context.Context, tx *sql.Tx, _ string, _ int64) (*craftMadeFrom, error) {
		if _, err := m.authorize(bound, tx, host.e.grant.Scope, "read"); err != nil || !m.human.apps.agentsAllowWith(bound, tx, craftapps.Word, craftapps.OpAlways) {
			return nil, notBound
		}
		return source, nil
	}
	params := craftCreateParams(craftapps.PDF, name, "from_doc:"+req.FromDoc)
	made, err := m.makeCraftDocument(r.Context(), a, craftapps.PDF, name, req.RequestID, params, false, from, content)
	if err != nil {
		return nil, err
	}
	if made.Existing {
		made.MadeFrom = craftMadeFromOf(r.Context(), m.human.pages.db, a.WorkspaceID, made.PageID)
		// The answer says something of both documents, so the run must still
		// be allowed to read both.
		for _, doc := range []string{made.PageID, req.FromDoc} {
			if _, _, _, _, refusal := m.bindCraftAgent(r, a, doc); refusal != nil {
				return nil, notBound
			}
		}
	} else {
		made.MadeFrom = source
	}
	if made.MadeFrom != nil && made.MadeFrom.check != nil {
		made.Stored = made.MadeFrom.check.stored(made.MadeFrom.Version)
	}
	return made, nil
}

// checkCraftPDF reads the PDF back with the PDF application and looks in it for
// the Word document's text.
func (m *craftNativeAgentManager) checkCraftPDF(ctx context.Context, host *craftAgentHost, drawn craftagent.PDFExport) (*craftPDFCheck, error) {
	application, ok := m.documents.creationProfile(craftapps.PDF)
	if !ok {
		return nil, craftCreateRefuse(craftagent.ReasonFeatureOff, nil)
	}
	qualified, ok := m.documents.resolveDocument(craftapps.PDF, application.documentPin())
	adapter, known := m.config.CraftAgents.Lookup(craftapps.PDF)
	engine, err := craftNativeProfileEngine(qualified.profile)
	if !ok || !known || err != nil {
		return nil, craftCreateRefuse(craftagent.ReasonFeatureOff, nil)
	}
	raw, err := craftagent.EngineScoped{Adapter: adapter, Engine: engine}.Read(ctx, craftagent.Document{App: craftapps.PDF, Format: "pdf"}, craftagent.Call{Tool: "text_extract"}, drawn.PDF)
	if err != nil {
		return nil, err
	}
	var read struct {
		Pages []struct {
			Text string `json:"text"`
		} `json:"pages"`
	}
	if json.Unmarshal(raw, &read) != nil || len(read.Pages) == 0 {
		return nil, craftCreateRefuse(craftagent.ReasonEngine, nil)
	}
	pages, empty := make([]string, len(read.Pages)), true
	for i, p := range read.Pages {
		pages[i] = p.Text
		empty = empty && strings.TrimSpace(p.Text) == ""
	}
	if empty && len(drawn.Text) != 0 {
		return nil, craftCreateRefuse(craftagent.ReasonEngine, nil)
	}
	found := craftagent.FindPDFText(drawn.Text, pages)
	return &craftPDFCheck{Pages: len(pages), Pieces: found.Total, Checked: found.Checked, Found: found.Found, Headers: drawn.Pages, Rest: drawn.Rest,
		Comments: drawn.Comments, Changes: drawn.Changes, Editing: m.craftPersonEditing(ctx, host)}, nil
}

const craftPDFPieces = "paragraphs and table cells, in parts where a tab, a line break, a field or a picture divides them"

// stored says what was compared and how it came out, and what a page of the
// PDF does not show.
func (c *craftPDFCheck) stored(version int64) json.RawMessage {
	out := map[string]any{"pages": c.Pages}
	of := "the body of the Word document"
	if c.Headers {
		of = "the body, the page header and the page footer of the Word document"
	}
	switch {
	case c.Pieces == 0:
		out["not_checked"] = "The Word document has no text that could be looked for in the PDF, so nothing was compared. Ask the person to look it over."
	case c.Checked == 0:
		out["not_checked"] = fmt.Sprintf("The Word document is too long to compare: the search did not finish for any of its %d pieces of text, so nothing is verified. Ask the person to look the PDF over.", c.Pieces)
	case c.Found < c.Checked:
		out["not_verified"] = fmt.Sprintf("%d of %d pieces of text (%s) from %s could not be verified. That does not mean they are missing: the PDF may only lay them out differently, for example with a word divided at the end of a line. Ask the person to look it over.", c.Checked-c.Found, c.Checked, craftPDFPieces, of)
	default:
		out["checked"] = fmt.Sprintf("Each of %d pieces of text (%s) from %s was found in the PDF.", c.Checked, craftPDFPieces, of)
	}
	if c.Checked != 0 {
		rest := "Text without any letter or digit. The order of the pieces, how the pages look, pictures, list numbers and fields such as page numbers."
		if c.Rest {
			rest = "Other headers and footers, notes and text boxes. " + rest
		}
		if c.Checked < c.Pieces {
			rest = fmt.Sprintf("%d shorter pieces of text: the document is too long. ", c.Pieces-c.Checked) + rest
		}
		out["not_compared"] = rest
	}
	if c.Comments != 0 {
		out["comments"] = fmt.Sprintf("The Word document has comments (%d). They are not in the PDF. Tell the person.", c.Comments)
	}
	if c.Changes != 0 {
		out["tracked_changes"] = "The Word document has tracked changes that nobody has accepted yet. The PDF shows the text as if they were accepted. Tell the person."
	}
	out["source"] = fmt.Sprintf("Made from saved version %d. What is not saved in the Word document is not in the PDF.", version)
	if c.Editing {
		out["source"] = fmt.Sprintf("Made from saved version %d. Somebody had the Word document open for editing at that time; their changes since that version are not in the PDF. Tell the person.", version)
	}
	if c.repeated {
		out["repeated"] = "This is the answer to a repeated request. It does not say whether the Word document had comments or tracked changes, or whether somebody had it open."
	}
	raw, _ := json.Marshal(out)
	return raw
}

// craftPersonEditing: a person holds the document's editor now. The server
// does not know whether they changed anything.
func (m *craftNativeAgentManager) craftPersonEditing(ctx context.Context, host *craftAgentHost) bool {
	tx, err := m.human.pages.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false
	}
	defer func() { _ = tx.Rollback() }()
	holder, err := m.human.presenceHolder(ctx, tx, host.e.grant.Scope)
	return err == nil && strings.HasPrefix(holder.ActorID, "user:")
}

// recordCraftMadeFrom says on the new Page itself what it was made from. The
// source's name stays out: the Page may be shared with people who can't open it.
func recordCraftMadeFrom(ctx context.Context, tx *sql.Tx, workspace, page string, source craftMadeFrom) error {
	about := "Made from version " + strconv.FormatInt(source.Version, 10) + " of a Word document."
	res, err := tx.ExecContext(ctx, `UPDATE pages SET description=?,spec_json=json_set(spec_json,'$.metadata.description',?) WHERE id=? AND workspace_id=?`, about, about, page, workspace)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(errCraftNativeAccess, err)
	}
	return nil
}

// craftMadeFromOf reads what a document was made from out of the audit of its
// first version, or nil.
func craftMadeFromOf(ctx context.Context, db *sql.DB, workspace, page string) *craftMadeFrom {
	var raw string
	if db.QueryRowContext(ctx, `SELECT metadata FROM audit_logs WHERE id=? AND workspace_id=?`, craftSavedAuditID("sheet-saved-", page, 1), workspace).Scan(&raw) != nil {
		return nil
	}
	var meta struct {
		Page    string `json:"made_from_page_id"`
		Version string `json:"made_from_version"`
		Check   string `json:"made_from_check"`
	}
	version, err := int64(0), json.Unmarshal([]byte(raw), &meta)
	if err == nil {
		version, err = strconv.ParseInt(meta.Version, 10, 64)
	}
	if err != nil || meta.Page == "" {
		return nil
	}
	source := &craftMadeFrom{PageID: meta.Page, Version: version}
	if meta.Check != "" {
		check := craftPDFCheck{repeated: true}
		if json.Unmarshal([]byte(meta.Check), &check) == nil {
			source.check = &check
		}
	}
	return source
}
