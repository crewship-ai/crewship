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
		return // root may give files away; TestSaveKeepsTheOwner covers it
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

// Root can make a file of another user. Anyone else can give a file to another
// of their own groups, which takes the same path through the save.
func TestSaveKeepsTheOwner(t *testing.T) {
	p, dir := savedFile(t, 0o664)
	name := filepath.Join(dir, "report.md")
	before, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	st := before.Sys().(*syscall.Stat_t)
	uid, gid := int(st.Uid), int(st.Gid)
	if os.Getuid() == 0 {
		uid, gid = 1001, 1001
	} else {
		groups, err := os.Getgroups()
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range groups {
			if g != gid && os.Chown(name, -1, g) == nil {
				gid = g
				break
			}
		}
		if gid == int(st.Gid) {
			t.Log("this user has one group only: the file keeps its own")
		}
	}
	if err := os.Chown(name, uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(context.Background(), savedKey, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if st := info.Sys().(*syscall.Stat_t); int(st.Uid) != uid || int(st.Gid) != gid {
		t.Errorf("owner %d:%d, want %d:%d", st.Uid, st.Gid, uid, gid)
	}
	wantOnly(t, p, dir, "new")
}
