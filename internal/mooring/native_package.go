package mooring

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"strings"
	"unicode/utf8"
)

// An Office file (.pptx) starts with the same bytes as every other ZIP, so its kind names the
// content type of its main part instead. The check reads the ZIP directory and
// [Content_Types].xml only, and bounds what the archive may unpack to: the limits of a workbook.
const (
	maxPackageEntries   = 10_000
	maxPackageBytes     = 512 << 20
	maxPackagePartRatio = 200
)

// checkNativePackage reports whether raw is an Office package whose main part has the content type
// mainType. A macro-enabled, encrypted or malformed package is refused.
func checkNativePackage(raw []byte, mainType string) error {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil || len(zr.File) == 0 {
		return ErrNativeFileKind
	}
	if len(zr.File) > maxPackageEntries {
		return ErrNativeFileUnpacks
	}
	parts := make(map[string]bool, len(zr.File))
	var types *zip.File
	var total uint64
	for _, f := range zr.File {
		name, clean := f.Name, path.Clean(f.Name)
		lower := strings.ToLower(name)
		if name == "" || len(name) > 260 || !utf8.ValidString(name) || strings.ContainsAny(name, "\x00\\") ||
			strings.HasPrefix(name, "/") || clean == ".." || strings.HasPrefix(clean, "../") || parts[lower] ||
			f.Flags&0x1 != 0 || !f.Mode().IsRegular() && !f.Mode().IsDir() || path.Base(lower) == "vbaproject.bin" {
			return ErrNativeFileKind
		}
		parts[lower] = true
		// The archive reader stops at the declared size, so the declared sizes are the limit.
		if f.UncompressedSize64 > maxPackageBytes {
			return ErrNativeFileUnpacks
		}
		if total += f.UncompressedSize64; total > maxPackageBytes {
			return ErrNativeFileUnpacks
		}
		if f.UncompressedSize64 > 1<<20 && f.UncompressedSize64/max(f.CompressedSize64, 1) > maxPackagePartRatio {
			return ErrNativeFileUnpacks
		}
		if name == "[Content_Types].xml" {
			types = f
		}
	}
	if types == nil || types.UncompressedSize64 > maxContentTypesBytes {
		return ErrNativeFileKind
	}
	main, err := packageMainPart(types, mainType)
	if err != nil || main == "" || !parts[main] {
		return ErrNativeFileKind
	}
	return nil
}

// packageMainPart is the lower-case ZIP name of the part [Content_Types].xml gives mainType.
func packageMainPart(types *zip.File, mainType string) (string, error) {
	rc, err := types.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()
	d := xml.NewDecoder(io.LimitReader(rc, maxContentTypesBytes))
	main := ""
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return main, nil
		}
		if err != nil {
			return "", err
		}
		el, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		var part, contentType string
		for _, a := range el.Attr {
			switch a.Name.Local {
			case "PartName":
				part = a.Value
			case "ContentType":
				contentType = a.Value
			}
		}
		if strings.Contains(strings.ToLower(contentType), "macroenabled") {
			return "", ErrNativeFileKind
		}
		if el.Name.Local == "Override" && main == "" && strings.EqualFold(contentType, mainType) {
			main = strings.ToLower(strings.TrimPrefix(part, "/"))
		}
	}
}
