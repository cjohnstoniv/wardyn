// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package agentconfig

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// statx is unix.Statx; a test replaces it to drive fdMount down its fallback branches.
var statx = unix.Statx

// fdMount is the mount the folder fd is on: its device and mount ID. A bind mount of a folder on the home's own
// device has its own mount ID, so it is told apart from the home. The ID is the kernel's for the open fd: from
// statx (STATX_MNT_ID, Linux 5.8), else from /proc/self/fdinfo/<fd> with the device from fstat, also when statx
// itself is missing or blocked (ENOSYS, EPERM). With neither, it is an error, and nothing is installed.
func fdMount(fd int) (mount, error) {
	var st unix.Statx_t
	err := statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &st)
	if err == nil && st.Mask&unix.STATX_MNT_ID != 0 {
		return mount{dev: unix.Mkdev(st.Dev_major, st.Dev_minor), id: strconv.FormatUint(st.Mnt_id, 10)}, nil
	}
	if err != nil && !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EPERM) {
		return mount{}, err
	}
	return fdinfoMount(fd)
}

// fdinfoMount is the mount the folder fd is on from fstat's device and the mnt_id the kernel lists for the fd in
// /proc/self/fdinfo.
func fdinfoMount(fd int) (mount, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return mount{}, err
	}
	b, err := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(fd))
	if err != nil {
		return mount{}, fmt.Errorf("the mount cannot be told: %v", err)
	}
	id, err := fdinfoMntID(string(b))
	if err != nil {
		return mount{}, err
	}
	return mount{dev: uint64(st.Dev), id: id}, nil
}

// fdinfoMntID is the mnt_id field of an fdinfo file's text. A missing or malformed one is an error.
func fdinfoMntID(s string) (string, error) {
	for _, line := range strings.Split(s, "\n") {
		v, ok := strings.CutPrefix(line, "mnt_id:")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return "", fmt.Errorf("the mount cannot be told: fdinfo mnt_id %q", strings.TrimSpace(v))
		}
		return strconv.FormatUint(n, 10), nil
	}
	return "", errors.New("the mount cannot be told: fdinfo has no mnt_id")
}
