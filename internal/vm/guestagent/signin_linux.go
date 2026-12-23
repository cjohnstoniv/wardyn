// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// CheckNoSwap refuses a guest with any swap on (a swap partition, a swap file or zram): every line
// of the kernel's swap list after its header is one. The sign-in store is a tmpfs, which the kernel
// pages out only to swap.
func CheckNoSwap(swaps string) error {
	f, err := os.Open(swaps)
	if err != nil {
		return fmt.Errorf("read the guest's swap list: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var on []string
	for n := 0; sc.Scan(); n++ {
		if line := strings.TrimSpace(sc.Text()); n > 0 && line != "" {
			on = append(on, strings.Fields(line)[0])
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read the guest's swap list: %w", err)
	}
	if len(on) > 0 {
		return fmt.Errorf("the guest has swap on (%s): the image contract allows no swap and no zram", strings.Join(on, ", "))
	}
	return nil
}

// MountSignInStore mounts an empty tmpfs, owned by the agent user and mode 0700, over each of
// SignInPaths under home, read-only when off. A missing path is made first, its new directories
// the agent's; a path that is a symbolic link, or under one, is refused.
func MountSignInStore(home string, off bool) error {
	flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
	if off {
		flags |= unix.MS_RDONLY
	}
	opts := fmt.Sprintf("mode=0700,uid=%d,gid=%d", AgentUID, AgentGID)
	for _, rel := range SignInPaths {
		p := filepath.Join(home, rel)
		fd, err := agentDir(home, rel)
		if err != nil {
			return err
		}
		err = unix.Mount("tmpfs", fdPath(fd), "tmpfs", flags, opts)
		_ = unix.Close(fd)
		if err != nil {
			return fmt.Errorf("mount a tmpfs at %s: %w", p, err)
		}
	}
	return nil
}

// agentDir opens home/rel and returns its fd, each directory it adds 0700 and the agent user's. home is walked by
// pinnedDir, and every directory below it is opened from its parent's descriptor in the same way, so no link the
// agent left in its home is followed.
func agentDir(home, rel string) (int, error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := pinnedDir("/", home)
	if err != nil {
		return -1, err
	}
	at := home
	for _, part := range strings.Split(rel, "/") {
		at = filepath.Join(at, part)
		next, err := unix.Openat(fd, part, flags, 0)
		if errors.Is(err, unix.ENOENT) {
			if err = unix.Mkdirat(fd, part, 0o700); err == nil {
				err = unix.Fchownat(fd, part, AgentUID, AgentGID, unix.AT_SYMLINK_NOFOLLOW)
			}
			if err == nil {
				next, err = unix.Openat(fd, part, flags, 0)
			}
		}
		_ = unix.Close(fd)
		switch {
		case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR):
			return -1, fmt.Errorf("%s is a symbolic link or not a directory: %w", at, ErrUnsafeParent)
		case err != nil:
			return -1, fmt.Errorf("%s: %w", at, err)
		}
		fd = next
	}
	return fd, nil
}
