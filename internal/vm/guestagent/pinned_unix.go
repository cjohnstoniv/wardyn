// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// macSystemLinks are the three links of macOS's sealed system volume, root's and not changeable by the agent
// account. A path under one is written through its target, so the walk below, which follows no link, still reaches
// /etc/codex and /var/run/wardyn.
var macSystemLinks = map[string]string{"etc": "private/etc", "var": "private/var", "tmp": "private/tmp"}

// resolveSystemLinks is the absolute, clean p with a leading /etc, /var or /tmp spelled through /private.
func resolveSystemLinks(p string) string {
	first, rest, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	to, ok := macSystemLinks[first]
	if !ok {
		return p
	}
	return filepath.Join("/", to, rest)
}

// pinnedDir opens dir, absolute and clean, below anchor and returns its fd. Every component is opened from its
// parent's descriptor with O_NOFOLLOW|O_DIRECTORY, so a link, or anything but a directory, anywhere on the path
// is refused with ErrUnsafeParent and nothing is made before it; a missing component is made 0755 on its
// parent's descriptor (mkdir -p), 0755 when that parent is one only root can change (parentTrusted) and the mkdir
// mode the umask leaves otherwise. The owner of an existing directory is not checked: the agent account owns its
// home and a link there is the threat, not the owner. A rename of a component afterwards cannot move the write,
// which goes through the returned descriptor. anchor is opened as it is, links followed: it is a path the caller
// trusts ("/", or a test fixture's directory).
func pinnedDir(anchor, dir string) (int, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return -1, fmt.Errorf("%q: not an absolute, clean path", dir)
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(anchor, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("%q: %w", anchor, err)
	}
	at := ""
	for _, comp := range strings.Split(dir, "/") {
		if comp == "" {
			continue
		}
		at += "/" + comp
		made := false
		next, err := unix.Openat(fd, comp, flags, 0)
		if errors.Is(err, unix.ENOENT) {
			trusted := parentTrusted(fd)
			err = unix.Mkdirat(fd, comp, 0o755)
			if err == nil || errors.Is(err, unix.EEXIST) {
				made = err == nil && trusted
				next, err = unix.Openat(fd, comp, flags, 0)
			}
		}
		_ = unix.Close(fd)
		switch {
		case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR): // a link: darwin says ELOOP, Linux ENOTDIR
			return -1, fmt.Errorf("%q: %q is a link or not a directory: %w", dir, at, ErrUnsafeParent)
		case err != nil:
			return -1, fmt.Errorf("%q: %w", at, err)
		}
		fd = next
		if made { // the umask narrowed Mkdirat's mode; in a parent only root writes, nothing else can be at this name
			if err := unix.Fchmod(fd, 0o755); err != nil {
				_ = unix.Close(fd)
				return -1, fmt.Errorf("%q: %w", at, err)
			}
		}
	}
	return fd, nil
}

// parentTrusted says whether the directory fd is one only root can change: root's (or trustedOwnerUID's, which
// tests set) and writable by no group or other. In any other parent the agent user can swap a name between
// Mkdirat and Openat, so the walk never changes the mode of what it opens there: it cannot tell the directory it
// made from one put in its place.
func parentTrusted(fd int) bool {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return false
	}
	return (st.Uid == 0 || st.Uid == trustedOwnerUID) && st.Mode&(unix.S_IWGRP|unix.S_IWOTH) == 0
}

// writePinned writes rel, absolute and clean, below anchor as replaceFile does, through its directory as
// pinnedDir opens it. A link or a non-directory among the parents refuses the write and leaves everything as it
// was; a link at rel itself is replaced, not followed.
func writePinned(anchor, rel string, perm os.FileMode, fill func(*os.File) error) error {
	dir, base := filepath.Split(rel)
	if base == "" || filepath.Clean(rel) != rel {
		return fmt.Errorf("%q: not an absolute, clean file path", rel)
	}
	fd, err := pinnedDir(anchor, filepath.Clean(dir))
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return replaceInDir(fd, filepath.Clean(dir), base, perm, fill)
}
