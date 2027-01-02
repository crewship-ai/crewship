package safepath

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestValidateCrewID(t *testing.T) {
	for _, id := range []string{"cmb3x9k2f0001qz8h4d7e6a5b", "crew-1", "scheduler-ws_1", "contract", "conversations-2"} {
		if got, err := ValidateCrewID(id); err != nil || got != id {
			t.Errorf("%q: %q, %v", id, got, err)
		}
	}
	for _, id := range []string{"", "..", "../a", "a/b", "conversations", "Conversations", "feature-cache", ".runtime", ".memory-locks"} {
		if _, err := ValidateCrewID(id); !errors.Is(err, ErrUnsafe) {
			t.Errorf("%q: err = %v, want ErrUnsafe", id, err)
		}
	}
}

// storageRootNames are the names the code gives to the storage directory.
var storageRootNames = map[string]bool{
	"basepath": true, "outputbasepath": true, "storagepath": true, "storagebasepath": true,
	"storageroot": true, "avatarroot": true, "attachmentroot": true, "conversationroot": true,
}

// notStorageFolders are matches whose directory is not the storage directory.
var notStorageFolders = map[string]string{
	"index.sqlite": "internal/memory/engine.go", // a memory directory
}

// A folder the server keeps directly in the storage directory must be on the
// list, or a crew could own it. The scan reads Join(<storage root>, "name", …)
// and x.<storage root> + "/name…"; a folder built in another way is not seen, so
// add it to the list by hand.
func TestSharedStorageFoldersAreListed(t *testing.T) {
	found := map[string]string{}
	for _, dir := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "testdata" || d.Name() == "node_modules") {
				return fs.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, name := range storageFolders(file) {
				found[name] = strings.TrimPrefix(filepath.ToSlash(path), "../../")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The scan must keep seeing both forms, or it proves nothing.
	for _, name := range []string{"conversations", "workspace-logos", "feature-cache"} {
		if found[name] == "" {
			t.Errorf("the scan no longer finds %q", name)
		}
	}
	for name, path := range found {
		if strings.HasPrefix(name, ".") || notStorageFolders[name] == path {
			continue
		}
		if !sharedStorageFolders[strings.ToLower(name)] {
			t.Errorf("%s uses the storage folder %q: add it to sharedStorageFolders", path, name)
		}
	}
}

func TestStorageFolderScan(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "x.go", `package x
func f() {
	filepath.Join(h.storageRoot, "one", id)
	safepath.JoinUnder(cfg.Storage.BasePath, "two")
	_ = cfg.Storage.BasePath + "/three/four"
	filepath.Join(other, "five")
	_ = cfg.Storage.BasePath + ")"
	_ = basePath + "/url"
}`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(storageFolders(file), " "); got != "one two three" {
		t.Fatalf("found %q", got)
	}
}

func storageFolders(file *ast.File) []string {
	var out []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if len(n.Args) < 2 || !isStorageRoot(n.Args[0]) {
				return true
			}
			if fn, ok := n.Fun.(*ast.SelectorExpr); ok && (fn.Sel.Name == "Join" || fn.Sel.Name == "JoinUnder") {
				if s, ok := literal(n.Args[1]); ok {
					out = append(out, firstFolder(s))
				}
			}
		case *ast.BinaryExpr:
			// Only a field: a plain basePath + "/x" is a URL in the CLI.
			if _, field := n.X.(*ast.SelectorExpr); !field {
				return true
			}
			if s, ok := literal(n.Y); ok && n.Op == token.ADD && isStorageRoot(n.X) && len(s) > 1 && s[0] == '/' {
				out = append(out, firstFolder(s[1:]))
			}
		}
		return true
	})
	return out
}

func isStorageRoot(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return storageRootNames[strings.ToLower(e.Name)]
	case *ast.SelectorExpr:
		return storageRootNames[strings.ToLower(e.Sel.Name)]
	}
	return false
}

func literal(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

func firstFolder(s string) string {
	first, _, _ := strings.Cut(filepath.ToSlash(s), "/")
	return first
}
