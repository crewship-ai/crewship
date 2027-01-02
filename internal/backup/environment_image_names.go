package backup

import (
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"
)

// maxImageNameFileBytes bounds a saved image's manifest.json, index.json or
// repositories file. A single image's files are a few hundred bytes.
const maxImageNameFileBytes = 1 << 20

// imageNameFile reports an archive entry docker or podman load reads image
// names from: manifest.json (RepoTags), index.json (the OCI layout's name
// annotations) and repositories (the legacy layout).
func imageNameFile(p string) bool {
	switch strings.TrimPrefix(p, "./") {
	case "manifest.json", "index.json", "repositories":
		return true
	}
	return false
}

// imageNameBase reports an entry whose last element is a naming file's
// name, wherever it sits in the archive.
func imageNameBase(p string) bool {
	return imageNameFile(path.Base(strings.TrimSuffix(p, "/")))
}

// readImageNameFile reads one naming file of n bytes into memory.
func readImageNameFile(r io.Reader, n int64) ([]byte, error) {
	if n < 0 || n > maxImageNameFileBytes {
		return nil, fmt.Errorf("%d bytes is too large for an image naming file", n)
	}
	body, err := io.ReadAll(io.LimitReader(r, n))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) != n {
		return nil, fmt.Errorf("read %d of %d bytes", len(body), n)
	}
	return body, nil
}

// checkImageNames refuses a naming file that gives the loaded image any name
// but want. docker load moves every name the archive lists onto the loaded
// image, so one extra name in a crafted bundle would re-point a tag other
// containers run from. It returns how many names the file gives.
func checkImageNames(p string, body []byte, want string) (int, error) {
	foreign := func(name string) error {
		return fmt.Errorf("backup: environment archive %s names image %q; only %s may be loaded, so the environment is refused", p, name, want)
	}
	invalid := func(err error) error {
		return fmt.Errorf("backup: environment archive %s is not a saved image's naming file: %v", p, err)
	}
	count := 0
	switch strings.TrimPrefix(p, "./") {
	case "manifest.json":
		var manifests []struct {
			RepoTags []string `json:"RepoTags"`
		}
		if err := json.Unmarshal(body, &manifests); err != nil {
			return 0, invalid(err)
		}
		for _, m := range manifests {
			for _, tag := range m.RepoTags {
				if !sameImageName(tag, want) {
					return 0, foreign(tag)
				}
				count++
			}
		}
	case "index.json":
		var index struct {
			Manifests []struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"manifests"`
		}
		if err := json.Unmarshal(body, &index); err != nil {
			return 0, invalid(err)
		}
		_, wantTag, _ := strings.Cut(want, ":")
		for _, m := range index.Manifests {
			if name, ok := m.Annotations["io.containerd.image.name"]; ok {
				if !sameImageName(name, want) {
					return 0, foreign(name)
				}
				count++
			}
			if ref, ok := m.Annotations["org.opencontainers.image.ref.name"]; ok {
				// The OCI annotation holds the tag alone; some writers put
				// the whole reference there.
				if ref != wantTag && !sameImageName(ref, want) {
					return 0, foreign(ref)
				}
				count++
			}
		}
	case "repositories":
		var repos map[string]map[string]string
		if err := json.Unmarshal(body, &repos); err != nil {
			return 0, invalid(err)
		}
		for repo, tags := range repos {
			for tag := range tags {
				if name := repo + ":" + tag; !sameImageName(name, want) {
					return 0, foreign(name)
				}
				count++
			}
		}
	}
	return count, nil
}

// sameImageName compares an image name as an archive spells it with want,
// accepting the spellings Docker Hub and Podman qualify a short name with.
func sameImageName(name, want string) bool {
	for _, prefix := range []string{"docker.io/library/", "index.docker.io/library/", "docker.io/", "index.docker.io/", "localhost/"} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			name = rest
			break
		}
	}
	return name == want
}
