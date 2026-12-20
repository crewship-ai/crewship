package main

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func mountID(path string) (uint64, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &st); err != nil || st.Mask&unix.STATX_MNT_ID == 0 {
		return 0, errors.New("cannot establish snapshot mount identity")
	}
	return st.Mnt_id, nil
}

func preflight(root, instance, fingerprint string) error {
	return inspectMount(root, instance, fingerprint, 1001, 1001)
}

func inspectMount(root, instance, fingerprint string, uid, gid uint32) error {
	real, err := filepath.EvalSymlinks(root)
	if err != nil || !filepath.IsAbs(root) || root == "/" || real != root {
		return errors.New("provide a canonical absolute snapshot directory")
	}
	var fs unix.Statfs_t
	if unix.Statfs(root, &fs) != nil || fs.Flags&unix.ST_RDONLY == 0 {
		return errors.New("mount the offline snapshot read-only")
	}
	id, err := mountID(root)
	if err != nil {
		return err
	}
	return inspect(root, instance, fingerprint, uid, gid, func(path string) bool {
		current, err := mountID(path)
		return err == nil && current == id
	})
}
