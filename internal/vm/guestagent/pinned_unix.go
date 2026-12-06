// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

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

// trustDir opens dir, absolute and clean, below anchor for a root write the agent account can neither redirect
// nor change, and returns its fd: anchor and every directory below it down to dir must be rootOnlyDir, and none may
// be a link. A missing component is made on its parent's descriptor, which has just passed that check. dir and its
// parent (/private/var/wardyn) are Wardyn's and set 0755 even when they exist, so the agent account reaches the
// files; the system directories above them are never changed, and one the agent cannot search is refused
// (agentCanSearch).
func trustDir(anchor, dir string, agent *syscall.Credential) (int, error) {
	const what = "the trust directory"
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return -1, fmt.Errorf("%q: not an absolute, clean path", dir)
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(anchor, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("%q: %w", anchor, err)
	}
	err = rootOnlyDir(fd, what, "/")
	if err == nil {
		err = agentCanSearch(fd, "/", agent)
	}
	if err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	wardyns := filepath.Dir(dir)
	at := ""
	for _, comp := range strings.Split(dir, "/") {
		if comp == "" {
			continue
		}
		at += "/" + comp
		made := false
		next, err := unix.Openat(fd, comp, flags, 0)
		if errors.Is(err, unix.ENOENT) {
			err = unix.Mkdirat(fd, comp, 0o755)
			if err == nil || errors.Is(err, unix.EEXIST) {
				made = err == nil
				next, err = unix.Openat(fd, comp, flags, 0)
			}
		}
		_ = unix.Close(fd)
		switch {
		case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR): // a link: darwin says ELOOP, Linux ENOTDIR
			return -1, fmt.Errorf("%q: %q is a link or not a directory: %w", what, at, ErrUnsafeParent)
		case err != nil:
			return -1, fmt.Errorf("%q: %s: %w", what, at, err)
		}
		fd = next
		if made {
			err = unix.Fchmod(fd, 0o755) // the umask narrows Mkdirat's mode; only root can be at this name
		}
		if err == nil {
			err = rootOnlyDir(fd, what, at)
		}
		switch {
		case err != nil:
		case at == dir || at == wardyns:
			err = unix.Fchmod(fd, 0o755) // root's, as rootOnlyDir has just shown: an existing 0700 one is opened up
		default:
			err = agentCanSearch(fd, at, agent)
		}
		if err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
	}
	return fd, nil
}

// rootOnlyDir refuses the directory fd unless it is root's (trustedOwnerUID in tests) and writable by neither its
// group nor others, sticky bit or not: stricter than checkDir, which trusts wheel's and admin's write and a sticky
// world-writable directory, since the trust directory's files decide which TLS servers every run trusts.
func rootOnlyDir(fd int, what, at string) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("%q: %s: %w", what, at, err)
	}
	switch {
	case st.Uid != 0 && st.Uid != trustedOwnerUID:
		return fmt.Errorf("%q: %q is uid %d's: %w", what, at, st.Uid, ErrUnsafeParent)
	case st.Mode&(unix.S_IWGRP|unix.S_IWOTH) != 0:
		return fmt.Errorf("%q: %q is writable by others than its owner (mode %o): %w", what, at, st.Mode&0o7777, ErrUnsafeParent)
	}
	return nil
}

// ErrTrustUnreachable refuses a trust write the agent account could not read: a system directory above the trust
// directory, which Wardyn does not own and never changes, is not searchable by the agent.
var ErrTrustUnreachable = errors.New("a system directory above the trust directory is not searchable by the agent account")

// agentCanSearch refuses the directory fd unless agent may search it, taking the class the kernel takes: the
// owner's bits if agent owns it, else the group's if its group is agent's primary or a supplementary one, else
// others'. A nil agent (tests only, as Server.Cred) is taken as others. ACLs are not evaluated.
func agentCanSearch(fd int, at string, agent *syscall.Credential) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("%q: %w", at, err)
	}
	class, bit := "others", uint32(unix.S_IXOTH)
	switch {
	case agent == nil:
	case st.Uid == agent.Uid:
		class, bit = "its owner", unix.S_IXUSR
	case st.Gid == agent.Gid || slices.Contains(agent.Groups, st.Gid):
		class, bit = "its group", unix.S_IXGRP
	}
	if uint32(st.Mode)&bit == 0 {
		return fmt.Errorf("%q has mode %o, and the agent account, as %s, cannot search it: %w", at, st.Mode&0o7777, class, ErrTrustUnreachable)
	}
	return nil
}

// trustReachable is trustDir's check of the system directories alone, made before Init changes anything: anchor and
// each existing directory above dir's parent must be rootOnlyDir, not a link, and agentCanSearch. It makes and
// changes nothing; a missing one stops the walk, and trustDir makes it 0755 later.
func trustReachable(anchor, dir string, agent *syscall.Credential) error {
	const what = "the trust directory"
	fd, err := unix.Open(anchor, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%q: %w", anchor, err)
	}
	defer func() { _ = unix.Close(fd) }()
	at := "/"
	for _, comp := range strings.Split(filepath.Dir(filepath.Dir(dir)), "/") {
		if comp != "" {
			next, err := unix.Openat(fd, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			at = filepath.Join(at, comp)
			switch {
			case errors.Is(err, unix.ENOENT):
				return nil
			case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR):
				return fmt.Errorf("%q: %q is a link or not a directory: %w", what, at, ErrUnsafeParent)
			case err != nil:
				return fmt.Errorf("%q: %s: %w", what, at, err)
			}
			_ = unix.Close(fd)
			fd = next
		}
		if err := rootOnlyDir(fd, what, at); err != nil {
			return err
		}
		if err := agentCanSearch(fd, at, agent); err != nil {
			return err
		}
	}
	return nil
}

// writeTrusted writes name in dir below anchor, root's with mode perm, as replaceFile does, through trustDir's
// descriptor: the run's CA files, which the agent account reads and cannot change.
func writeTrusted(anchor, dir, name string, perm os.FileMode, agent *syscall.Credential, fill func(*os.File) error) error {
	fd, err := trustDir(anchor, dir, agent)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return replaceInDir(fd, dir, name, perm, fill)
}

// agentWardynDir makes home's .wardyn, below anchor, the agent account's plain folder: opened (or made) as pinnedDir
// opens a directory, then given to uid and gid and set 0700 on that descriptor (fchown, fchmod), so the agent
// config installer can stage there and record its outcome. A CA file a guest agent that predates MacTrustDir left
// there, root's, is removed through the same descriptor.
func agentWardynDir(anchor, home string, uid, gid uint32) error {
	fd, err := pinnedDir(anchor, filepath.Join(home, ".wardyn"))
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Fchown(fd, int(uid), int(gid)); err != nil {
		return fmt.Errorf("~/.wardyn: %w", err)
	}
	if err := unix.Fchmod(fd, 0o700); err != nil {
		return fmt.Errorf("~/.wardyn: %w", err)
	}
	for _, n := range macLegacyCAFiles {
		var st unix.Stat_t
		if unix.Fstatat(fd, n, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || (st.Uid != 0 && st.Uid != trustedOwnerUID) {
			continue
		}
		if err := unix.Unlinkat(fd, n, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("~/.wardyn/%s: %w", n, err)
		}
	}
	return nil
}
