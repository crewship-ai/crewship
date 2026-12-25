package mooring

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"regexp"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// A file application (NativeFormatFile: PDF, CAD, FigCraft, Presentation) keeps its own native file as each
// version, byte for byte: the file a person uploaded is version 1 and every save stores the
// editor's file. Like a workbook Sheet, the document is the file, so any qualified package of the
// application opens it and the stored engine pins only record who wrote it. The host never
// interprets the content beyond the shape check of its kind; the editor runs isolated.
const (
	NativeFormatFile = "file"

	// MaxNativeFileBytes bounds one version of a file application's document.
	MaxNativeFileBytes = 32 << 20
)

var (
	ErrNativeFileKind     = errors.New("the file is not a document this application opens")
	ErrNativeFileTooLarge = errors.New("the file is larger than 32 MiB")
	ErrNativeFileUnpacks  = errors.New("the file unpacks past the server's limit")
	fileApplicationID     = regexp.MustCompile(`^[a-z][a-z0-9]{1,23}craft$`)
	fileExtension         = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
	fileMediaType         = regexp.MustCompile(`^[a-z]+/[a-z0-9.+-]{1,96}$`)
)

// NativeFileKind is one file type a file application keeps.
type NativeFileKind struct {
	Extension, MediaType string
	// Magic is the prefix every file of the kind starts with; empty for text formats, which
	// must then be valid text without NUL bytes.
	Magic string
	// MainType is the content type of the main part of an Office package (.pptx), which its magic
	// cannot tell from any other ZIP; empty for every other kind.
	MainType string
}

// Name is the stored entry point of a version of this kind.
func (k NativeFileKind) Name() string { return "document." + k.Extension }

func (k NativeFileKind) valid() bool {
	return fileExtension.MatchString(k.Extension) && fileMediaType.MatchString(k.MediaType) && len(k.Magic) <= 16 && (k.MainType == "" || k.Magic != "")
}

// matches reports whether raw has the shape of this kind.
func (k NativeFileKind) matches(raw []byte) bool {
	if k.Magic != "" {
		return bytes.HasPrefix(raw, []byte(k.Magic))
	}
	// A text format (DXF): no NUL byte in the first 64 KiB.
	head := raw
	if len(head) > 64<<10 {
		head = head[:64<<10]
	}
	return bytes.IndexByte(head, 0) < 0
}

func (s *NativeStore) fileStore() bool { return s.config.Format == NativeFormatFile }

// fileConfigValid checks a file application's store configuration.
func fileConfigValid(c NativeStoreConfig) bool {
	if !fileApplicationID.MatchString(c.Application) || c.Application == "wordcraft" || c.Application == "gridcraft" || len(c.FileKinds) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, k := range c.FileKinds {
		if !k.valid() || seen[k.Extension] {
			return false
		}
		seen[k.Extension] = true
	}
	return true
}

// DetectFile names the kind of a candidate file of this application.
func (s *NativeStore) DetectFile(raw []byte) (NativeFileKind, error) {
	return detectNativeFile(s.config.FileKinds, raw)
}

func detectNativeFile(kinds []NativeFileKind, raw []byte) (NativeFileKind, error) {
	if len(raw) > MaxNativeFileBytes {
		return NativeFileKind{}, ErrNativeFileTooLarge
	}
	if len(raw) == 0 {
		return NativeFileKind{}, ErrNativeFileKind
	}
	// Kinds with a magic prefix are matched first; a text kind takes what is left.
	var refused error
	for _, k := range kinds {
		if k.Magic == "" || !k.matches(raw) {
			continue
		}
		if k.MainType != "" {
			if err := checkNativePackage(raw, k.MainType); err != nil {
				refused = err
				continue
			}
		}
		return k, nil
	}
	if refused != nil {
		return NativeFileKind{}, refused
	}
	for _, k := range kinds {
		if k.Magic == "" && k.matches(raw) {
			return k, nil
		}
	}
	return NativeFileKind{}, ErrNativeFileKind
}

// fileKindByEntry is the kind whose stored name and media type a version manifest names.
func (s *NativeStore) fileKindByEntry(entry, mediaType string) (NativeFileKind, bool) {
	for _, k := range s.config.FileKinds {
		if entry == k.Name() && mediaType == k.MediaType {
			return k, true
		}
	}
	return NativeFileKind{}, false
}

func nativeFileOf(k NativeFileKind, content []byte) NativeFile {
	return NativeFile{Name: k.Name(), MediaType: k.MediaType, Format: k.Extension, Content: content}
}

// fileManifest is the version request holding a file application's candidate b.
func (s *NativeStore) fileManifest(base int64, b []byte) artifacts.VersionRequest {
	k, _ := s.DetectFile(b) // b passed candidate
	return artifacts.VersionRequest{BaseVersion: base, EntryPoint: k.Name(), Files: map[string]artifacts.VersionFile{k.Name(): {Content: b, MediaType: k.MediaType}}}
}

// fileDocument is the document of version manifest m of a file application.
func (s *NativeStore) fileDocument(m artifacts.VersionManifest) (NativeFile, error) {
	if len(m.Files) != 1 {
		return NativeFile{}, ErrNativeProfile
	}
	file, ok := m.Files[m.EntryPoint]
	if !ok {
		return NativeFile{}, ErrNativeProfile
	}
	k, ok := s.fileKindByEntry(m.EntryPoint, file.MediaType)
	if !ok {
		return NativeFile{}, ErrNativeProfile
	}
	return nativeFileOf(k, file.Content), nil
}

// fileProfile checks that a stored document belongs to this file application and that its head
// version is one of the application's file kinds.
func (s *NativeStore) fileProfile(ctx context.Context, tx *sql.Tx, k EditLeaseScope) error {
	var app string
	var entry, mediaType sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT d.application_id,
			json_extract(v.manifest_json,'$.entry_point'),
			json_extract(v.manifest_json,'$.files."'||json_extract(v.manifest_json,'$.entry_point')||'".media_type')
		FROM craft_native_documents d
		LEFT JOIN artifact_version_heads h ON h.page_id=d.page_id AND h.workspace_id=d.workspace_id
		LEFT JOIN artifact_versions v ON v.page_id=h.page_id AND v.workspace_id=h.workspace_id AND v.version=h.latest_version
		WHERE d.page_id=? AND d.workspace_id=?`, k.ArtifactID, k.WorkspaceID).Scan(&app, &entry, &mediaType); err != nil {
		return err
	}
	if app != s.config.Application {
		return ErrNativeProfile
	}
	if !entry.Valid {
		return ErrNativeProfile
	}
	if _, ok := s.fileKindByEntry(entry.String, mediaType.String); !ok {
		return ErrNativeProfile
	}
	return nil
}

// ValidateNativeFile is the store's Validate for a file application without an engine check:
// the content must be one of the application's kinds and within the size limit.
func ValidateNativeFile(kinds []NativeFileKind) func(context.Context, []byte) error {
	return func(ctx context.Context, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := detectNativeFile(kinds, raw)
		return err
	}
}
