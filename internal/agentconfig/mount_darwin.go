// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package agentconfig

import "golang.org/x/sys/unix"

// fdMount is the mount the folder fd is on: its device and the folder it is mounted on (statfs's f_mntonname),
// so a second mount of the home's own device is told apart from the home.
func fdMount(fd int) (mount, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return mount{}, err
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return mount{}, err
	}
	return mount{dev: uint64(st.Dev), id: unix.ByteSliceToString(fs.Mntonname[:])}, nil
}
