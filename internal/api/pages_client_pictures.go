package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/photo"
)

// Places in the files of a release. An attached file is kept as it came, and a
// photo from a phone can hold the place where it was taken, also inside a PDF,
// a 3D model, an Office document or an archive, as can a video. Before clients get one, the approval reads the
// chosen files by their content, whatever they are called.

// clientPicture is a picture, or a file with pictures, that stops the approval.
type clientPicture struct {
	Path string `json:"path"`
	// CanClean: remove_location makes a copy without it. Otherwise Message says
	// what to do.
	CanClean bool `json:"can_clean"`
	// CanAccept: the owner may let clients have the file as it is, by its path
	// in accept_location.
	CanAccept bool   `json:"can_accept"`
	Message   string `json:"message,omitempty"`
}

const (
	clientVideoMessage     = "This is a video or a recording. It can hold the place where it was made, which Crewship can't check or remove."
	clientEmbeddedMessage  = "This file, or a picture inside it, can show where it was made. Crewship can't remove that here."
	clientUncheckedMessage = "Crewship can't read everything inside this file, so a picture in it may show where it was taken."
)

type clientPicturesError struct{ pictures []clientPicture }

func (e *clientPicturesError) Error() string {
	paths := make([]string, len(e.pictures))
	for i, p := range e.pictures {
		paths[i] = p.Path
	}
	return "These files can show clients where they were made: " + strings.Join(paths, ", ") + ". Remove the location, leave the files out, or confirm those that can't be checked. Nothing was approved."
}

// withClientPictures calls approve when no file can show a location. With
// remove it cleans the pictures that have one and gives approve the copies,
// which go under the same paths. When approve fails they are removed again.
// accept names files the owner lets through as they are; approve gets those
// that needed it. A picture that can be cleaned or replaced is not one of them.
func (h *PageHandler) withClientPictures(ctx context.Context, k artifacts.VersionKey, files []artifacts.AttachedFile, remove bool, accept []string, approve func(cleaned []artifacts.AttachedFile, accepted []string) error) error {
	ctx, cancel := context.WithTimeout(ctx, artifactFilesImportTimeout)
	defer cancel()
	found := &clientPicturesError{}
	var clean []artifacts.AttachedFile
	var accepted []string
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return clientPicturesLate(err)
		}
		picture, err := h.clientPicture(ctx, k, file)
		if err != nil {
			return clientPicturesLate(err)
		}
		if picture != nil && picture.CanAccept && slices.Contains(accept, file.Path) {
			accepted = append(accepted, file.Path)
		} else if picture != nil {
			found.pictures = append(found.pictures, *picture)
			remove = remove && picture.CanClean
			clean = append(clean, file)
		}
	}
	if len(clean) == 0 {
		return approve(nil, accepted)
	}
	if !remove {
		return found
	}
	place, err := photo.Begin()
	if err != nil {
		return err
	}
	defer place.End()
	stage, err := newArtifactFileStage(h.db, h.logger, h.storagePath, k.WorkspaceID)
	if err != nil {
		return err
	}
	defer stage.discard()
	for _, file := range clean {
		blob, err := openArtifactFileBlob(h.storagePath, k.WorkspaceID, file)
		if err != nil {
			return clientFileUnreadable(file.Path)
		}
		cleaned, err := place.Clean(ctx, blob)
		_ = blob.Close()
		var refused *photo.Error
		if errors.As(err, &refused) {
			return &clientPicturesError{[]clientPicture{{Path: file.Path, Message: refused.Message}}}
		}
		if err != nil {
			return clientPicturesLate(err)
		}
		// Where the file came from stays with it; its type may be another one.
		file.MediaType = cleaned.Large.MediaType
		if err = stage.add(ctx, file, bytes.NewReader(cleaned.Large.Data)); err != nil {
			return clientPicturesLate(err)
		}
	}
	place.End() // others need not wait for the database
	return stage.publish(ctx, func(cleaned []artifacts.AttachedFile) error { return approve(cleaned, accepted) })
}

func clientPicturesLate(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return &artifactSourceError{http.StatusGatewayTimeout, "artifact_files_timeout", "", "Checking the files took too long, so nothing was approved. Try again with fewer of them."}
	}
	return err
}

func clientFileUnreadable(path string) error {
	return &artifactSourceError{http.StatusConflict, "artifact_file_missing", path, "The file " + path + " can't be read on the server. Attach it again, or leave it out. Nothing was approved."}
}

// clientPicture returns nil for a file that can't show a location, as far as
// this server knows files.
func (h *PageHandler) clientPicture(ctx context.Context, k artifacts.VersionKey, file artifacts.AttachedFile) (*clientPicture, error) {
	blob, err := openArtifactFileBlob(h.storagePath, k.WorkspaceID, file)
	if err != nil {
		return nil, clientFileUnreadable(file.Path)
	}
	defer blob.Close()
	head := make([]byte, photo.HeadBytes)
	n, _ := io.ReadFull(blob, head)
	head = head[:n:n]
	picture := photo.IsPicture(head)
	if !picture && (photo.IsVideo(file.Path, head) || strings.HasPrefix(file.MediaType, "video/") || strings.HasPrefix(file.MediaType, "audio/")) {
		return &clientPicture{Path: file.Path, CanAccept: true, Message: clientVideoMessage}, nil
	}
	if !picture && !photo.IsDocument(head) {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(blob, artifacts.MaxAttachedFileBytes))
	if err != nil {
		return nil, clientFileUnreadable(file.Path)
	}
	body = append(head, body...)
	if !picture {
		found := photo.Embedded(ctx, body)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case found == photo.HasLocation:
			return &clientPicture{Path: file.Path, CanAccept: true, Message: clientEmbeddedMessage}, nil
		case found == photo.Unchecked:
			return &clientPicture{Path: file.Path, CanAccept: true, Message: clientUncheckedMessage}, nil
		}
		return nil, nil
	}
	found, blocked := photo.Location(ctx, body)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !found {
		return nil, nil
	}
	out := &clientPicture{Path: file.Path, CanClean: blocked == nil}
	if blocked != nil {
		out.Message = blocked.Error()
	}
	return out, nil
}
