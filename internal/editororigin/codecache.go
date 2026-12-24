package editororigin

import (
	"bytes"
	_ "embed"
)

const wasmType = "application/wasm"

// codeCacheScript asks the host page for the editor's WebAssembly before the
// frame downloads it. Only same-host mode has it: a dedicated editor origin is
// not one Studio's own policy lets it read from.
//
//go:embed codecache.js
var codeCacheScript []byte

// newBundle completes verified files for serving. The pinned index.html stays
// as reviewed; what is served has the script above in front of it, allowed by
// its hash like the bundle's own inline scripts.
func (h *Handler) newBundle(files map[string]file) bundle {
	index := files["index.html"]
	if h.sameHost && wasmName(files) != "" {
		if head := bytes.Index(index.body, []byte("<head>")); head >= 0 {
			at := head + len("<head>")
			index.body = bytes.Join([][]byte{index.body[:at], []byte("<script>"), codeCacheScript, []byte("</script>"), index.body[at:]}, nil)
			index.encoded = newEncodings("index.html", index.body)
			files["index.html"] = index
		}
	}
	inline := ""
	for _, hash := range inlineScriptHashes(index.body) {
		inline += " " + hash
	}
	return bundle{files: files, inline: inline}
}

// wasmName is the bundle's WebAssembly file, "" unless it has exactly one.
func wasmName(files map[string]file) string {
	found := ""
	for name, f := range files {
		if f.contentType != wasmType {
			continue
		}
		if found != "" {
			return ""
		}
		found = name
	}
	return found
}

// CodeURL is the path of the WebAssembly the host page may keep for the bundle
// pinned by digest; "" when there is none or the editor has its own origin.
func (h *Handler) CodeURL(digest string) string {
	if !h.HasBundle(digest) || !h.sameHost {
		return ""
	}
	h.mu.RLock()
	name := wasmName(h.bundles[digest].files)
	h.mu.RUnlock()
	if name == "" {
		return ""
	}
	return SameHostPrefix + BundlePrefix + digest + "/" + name
}
