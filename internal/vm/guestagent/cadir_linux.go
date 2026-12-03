// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// openCADir returns the fd of dir, the run's CA directory, made sticky and world-writable (1777) so every exec
// reads the files in it and none replaces them. dir is absolute and clean; its parent (/tmp in a guest, a
// directory the agent user can write) is walked from anchor by pinnedDir, which follows no link. The directory
// is opened from the parent's descriptor with O_NOFOLLOW|O_DIRECTORY, made there first when missing, and its
// owner is read from the descriptor it was opened as: root's (trustedOwnerUID in tests) or the open is refused
// with ErrUnsafeParent before anything changes. A directory made by Mkdirat is no more trusted than one that
// was there: the agent user can swap the name between the make and the open, so the owner is read either way,
// and the mode is set on the descriptor, never by path.
func openCADir(anchor, dir string) (int, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return -1, fmt.Errorf("%q: not an absolute, clean directory path", dir)
	}
	parent, name := filepath.Split(dir)
	pfd, err := pinnedDir(anchor, filepath.Clean(parent))
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(pfd) }()
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(pfd, name, flags, 0)
	if errors.Is(err, unix.ENOENT) {
		err = unix.Mkdirat(pfd, name, 0o755)
		if err == nil || errors.Is(err, unix.EEXIST) {
			fd, err = unix.Openat(pfd, name, flags, 0)
		}
	}
	switch {
	case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR): // a link: darwin says ELOOP, Linux ENOTDIR
		return -1, fmt.Errorf("%q: a link or not a directory: %w", dir, ErrUnsafeParent)
	case err != nil:
		return -1, fmt.Errorf("%q: %w", dir, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("%q: %w", dir, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || (st.Uid != 0 && st.Uid != trustedOwnerUID) {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("%q is uid %d's, not root's: %w", dir, st.Uid, ErrUnsafeParent)
	}
	if err := unix.Fchmod(fd, 0o777|unix.S_ISVTX); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("%q: %w", dir, err)
	}
	return fd, nil
}
