package artifacts

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/html"
)

// What a card's preview may weigh. Above any of these there is no preview.
const (
	OpeningPageMaxSource = 1 << 20
	OpeningPageMaxImages = 2 << 20
	OpeningPageMaxFiles  = 24
)

// blocksEntryPoint is appkit.EntryPoint; that package builds on this one.
const blocksEntryPoint = "app.json"

var ErrOpeningPageTooLarge = errors.New("opening page is too large for a preview")

// OpeningPage is the page a project opens on and what that page names: its own
// stylesheets and the attached images it shows. It holds nothing else of the
// version, not even the names of other files.
type OpeningPage struct {
	// Blocks: the project is described by app.json. Path is empty then, Files
	// holds app.json with dashboard.json, and Images lists every attached
	// picture: which of them the opening screen shows is for the caller to say.
	Blocks bool
	// Kind is "app", or "slides" and "dashboard" for a project whose pages are
	// filled from its data; those carry no content.
	Kind   string
	Path   string
	Files  map[string]VersionFile
	Images []AttachedFile
}

var openingImageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// ReadOpeningPage reads one version inside the caller's transaction. The caller
// has decided that its reader may see this version. Path is empty when the
// project has no page.
func ReadOpeningPage(ctx context.Context, tx *sql.Tx, k VersionKey, version int64) (OpeningPage, error) {
	out := OpeningPage{Kind: "app"}
	m, err := readStoredManifest(ctx, tx, k, version)
	if err != nil {
		return out, err
	}
	left := int64(OpeningPageMaxSource)
	read := func(name string) error {
		if len(out.Files) == OpeningPageMaxFiles {
			return ErrOpeningPageTooLarge
		}
		var size int64
		f := m.Files[name]
		const from = ` FROM artifact_version_blobs WHERE workspace_id=? AND page_id=? AND hash=?`
		// The size first, so a large file is never read into memory.
		if err := tx.QueryRowContext(ctx, `SELECT length(CAST(content AS BLOB))`+from, k.WorkspaceID, k.PageID, f.Hash).Scan(&size); err != nil {
			return err
		}
		if left -= size; left < 0 {
			return ErrOpeningPageTooLarge
		}
		var content []byte
		if err := tx.QueryRowContext(ctx, `SELECT content`+from, k.WorkspaceID, k.PageID, f.Hash).Scan(&content); err != nil {
			return err
		}
		out.Files[name] = VersionFile{Content: content, MediaType: f.MediaType}
		return nil
	}
	if m.EntryPoint == blocksEntryPoint {
		out.Blocks, out.Files = true, map[string]VersionFile{}
		for _, name := range []string{blocksEntryPoint, "dashboard.json"} {
			if _, ok := m.Files[name]; !ok {
				continue
			}
			if err := read(name); err != nil {
				return OpeningPage{}, err
			}
		}
		attached, err := versionFiles(ctx, tx, k, version)
		if err != nil {
			return OpeningPage{}, err
		}
		for _, f := range attached {
			if openingImageTypes[f.MediaType] {
				out.Images = append(out.Images, f)
			}
		}
		return out, nil
	}
	if _, ok := m.Files["deck.json"]; ok {
		out.Kind = "slides"
		return out, nil
	}
	if _, ok := m.Files["dashboard.json"]; ok {
		out.Kind = "dashboard"
		return out, nil
	}
	if out.Path = openingPath(m); out.Path == "" {
		return out, nil
	}
	out.Files = map[string]VersionFile{}
	if err := read(out.Path); err != nil {
		return OpeningPage{}, err
	}
	styles, images := pageReferences(out.Path, out.Files[out.Path].Content)
	for _, name := range styles {
		f, ok := m.Files[name]
		if _, have := out.Files[name]; !ok || have || !isStylesheet(name, f.MediaType) {
			continue
		}
		if err := read(name); err != nil {
			return OpeningPage{}, err
		}
	}
	if len(images) == 0 {
		return out, nil
	}
	attached, err := versionFiles(ctx, tx, k, version)
	if err != nil {
		return OpeningPage{}, err
	}
	byPath, room := attachedByPath(attached), int64(OpeningPageMaxImages)
	for _, name := range images {
		f, ok := byPath[name]
		if !ok || !openingImageTypes[f.MediaType] {
			continue
		}
		if room -= f.Size; room < 0 || len(out.Files)+len(out.Images) == OpeningPageMaxFiles {
			return OpeningPage{}, ErrOpeningPageTooLarge
		}
		out.Images = append(out.Images, f)
	}
	return out, nil
}

var pageName = regexp.MustCompile(`(?i)\.html?$`)

// openingPath is the entry point, or the first page by name when the entry
// point is not one, as in the viewer.
func openingPath(m storedManifest) string {
	if _, ok := m.Files[m.EntryPoint]; ok && pageName.MatchString(m.EntryPoint) {
		return m.EntryPoint
	}
	for _, name := range slices.Sorted(maps.Keys(m.Files)) {
		if pageName.MatchString(name) {
			return name
		}
	}
	return ""
}

func isStylesheet(name, mediaType string) bool {
	base, _, _ := strings.Cut(mediaType, ";")
	return strings.EqualFold(strings.TrimSpace(base), "text/css") || strings.EqualFold(path.Ext(name), ".css")
}

// pageReferences lists the project paths a page's own stylesheet links and
// images name, each once, in document order.
func pageReferences(from string, content []byte) (styles, images []string) {
	tokens := html.NewTokenizer(bytes.NewReader(content))
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return styles, images
		case html.StartTagToken, html.SelfClosingTagToken:
			token := tokens.Token()
			attr := func(name string) string {
				for _, a := range token.Attr {
					if a.Key == name {
						return a.Val
					}
				}
				return ""
			}
			switch token.Data {
			case "link":
				if slices.ContainsFunc(strings.Fields(attr("rel")), func(s string) bool { return strings.EqualFold(s, "stylesheet") }) {
					styles = appendReference(styles, from, attr("href"))
				}
			case "img":
				images = appendReference(images, from, attr("src"))
			}
		}
	}
}

func appendReference(list []string, from, ref string) []string {
	if name := projectReference(from, ref); name != "" && !slices.Contains(list, name) {
		return append(list, name)
	}
	return list
}

var hasScheme = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*:`)

// projectReference resolves a relative reference from the page at from. It is
// the rule of projectPath in lib/pages/version-files.ts; "" is not a file of
// the project.
func projectReference(from, ref string) string {
	ref = strings.TrimSpace(ref)
	if hasScheme.MatchString(ref) || strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, `\`) {
		return ""
	}
	if i := strings.IndexAny(ref, "?#"); i >= 0 {
		ref = ref[:i]
	}
	if ref == "" {
		return ""
	}
	parts := strings.Split(from, "/")
	parts = parts[:len(parts)-1]
	for _, raw := range strings.Split(ref, "/") {
		segment, err := url.PathUnescape(raw)
		if err != nil || strings.ContainsAny(segment, "/\\\x00") {
			return ""
		}
		switch segment {
		case "", ".":
		case "..":
			if len(parts) == 0 {
				return ""
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, segment)
		}
	}
	return strings.Join(parts, "/")
}
