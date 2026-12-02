// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
)

// macJavaScript is the builder the agent account runs on every Init: its state directory is MacJavaDir/java, and its
// exit status says whether this Init's store was published.
func macJavaScript() string {
	return "j=" + MacJavaDir + "/java\n" + javatrust.ShPrepare + javatrust.ShBuild + javaScriptTail
}

// macJavaWorkDir makes root (MacJavaRoot) and the agent account's directory in it, "agent", 0700 and owned by uid
// and gid, without a path call that could be redirected: root's walk opens each component from its parent's
// descriptor with O_NOFOLLOW and refuses a link or a directory anyone else can change (walkDir); "agent" is made and
// opened from the descriptor of root, which only root can change; and its owner and mode are set on its descriptor
// (fchown, fchmod). An existing "agent" is the directory a previous Init made.
func macJavaWorkDir(root string, uid, gid uint32) error {
	pfd, err := walkDir("the Java trust directory", root, 0o755, nil)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(pfd) }()
	if err := unix.Fchmod(pfd, 0o755); err != nil {
		return fmt.Errorf("the Java trust directory: %w", err)
	}
	if err := unix.Mkdirat(pfd, "agent", 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("the Java trust directory: %w", err)
	}
	fd, err := unix.Openat(pfd, "agent", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("the Java trust directory: agent: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Fchown(fd, int(uid), int(gid)); err != nil {
		return fmt.Errorf("the Java trust directory: %w", err)
	}
	if err := unix.Fchmod(fd, 0o700); err != nil {
		return fmt.Errorf("the Java trust directory: %w", err)
	}
	return nil
}

// macJavaCheck is macJavaWorkDir's read-only counterpart, for an Init that builds nothing but must still clean: it
// reports whether the agent account's directory exists, creating nothing, and refuses with the same checks on every
// ancestor (a link, or a directory anyone but root can change, ErrUnsafeParent), on "agent" itself (a link or not a
// directory) and on its owner (it must be uid's). A missing directory is not an error: there is nothing to clean.
func macJavaCheck(root string, uid uint32) (bool, error) {
	pfd, err := walkDir("the Java trust directory", root, 0, nil)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(pfd) }()
	fd, err := unix.Openat(pfd, "agent", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("the Java trust directory: agent: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, fmt.Errorf("the Java trust directory: %w", err)
	}
	if st.Uid != uid {
		return false, fmt.Errorf("the Java trust directory: agent is uid %d's: %w", st.Uid, ErrUnsafeParent)
	}
	return true, nil
}
