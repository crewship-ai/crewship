package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/artifacts/glb"
)

// A person can add a file to an App and have it shown in one step: the version
// that gets the file also gets the block that shows it. The place in the App
// and the path of the file are the server's own decision.

// artifactFilesUploadChange is the first part of an upload.
type artifactFilesUploadChange struct {
	artifactFilesChange
	Show *artifactFileShow `json:"show,omitempty"`
}

type artifactFileShow struct {
	// Title is what the App calls the file.
	Title string `json:"title"`
	// After is the ID of the block the file follows; see appkit.Placement.
	After string `json:"after,omitempty"`
}

// artifactShownFile is the App a file is added to. A saved version never
// changes, so what is planned on it holds as long as it is the latest one.
type artifactShownFile struct {
	name, title, after string
	files              map[string]artifacts.VersionFile
	taken              map[string]bool
	// mediaType is empty until the file is here; its name is then a guess.
	mediaType string
	// download: the file is a 3D model that cannot be drawn.
	download bool
	// Decided by place.
	path, screen string
}

const maxFileTitle = 120

func (h *PageHandler) artifactShownFile(ctx context.Context, k artifacts.VersionKey, base int64, name string, show artifactFileShow, auth artifacts.VersionAuthorize) (*artifactShownFile, error) {
	refuse := func(status int, code, message string) error {
		return &artifactSourceError{status, code, "", message + " Nothing was saved."}
	}
	title := strings.TrimSpace(norm.NFC.String(show.Title))
	if n := utf8.RuneCountInString(title); n == 0 || n > maxFileTitle {
		return nil, refuse(http.StatusBadRequest, "file_title", fmt.Sprintf("Give the file a name of 1 to %d characters.", maxFileTitle))
	}
	manifest, latest, err := h.artifactProjectStore(ctx).ReadVersionWithHead(ctx, k, base, auth)
	if err != nil {
		return nil, err
	}
	// The version after base may be this very request, whose answer was lost.
	if latest != base && latest != base+1 {
		return nil, artifacts.ErrVersionConflict
	}
	if _, ok := manifest.Files[appkit.EntryPoint]; !ok || manifest.EntryPoint != appkit.EntryPoint {
		return nil, refuse(http.StatusConflict, "app_required", "Only an App made of blocks can show a file by itself.")
	}
	types, err := attachedFileTypes(ctx, h.db, k, base)
	if err != nil {
		return nil, err
	}
	out := &artifactShownFile{name: name, title: title, after: show.After, files: manifest.Files, taken: map[string]bool{}}
	for file := range types {
		out.taken[strings.ToLower(file)] = true
	}
	for file := range manifest.Files {
		out.taken[strings.ToLower(file)] = true
	}
	if _, err = out.place(); err != nil && latest != base {
		return nil, artifacts.ErrVersionConflict
	}
	return out, err
}

// place decides the path and the place of the file and returns the new
// app.json.
func (s *artifactShownFile) place() (*artifacts.SourceEdit, error) {
	s.path = s.freePath()
	refuse := func(code, message string) error {
		return &artifactSourceError{http.StatusConflict, code, "", message + " Nothing was saved."}
	}
	source := s.files[appkit.EntryPoint]
	content, screen, err := appkit.Insert(source.Content, appkit.Placement{After: s.after, Title: s.title, Path: s.path, Picture: s.picture(), Download: s.download})
	var full *appkit.FullError
	switch {
	case errors.As(err, &full):
		return nil, refuse("app_blocks_full", full.Message)
	case errors.Is(err, appkit.ErrNoPlace):
		return nil, refuse("app_no_place", "The App has no such place for the file.")
	case err != nil:
		return nil, err
	}
	s.screen = screen
	next := make(map[string]artifacts.VersionFile, len(s.files))
	for name, file := range s.files {
		next[name] = file
	}
	source.Content = content
	next[appkit.EntryPoint] = source
	if err = appkit.CheckFiles(next).Err(); err != nil {
		return nil, err
	}
	return &artifacts.SourceEdit{Path: appkit.EntryPoint, Content: content}, nil
}

// arrived takes over what the file is, once it is staged. A 3D model that
// cannot be drawn is kept as a file to download, and problem says why.
func (s *artifactShownFile) arrived(stage *artifactFileStage) (problem string, err error) {
	file := stage.files[0]
	s.mediaType = file.MediaType
	if s.picture() || !strings.EqualFold(path.Ext(s.path), ".glb") {
		return "", nil
	}
	err = stage.checkModel()
	var refused *glb.Error
	if errors.As(err, &refused) && refused.Problem != glb.ProblemDamaged {
		s.download = true
		return refused.Problem, nil
	}
	return "", modelRefusal(err, file.Path)
}

func (s *artifactShownFile) picture() bool {
	if s.mediaType == "" {
		return uploadedPicture(s.name, nil)
	}
	return uploadedPictureTypes[s.mediaType] != ""
}

// uploadedPictureTypes are the pictures an upload keeps, and what the server
// calls them.
var uploadedPictureTypes = map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif"}

// freePath is a path nothing has yet, made of the name of the file.
func (s *artifactShownFile) freePath() string {
	name := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`?#:`, r) {
			return '-'
		}
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, norm.NFC.String(path.Base(strings.ReplaceAll(s.name, `\`, "/"))))
	extension := path.Ext(name)
	if utf8.RuneCountInString(extension) > 12 {
		extension = ""
	}
	stem := []rune(strings.TrimSpace(strings.TrimSuffix(name, extension)))
	if len(stem) > 80 {
		stem = stem[:80]
	}
	base := strings.TrimSpace(string(stem))
	if strings.Trim(base, "./") == "" {
		base = "file"
	}
	folder := "docs/"
	switch strings.ToLower(extension) {
	case ".dxf":
		folder = "drawings/"
	case ".glb":
		folder = "models/"
	}
	if extension = strings.TrimSpace(extension); s.picture() {
		// The kept copy can be of another type than what was sent.
		if folder, extension = "photos/", uploadedPictureTypes[s.mediaType]; extension == "" {
			extension = ".jpg"
		}
	}
	out := folder + base + extension
	for n := 2; s.taken[strings.ToLower(out)]; n++ {
		out = fmt.Sprintf("%s%s-%d%s", folder, base, n, extension)
	}
	return out
}
