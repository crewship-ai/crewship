//go:build !windows

package localfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type ownedInfo struct {
	fs.FileInfo
	stat syscall.Stat_t
}

func (i ownedInfo) Sys() any { return &i.stat }

// The owner and the group count, each on its own.
func TestOwnerOf(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	own := *info.Sys().(*syscall.Stat_t)
	if err := ownerOf(f, ownedInfo{info, own}); err != nil {
		t.Errorf("the same owner: %v", err)
	}
	if os.Getuid() == 0 {
		return // root may give files away; TestSaveKeepsAForeignOwnerAsRoot covers it
	}
	foreign := own
	foreign.Uid += 12345
	if err := ownerOf(f, ownedInfo{info, foreign}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("another owner: %v", err)
	}
	foreign = own
	foreign.Gid += 54321
	if err := ownerOf(f, ownedInfo{info, foreign}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("another group: %v", err)
	}
}

func TestSaveKeepsAForeignOwnerAsRoot(t *testing.T) {
	// SKIP-WAIVER(#1977): only root can make a file of another user.
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	p, dir := savedFile(t, 0o664)
	name := filepath.Join(dir, "report.md")
	if err := os.Chown(name, 1001, 1001); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(context.Background(), savedKey, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if st := info.Sys().(*syscall.Stat_t); st.Uid != 1001 || st.Gid != 1001 {
		t.Errorf("owner %d:%d, want 1001:1001", st.Uid, st.Gid)
	}
	wantOnly(t, p, dir, "new")
}
