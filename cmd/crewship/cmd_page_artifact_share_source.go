package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
)

// maxArtifactShareSource bounds the snapshot of one version: 32 MiB of source,
// six bytes for each when all of it is escaped, and the history around it.
const maxArtifactShareSource = 256 << 20

// artifactShareSource is every file readers get with one version.
type artifactShareSource struct {
	Manifest struct {
		Version    int64  `json:"version" yaml:"version"`
		Entrypoint string `json:"entrypoint" yaml:"entrypoint"`
		Files      []struct {
			Path    string  `json:"path" yaml:"path"`
			Content *string `json:"content" yaml:"content"`
		} `json:"files" yaml:"files"`
	} `json:"manifest" yaml:"manifest"`
	Attached *[]struct {
		Path string `json:"path" yaml:"path"`
		Size *int64 `json:"size" yaml:"size"`
	} `json:"attached_files" yaml:"attached_files"`
}

// artifactSourceIsCode tells plain code by its name. Code can contain
// data too; anything else is likelier to, so it is named first. The web uses the same list (CODE_FILE).
func artifactSourceIsCode(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm", ".css", ".js", ".mjs", ".cjs", ".jsx", ".ts", ".tsx":
		return true
	}
	return false
}

// readArtifactShareSource fails on a list with a gap: nobody confirms files
// they were not told about.
func readArtifactShareSource(client *cli.Client, slug string, version int64) (*artifactShareSource, error) {
	resp, err := client.Get("/api/v1/pages/" + pagePathEscape(slug) + "/artifact?version=" + strconv.FormatInt(version, 10))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err = pageCheckError(resp); err != nil {
		return nil, err
	}
	var out artifactShareSource
	if err = json.NewDecoder(io.LimitReader(resp.Body, maxArtifactShareSource)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if out.Manifest.Version != version || out.Attached == nil {
		return nil, errors.New("the server's list is not complete")
	}
	seen := map[string]bool{}
	for _, f := range out.Manifest.Files {
		if f.Path == "" || f.Content == nil || seen[f.Path] {
			return nil, errors.New("the server's list is not complete")
		}
		seen[f.Path] = true
	}
	for _, f := range *out.Attached {
		if f.Path == "" || f.Size == nil {
			return nil, errors.New("the server's list is not complete")
		}
	}
	if !seen[out.Manifest.Entrypoint] {
		return nil, errors.New("the server's list is not complete")
	}
	return &out, nil
}

func (s *artifactShareSource) String() string {
	var code, other []string
	for _, f := range s.Manifest.Files {
		line := fmt.Sprintf("  %s (%d bytes)", artifactShareName(f.Path), len(*f.Content))
		if f.Path == s.Manifest.Entrypoint {
			line += ", opens first"
		}
		if artifactSourceIsCode(f.Path) {
			code = append(code, line)
		} else {
			other = append(other, line)
		}
	}
	attached := make([]string, 0, len(*s.Attached))
	for _, f := range *s.Attached {
		attached = append(attached, fmt.Sprintf("  %s (%d bytes)", artifactShareName(f.Path), *f.Size))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Readers can download the entire source of v%d, including files the app never opens.\n", s.Manifest.Version)
	for _, group := range []struct {
		title string
		lines []string
	}{{"Data and other files", other}, {"Code files, which can contain data too", code}, {"Attached files", attached}} {
		if len(group.lines) > 0 {
			fmt.Fprintf(&b, "%s (%d):\n%s\n", group.title, len(group.lines), strings.Join(group.lines, "\n"))
		}
	}
	return b.String()
}

// artifactShareName escapes characters that are not seen or turn the text
// around: they could make one name read as another, or as a line of its own.
func artifactShareName(name string) string {
	if quoted := strconv.Quote(name); quoted != `"`+name+`"` {
		return quoted
	}
	return name
}
