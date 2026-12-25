package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// regenerableOutputDirs are the top-level output-store directories that hold
// only copies the server rebuilds on its own, so an instance bundle does not
// carry them and a recover does not land them:
//
//   - .runtime (runtimestage.DirName): the bind-mountable copies of the
//     sidecar, entrypoint, managed launcher and the native agent CLI
//     generations, staged from the install at start and at crew launch. A
//     landed copy is not the immutable 0555 inode the agent start requires,
//     so carrying it breaks the recovered instance.
//   - feature-cache (server.go, Storage.BasePath + "/feature-cache"): the
//     downloaded devcontainer features. A missing entry is a cache miss and
//     is downloaded again; a landed one has lost the executable bit its
//     install scripts need.
var regenerableOutputDirs = []string{".runtime", "feature-cache"}

// cardPictureCopy is a small copy of an attached picture that the server keeps
// beside the original for library cards (api.cardPictureSuffix) and makes again
// when it is missing.
var cardPictureCopy = regexp.MustCompile(`^attachments/[^/]+/[0-9a-f]{2}/[0-9a-f]{64}\.card[0-9]+$`)

// carryRegenerableCaches lets a test build a bundle the way older releases
// did, with the caches inside it.
var carryRegenerableCaches = false

// regenerableStorePath reports whether rel (slash-separated, relative to the
// store root) lies in a regenerable cache of that store.
func regenerableStorePath(store, rel string) bool {
	if store != StoreOutput {
		return false
	}
	if cardPictureCopy.MatchString(rel) {
		return true
	}
	first, _, _ := strings.Cut(rel, "/")
	for _, d := range regenerableOutputDirs {
		if first == d {
			return true
		}
	}
	return false
}

// regenerableSkipDirs is the absolute paths of a store's regenerable caches,
// for copyTree's skip list.
func regenerableSkipDirs(store, src string) []string {
	if store != StoreOutput || src == "" || carryRegenerableCaches {
		return nil
	}
	abs, err := filepath.Abs(src)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(regenerableOutputDirs))
	for _, d := range regenerableOutputDirs {
		out = append(out, filepath.Join(abs, d))
	}
	return out
}

// cacheSkip counts the regenerable cache files a recover read but did not land.
type cacheSkip struct {
	files int
	bytes int64
}

// storeDirMode is the mode a recover gives a directory it creates in a store,
// the same one the server passes when it creates that directory itself:
//
//   - output/attachments/...: 0750 (api.storeAttachmentBlob).
//   - output/conversations: 0750 (conversation.Store, which also writes the
//     transcripts there).
//   - every other output directory: 0755. The docker provider creates the
//     crew output, workspace and crews/<id>/{shared,agents} directories with
//     0755 (prepareCrewDirs), the output root with localfs at 0775 and the
//     runtime staging dir at 0755; 0755 is the narrowest of them, and a
//     rootless runtime that maps the crew tree to another uid still lets the
//     server enter it.
//   - every other store keeps 0700.
//
// relDir is slash-separated and relative to the store root; "" is the root.
func storeDirMode(store, relDir string) os.FileMode {
	if store != StoreOutput {
		return 0o700
	}
	first, _, _ := strings.Cut(relDir, "/")
	if first == "attachments" || first == "conversations" {
		return 0o750
	}
	return 0o755
}

// mkdirStoreDirs creates the store root and every directory from it down to
// relDir that does not exist yet, each with storeDirMode. A directory that
// already exists (a --force recover over an old tree) is left as it is.
func mkdirStoreDirs(storeRoot, store, relDir string) error {
	if err := mkdirStoreDir(storeRoot, storeDirMode(store, "")); err != nil {
		return err
	}
	if relDir == "" || relDir == "." {
		return nil
	}
	cur, rel := storeRoot, ""
	for _, part := range strings.Split(relDir, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return fmt.Errorf("backup: refuse unsafe store path %q", relDir)
		}
		cur = filepath.Join(cur, part)
		if rel == "" {
			rel = part
		} else {
			rel += "/" + part
		}
		if err := mkdirStoreDir(cur, storeDirMode(store, rel)); err != nil {
			return err
		}
	}
	return nil
}

func mkdirStoreDir(dir string, mode os.FileMode) error {
	info, err := os.Lstat(dir)
	switch {
	case err == nil:
		if !info.IsDir() {
			return fmt.Errorf("backup: %s exists and is not a directory", dir)
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if err := os.Mkdir(dir, mode); err != nil {
		if errors.Is(err, os.ErrExist) {
			return mkdirStoreDir(dir, mode)
		}
		return err
	}
	// The process umask may be stricter than the server's; set the mode the
	// server asks for on the directory this recover just created.
	return os.Chmod(dir, mode)
}
