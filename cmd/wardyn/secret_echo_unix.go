// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import "golang.org/x/sys/unix"

// echoOff stops the terminal on fd showing what is typed, leaving line editing and Ctrl-D as they are, and
// returns what puts it back. term.ReadPassword does not do: it reads one line and never reports Ctrl-D.
func echoOff(fd int) (func(), error) {
	old, err := unix.IoctlGetTermios(fd, getTermios)
	if err != nil {
		return nil, err
	}
	quiet := *old
	quiet.Lflag &^= unix.ECHO | unix.ECHONL
	if err := unix.IoctlSetTermios(fd, setTermios, &quiet); err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(fd, setTermios, old) }, nil
}
