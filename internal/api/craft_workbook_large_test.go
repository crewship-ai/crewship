package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// Use stored ZIP entries to put the exact requested number of bytes in
// worksheet cells, with no trailing padding or unrelated archive members.
func sizedExcelFile(t *testing.T, size int, value string) []byte {
	t.Helper()
	const rows = 3000
	build := func(extra int) []byte {
		var out bytes.Buffer
		out.Grow(extra + 512<<10)
		zw := zip.NewWriter(&out)
		part := func(name, xml string) io.Writer {
			w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = io.WriteString(w, xml); err != nil {
				t.Fatal(err)
			}
			return w
		}
		part("[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/></Types>`)
		part("_rels/.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`)
		part("xl/workbook.xml", `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="L" sheetId="1" r:id="rId1"/></sheets></workbook>`)
		part("xl/_rels/workbook.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`)
		w := part("xl/worksheets/sheet1.xml", `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>`+value+`</t></is></c></row>`)
		text := strings.Repeat("x", extra/rows+1)
		for i := 0; i < rows; i++ {
			n := extra / rows
			if i < extra%rows {
				n++
			}
			fmt.Fprintf(w, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>%s</t></is></c></row>`, i+2, i+2, text[:n])
		}
		io.WriteString(w, "</sheetData></worksheet>")
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	extra := size - len(build(0))
	if extra < 0 || extra > rows*32767 {
		t.Fatal("invalid fixture size")
	}
	return build(extra)
}

func TestWorkbookBinaryRoundTrip(t *testing.T) {
	size := 1 << 20
	if os.Getenv("CREWSHIP_TEST_LARGE_XLSX") == "1" {
		size = 80 << 20
	}
	f, h, ctx := craftNativeHTTPFixture(t)
	mustExec(t, f.db, "DELETE FROM craft_native_documents WHERE page_id='native-page'")
	cfg := mooring.NativeStoreConfig{Application: "gridcraft", Format: mooring.NativeFormatWorkbook, EngineRevision: strings.Repeat("a", 40), EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64), Validate: craftWorkbookValidate}
	d := newCraftNativeDocumentsHTTP(h, map[string]craftNativeApplication{"gridcraft": {Store: cfg, EditorURL: "/_editor/b/" + cfg.EditorBundle + "/index.html"}})
	var init craftNativeInitializeResponse
	call := func(handler http.HandlerFunc, path string, data []byte, meta any, limit int) *httptest.ResponseRecorder {
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/api/v1/pages/native-page/craft/"+path, bytes.NewReader(data)).WithContext(context.WithValue(ctx, uploadLimitKey{}, int64(limit)))
		r.SetPathValue("slug", "native-page")
		r.Header.Set("Content-Type", workbookBinary)
		r.Header.Set("X-Craft-Metadata", base64.RawURLEncoding.EncodeToString(raw))
		if init.Token != "" {
			r.Header.Set("X-Craft-Session", init.Token)
		}
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	open := func(token, version string, want []byte) {
		t.Helper()
		rig := workbookRig{d: d, ctx: ctx, token: token}
		w := rig.read(map[string]string{"Accept": workbookBinary})
		if w.Code != 200 || w.Header().Get("Content-Type") != workbookBinary || w.Header().Get("Vary") != "Accept" {
			t.Fatalf("open %d %.200s", w.Code, w.Body.Bytes())
		}
		n := binary.BigEndian.Uint32(w.Body.Next(4))
		var doc craftNativeDocumentResponse
		if json.Unmarshal(w.Body.Next(int(n)), &doc) != nil || doc.Version != version || doc.Format != "xlsx" || !bytes.Equal(w.Body.Bytes(), want) {
			t.Fatalf("version %s did not reopen byte-for-byte", version)
		}
	}
	original := sizedExcelFile(t, size, "new")
	if len(original) != size || !validLargeWorkbook("book.XLSX", bytes.NewReader(original), int64(size)) {
		t.Fatal("invalid workbook fixture")
	}
	meta := map[string]string{"application_id": "gridcraft"}
	if w := call(d.initialize, "initialize", original, meta, size-1); w.Code != 413 {
		t.Fatalf("over limit: %d", w.Code)
	}
	w := call(d.initialize, "initialize", original, meta, size)
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &init) != nil || init.ContentHash != workbookHash(original) {
		t.Fatalf("initialize %d %.200s", w.Code, w.Body.Bytes())
	}
	open(init.Token, "1", original)
	edited := sizedExcelFile(t, size+1, "done")
	save := map[string]string{"workspaceId": f.wsID, "pageId": "native-page", "applicationId": "gridcraft", "enginePin": mooring.NewNativeStore(nil, cfg).EnginePin(), "sessionId": init.SessionID, "generation": init.Generation, "baseVersion": "1", "editorRevision": "doc-1:7", "contentHash": workbookHash(edited)}
	w = call(d.saveSnapshot, "document/save", edited, save, 1<<20)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"version":"2"`) {
		t.Fatalf("save %d %.400s", w.Code, w.Body.Bytes())
	}
	token, _ := craftNativeIssued(t, h, ctx)
	open(token, "2", edited)
	t.Logf("opened %d bytes, changed L!A1 from new to done, verified %d bytes in a fresh session", size, len(edited))
}
