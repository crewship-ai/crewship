package pdfcraft_test

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft"
)

// linked is invoice.pdf with a link annotation (object 50, a URI action)
// placed before its body: the stored file already has /A and /URI.
func linked(t *testing.T) []byte {
	base := fixture(t, "invoice.pdf")
	header := bytes.IndexByte(base, '\n') + 1
	link := "50 0 obj\n<< /Type /Annot /Subtype /Link /Rect [0 0 9 9] /A << /S /URI /URI (https://example.com) >> >>\nendobj\n"
	return append(append(append([]byte{}, base[:header]...), link...), base[header:]...)
}

// withUpdate is base followed by objects and then the update section a
// highlight on invoice.pdf appended (chained to base's own startxref).
func withUpdate(t *testing.T, base []byte, objects string) []byte {
	orig, hl := fixture(t, "invoice.pdf"), fixture(t, "invoice-highlight.pdf")
	return append(append(append([]byte{}, base...), objects...), hl[len(orig):]...)
}

func objStm(t *testing.T, filter string, objects ...string) string {
	var head, body strings.Builder
	for i, o := range objects {
		fmt.Fprintf(&head, "%d %d ", 60+i, body.Len())
		body.WriteString(o + "\n")
	}
	data := []byte(head.String() + body.String())
	switch filter {
	case "/FlateDecode":
		var z bytes.Buffer
		w := zlib.NewWriter(&z)
		_, _ = w.Write(data)
		_ = w.Close()
		data = z.Bytes()
	case "/ASCIIHexDecode":
		data = []byte(fmt.Sprintf("%x>", data))
	}
	f := ""
	if filter != "" {
		f = "/Filter " + filter
	}
	return fmt.Sprintf("70 0 obj\n<< /Type /ObjStm /N %d /First %d /Length %d %s >>\nstream\n%s\nendstream\nendobj\n", len(objects), len(head.String()), len(data), f, data)
}

func TestTheUpdateCheckJudgesEachObject(t *testing.T) {
	base := linked(t)
	if loss := pdfcraft.VerifyIncremental(base, withUpdate(t, base, "")); loss != nil {
		t.Fatalf("a highlight on a linked file: %+v", loss)
	}
	// The stored link written again with its own action is the same object.
	same := "50 0 obj\n<< /Type /Annot /Subtype /Link /Rect [0 0 9 9] /F 4 /A << /S /URI /URI (https://example.com) >> >>\nendobj\n"
	if loss := pdfcraft.VerifyIncremental(base, withUpdate(t, base, same)); loss != nil {
		t.Fatalf("the stored link again: %+v", loss)
	}
	for name, c := range map[string]struct{ objects, reason string }{
		// The file has links, but a new object never brings one.
		"new link":                {"51 0 obj\n<< /Type /Annot /Subtype /Link /Rect [0 0 9 9] /A << /S /URI /URI (https://evil.example) >> >>\nendobj\n", "adds A"},
		"escaped names":           {"51 0 obj\n<< /Type /Annot /Subtype /Widget /A#41 << /S /J#61vaScript /J#53 (app.alert(1)) >> >>\nendobj\n", "adds AA"},
		"script in object stream": {objStm(t, "/FlateDecode", "<< /S /JavaScript /JS (app.alert(1)) >>"), "adds JavaScript"},
		"plain object stream":     {objStm(t, "", "<< /Type /Annot /Subtype /Link /A << /S /Launch /F (calc.exe) >> >>"), "adds A"},
		"uninspectable stream":    {objStm(t, "/ASCIIHexDecode", "<< /Type /Annot /Subtype /Text >>"), "unverified"},
		"open action in trailer":  {"trailer\n<< /Root 1 0 R /OpenAction << /S /JavaScript /JS (x) >> >>\nstartxref\n0\n%%EOF\n", "adds A"},
	} {
		loss := pdfcraft.VerifyIncremental(base, withUpdate(t, base, c.objects))
		if loss == nil || !strings.HasPrefix(loss.Reason, strings.Fields(c.reason)[0]) {
			t.Errorf("%s: %+v", name, loss)
		}
	}
	// A slash inside a string is text, not a name.
	note := "51 0 obj\n<< /Type /Annot /Subtype /Text /Contents (see https://example.com/URI and /JS) >>\nendobj\n"
	if loss := pdfcraft.VerifyIncremental(base, withUpdate(t, base, note)); loss != nil {
		t.Fatalf("a note mentioning /URI: %+v", loss)
	}
}

func TestARewriteCarriesNoMoreActionsThanTheOriginal(t *testing.T) {
	base, rewritten := linked(t), fixture(t, "invoice-page-deleted.pdf")
	header := bytes.IndexByte(rewritten, '\n') + 1
	insert := func(objects string) []byte {
		return append(append(append([]byte{}, rewritten[:header]...), objects...), rewritten[header:]...)
	}
	// The original's one link, renumbered by the rewrite, is kept.
	if loss := pdfcraft.VerifyRewrite(base, insert("7 0 obj\n<< /Type /Annot /Subtype /Link /A << /S /URI /URI (https://example.com) >> >>\nendobj\n")); loss != nil {
		t.Fatalf("the original's link renumbered: %+v", loss)
	}
	two := "7 0 obj\n<< /Subtype /Link /A << /S /URI /URI (https://a) >> >>\nendobj\n8 0 obj\n<< /Subtype /Link /A << /S /URI /URI (https://b) >> >>\nendobj\n"
	if loss := pdfcraft.VerifyRewrite(base, insert(two)); loss == nil {
		t.Fatal("a second link passed")
	}
}

func TestAreaUnitsAreNotActions(t *testing.T) {
	base := fixture(t, "invoice.pdf")
	units := "/A [<</Type /NumberFormat/U (in^2)/C 1/F /D/D 100/FD true/SS ()>>]"
	for _, extra := range []string{"", " /A 75 0 R", " /A << /S /GoTo /D (target) >>"} {
		out := withUpdate(t, base, "60 0 obj\n<< /Type /Measure "+units+extra+" >>\nendobj\n")
		if loss := pdfcraft.VerifyIncremental(base, out); (loss == nil) != (extra == "") {
			t.Errorf("extra %q loss %+v", extra, loss)
		}
	}
}
