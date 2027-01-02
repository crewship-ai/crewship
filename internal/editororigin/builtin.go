package editororigin

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
)

// Packages are immutable, reviewed application code shipped with this binary.
// They pass exactly the same pin/file verification and CSP as external bundles.
//
//go:embed packages/*/*
var compiledPackages embed.FS

func (h *Handler) loadCompiledPackages() error {
	return h.loadPackages(compiledPackages, "packages")
}

// loadPackages snapshots verified files. A package may also supply an
// optional compressed representation on the first zstd request.
// The caller supplies only immutable release-owned packages.
func (h *Handler) loadPackages(source fs.FS, root string) error {
	entries, err := fs.ReadDir(source, root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		digest := entry.Name()
		if !IsDigest(digest) || !entry.IsDir() {
			return fmt.Errorf("invalid compiled package pin")
		}
		files, err := verifyBundle(digest, func(name string, limit int) ([]byte, error) {
			f, err := source.Open(path.Join(root, digest, name))
			if err != nil {
				return nil, err
			}
			defer f.Close()
			raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
			if len(raw) > limit {
				return nil, fmt.Errorf("compiled package exceeds limit")
			}
			return raw, err
		})
		if err != nil {
			return err
		}
		if source, ok := source.(interface{ OpenEditorZstd(string) (fs.File, error) }); ok {
			for name, f := range files {
				if f.contentType == wasmType && f.encoded != nil {
					filename := path.Join(root, digest, name)
					f.encoded.zstd.packaged = func(body []byte) []byte {
						stream, err := source.OpenEditorZstd(filename)
						if err != nil {
							return nil
						}
						defer stream.Close()
						return verifiedZstd(stream, body)
					}
				}
			}
		}
		loaded := h.newBundle(files)
		h.mu.Lock()
		h.bundles[digest] = loaded
		h.mu.Unlock()
	}
	return nil
}

// AddPackages verifies digest-named packages and serves them from now on,
// without a restart: the Word and Sheet editors installed after startup
// (#5315). The caller supplies only packages whose pin it trusts; each one
// passes exactly the same verification and CSP as a startup package.
func (h *Handler) AddPackages(source fs.FS) error {
	if h == nil || h.all || h.broken {
		return errors.New("the editor origin is disabled")
	}
	return h.loadPackages(source, ".")
}
