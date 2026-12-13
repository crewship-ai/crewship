package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/crewship-ai/crewship/internal/quota"
)

var snapshotEntryName = regexp.MustCompile(`^[a-f0-9]{64}\.(ext4|json)$`)
var snapshotNamespace = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

// snapshotFutureEntryName is an entry a newer Crewship could add beside the
// ext4 image and its metadata (another file kind of the same snapshot).
var snapshotFutureEntryName = regexp.MustCompile(`^[a-f0-9]{64}\.[a-z0-9]{1,16}$`)

// serviceSnapshotTooNew reports a service snapshot section this reader does
// not know as written by a newer Crewship, not as damage.
func serviceSnapshotTooNew(what string) error {
	return fmt.Errorf("%w: the service snapshot section has %s, which a newer Crewship wrote; upgrade Crewship to restore this bundle", ErrFormatTooNew, what)
}

func (p *ExtractedPayload) extractServiceSnapshot(ctx context.Context, tr io.Reader, hdr *tar.Header, name string, total *int64) error {
	name = strings.TrimPrefix(name, serviceSnapshotsPrefix)
	if !snapshotEntryName.MatchString(name) || hdr.Typeflag != tar.TypeReg {
		if hdr.Typeflag == tar.TypeReg && snapshotFutureEntryName.MatchString(name) {
			return serviceSnapshotTooNew("a ." + strings.SplitN(name, ".", 2)[1] + " entry")
		}
		return fmt.Errorf("backup: invalid service snapshot entry")
	}
	if len(p.serviceImages)+len(p.serviceMetadata) >= 8192 {
		return fmt.Errorf("backup: excessive service snapshots")
	}
	id := strings.SplitN(name, ".", 2)[0]
	if strings.HasSuffix(name, ".json") {
		if hdr.Size <= 0 || hdr.Size > 4096 {
			return fmt.Errorf("backup: invalid service snapshot metadata size")
		}
		if _, exists := p.serviceMetadata[id]; exists {
			return fmt.Errorf("backup: duplicate service snapshot metadata")
		}
		raw, err := io.ReadAll(io.LimitReader(RestoreBufferedReader(ctx, tr), 4097))
		if err != nil {
			return err
		}
		var meta serviceSnapshot
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&meta); err != nil {
			if field, ok := unknownJSONField(err); ok {
				return serviceSnapshotTooNew("metadata field " + field)
			}
			return fmt.Errorf("backup: invalid service snapshot metadata")
		}
		var trailing any
		if decoder.Decode(&trailing) != io.EOF {
			return fmt.Errorf("backup: trailing service snapshot metadata")
		}
		if meta.name() != id || quota.Validate(meta.key(), meta.Bytes) != nil || !snapshotNamespace.MatchString(meta.Namespace) || !snapshotEntryName.MatchString(meta.SHA256+".json") || (meta.DesiredState != "running" && meta.DesiredState != "stopped") || meta.IntentVersion < 1 {
			return fmt.Errorf("backup: invalid service snapshot identity")
		}
		p.serviceMetadata[id] = meta
		return nil
	}
	if hdr.Size < quota.MinBytes || hdr.Size > quota.MaxBytes || hdr.Size%(1<<20) != 0 || *total > 1<<40-hdr.Size {
		return fmt.Errorf("backup: service image exceeds capacity bounds")
	}
	if _, exists := p.serviceImages[id]; exists {
		return fmt.Errorf("backup: duplicate service image")
	}
	*total += hdr.Size
	file, err := p.storageOrDefault().CreateTemp(ctx, p.tempDir, "quota-image-*.ext4")
	if err != nil {
		return err
	}
	if _, err = io.CopyN(RestoreWriter(ctx, file), tr, hdr.Size); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	p.serviceImages[id] = file.Name()
	return nil
}

// unknownJSONField extracts the field name from the error DisallowUnknownFields
// produces (`json: unknown field "x"`), which encoding/json does not type.
// Only a plain field name is echoed; anything else is named generically.
func unknownJSONField(err error) (string, bool) {
	field, ok := strings.CutPrefix(err.Error(), "json: unknown field ")
	if !ok {
		return "", false
	}
	if !plainJSONField.MatchString(field) {
		return "(unnamed)", true
	}
	return field, true
}

var plainJSONField = regexp.MustCompile(`^"[A-Za-z0-9_]{1,64}"$`)

// validateServiceSnapshotArchive runs before every DB write or provider call,
// including dry-run. Counts, exact raw lengths and SHA-256 are all mandatory.
func (p *ExtractedPayload) validateServiceSnapshotArchive(ctx context.Context, count int) error {
	if count < 0 || count != len(p.serviceImages) || count != len(p.serviceMetadata) {
		return fmt.Errorf("backup: service snapshot section count mismatch")
	}
	for id, meta := range p.serviceMetadata {
		path, ok := p.serviceImages[id]
		if !ok {
			return fmt.Errorf("backup: missing service image")
		}
		f, err := p.storageOrDefault().Open(ctx, path)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, io.LimitReader(&restoreReadGuard{ctx: ctx, r: f, b: readBudget(ctx), decoded: true}, meta.Bytes+1))
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n != meta.Bytes || hex.EncodeToString(h.Sum(nil)) != meta.SHA256 {
			return fmt.Errorf("backup: service image checksum mismatch")
		}
	}
	return nil
}
