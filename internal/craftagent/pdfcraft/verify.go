package pdfcraft

import (
	"bytes"
	"regexp"
	"strconv"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// riskyNames are PDF names an agent's annotation, form value or page change
// never needs to introduce: actions, scripts, embedded files and encryption.
// They are judged per object: an object of the update may carry one only
// when the stored file's object of the same number already did (a form
// field's own scripts are written again with its new value); a new object
// never does.
var riskyNames = []string{"/A", "/AA", "/JavaScript", "/JS", "/Launch", "/EmbeddedFile", "/EmbeddedFiles", "/SubmitForm", "/ImportData",
	"/GoToR", "/GoToE", "/RichMedia", "/Rendition", "/OpenAction", "/URI", "/Encrypt", "/XFA"}

var startxrefRE = regexp.MustCompile(`startxref\s+(\d{1,12})\s+%%EOF\s*$`)

// maxInflate bounds what VerifyIncremental decompresses of one file.
const maxInflate = 64 << 20

// VerifyIncremental checks, without PdfCraft, that candidate is base plus one
// PDF incremental update: base is a byte prefix, the new section ends in its
// own startxref and %%EOF and chains to base's cross-reference section, and
// none of its objects carries one of riskyNames its stored version did not
// have. It returns the loss, or nil.
func VerifyIncremental(base, candidate []byte) *craftagent.Loss {
	switch {
	case len(candidate) > MaxDocumentBytes:
		return &craftagent.Loss{Part: "document", Reason: "too_large"}
	case !bytes.HasPrefix(candidate, base):
		return &craftagent.Loss{Part: "document", Reason: "original_not_prefix"}
	case len(candidate) == len(base):
		return nil
	}
	prev, ok := lastStartxref(base)
	if !ok || prev <= 0 || prev >= len(base) {
		return &craftagent.Loss{Part: "document", Reason: "original_without_xref"}
	}
	next, ok := lastStartxref(candidate)
	if !ok || next < len(base) || next >= len(candidate) {
		return &craftagent.Loss{Part: "update", Reason: "no_own_xref"}
	}
	section := candidate[next:]
	if !regexp.MustCompile(`/Prev\s+` + strconv.Itoa(prev) + `\b`).Match(section) {
		return &craftagent.Loss{Part: "update", Reason: "not_chained_to_original"}
	}
	budget := maxInflate
	added, ok := objectNames(candidate[len(base):], &budget)
	if !ok {
		return &craftagent.Loss{Part: "update", Reason: "unverified"}
	}
	had, _ := objectNames(base, &budget)
	if budget <= 0 {
		return &craftagent.Loss{Part: "update", Reason: "unverified"}
	}
	for num, names := range added {
		for _, name := range riskyNames {
			if names[name] && !had[num][name] {
				return &craftagent.Loss{Part: "update", Reason: "adds " + name[1:]}
			}
		}
	}
	return nil
}

func lastStartxref(b []byte) (int, bool) {
	tail := b
	if len(tail) > 2048 {
		tail = tail[len(tail)-2048:]
	}
	m := startxrefRE.FindSubmatch(tail)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(string(m[1]))
	return n, err == nil
}

// eofRE is the end every complete PDF file has.
var eofRE = regexp.MustCompile(`%%EOF\s*$`)

// VerifyRewrite checks a full rewrite the person confirmed (page deletion,
// redaction): candidate is a whole PDF file of its own, within the size
// limit, that introduces none of riskyNames the original did not have. The
// original's revisions are gone by design, so there is no prefix to check,
// and no more objects carry each of riskyNames than in the original.
func VerifyRewrite(base, candidate []byte) *craftagent.Loss {
	switch {
	case len(candidate) > MaxDocumentBytes:
		return &craftagent.Loss{Part: "document", Reason: "too_large"}
	case !bytes.HasPrefix(candidate, []byte("%PDF-")) || !eofRE.Match(candidate[max(0, len(candidate)-1024):]):
		return &craftagent.Loss{Part: "document", Reason: "not_a_pdf"}
	}
	if _, ok := lastStartxref(candidate); !ok {
		return &craftagent.Loss{Part: "document", Reason: "no_xref"}
	}
	budget := maxInflate
	added, ok := objectNames(candidate, &budget)
	if !ok {
		return &craftagent.Loss{Part: "document", Reason: "unverified"}
	}
	had, _ := objectNames(base, &budget)
	if budget <= 0 {
		return &craftagent.Loss{Part: "document", Reason: "unverified"}
	}
	// A rewrite numbers the objects anew: no more objects carry each name
	// than in the original.
	for _, name := range riskyNames {
		if count(added, name) > count(had, name) {
			return &craftagent.Loss{Part: "document", Reason: "adds " + name[1:]}
		}
	}
	return nil
}

func count(objects map[string]map[string]bool, name string) int {
	n := 0
	for _, names := range objects {
		if names[name] {
			n++
		}
	}
	return n
}
