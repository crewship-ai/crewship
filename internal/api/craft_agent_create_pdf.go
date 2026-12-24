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
}

// createPDFFromWord serves op create with from_doc. The right to read the Word
// document is checked before it is read and again in the transaction that
// stores the PDF. Whatever stands in the way of reading it, the answer is the
// same: no such document.
func (m *craftNativeAgentManager) createPDFFromWord(r *http.Request, a *artifactRunAuthority, name string, req craftAgentToolsRequest) (*craftCreated, error) {
	var source *craftMadeFrom
	var stored json.RawMessage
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
			source = &craftMadeFrom{PageID: b.Document.PageID, Name: b.Document.Name, Version: b.Document.Head}
			stored, err = m.craftPDFStored(ctx, host, drawn, source.Version)
			return drawn.PDF, err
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
	} else {
		made.MadeFrom, made.Stored = source, stored
	}
	return made, nil
}

// craftPDFStored reads the PDF back with the PDF application and says how it
// compares with the Word document: its pages, whether its text is all there,
// and what a page of it does not show.
func (m *craftNativeAgentManager) craftPDFStored(ctx context.Context, host *craftAgentHost, drawn craftagent.PDFExport, version int64) (json.RawMessage, error) {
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
	var text strings.Builder
	for _, p := range read.Pages {
		text.WriteString(p.Text + "\n")
	}
	out := map[string]any{"pages": len(read.Pages)}
	switch missing, total := craftagent.MissingText(drawn.Text, text.String()); {
	case missing == 0:
		out["checked"] = "All text of the Word document is in the PDF. How the pages look was not compared."
	case missing == total:
		return nil, craftCreateRefuse(craftagent.ReasonEngine, nil)
	default:
		out["differs"] = fmt.Sprintf("%d of %d letters and digits of the Word document were not found in the PDF. Ask the person to look it over.", missing, total)
	}
	if drawn.Comments != 0 {
		out["comments"] = fmt.Sprintf("The Word document has comments (%d). They are not in the PDF. Tell the person.", drawn.Comments)
	}
	if drawn.Changes != 0 {
		out["tracked_changes"] = "The Word document has tracked changes that nobody has accepted yet. The PDF shows the text as if they were accepted. Tell the person."
	}
	out["source"] = fmt.Sprintf("Made from saved version %d. What is not saved in the Word document is not in the PDF.", version)
	if m.craftPersonEditing(ctx, host) {
		out["source"] = fmt.Sprintf("Made from saved version %d. Somebody has the Word document open for editing now; their changes since that version are not in the PDF. Tell the person.", version)
	}
	return json.Marshal(out)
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
	}
	version, err := int64(0), json.Unmarshal([]byte(raw), &meta)
	if err == nil {
		version, err = strconv.ParseInt(meta.Version, 10, 64)
	}
	if err != nil || meta.Page == "" {
		return nil
	}
	return &craftMadeFrom{PageID: meta.Page, Version: version}
}
