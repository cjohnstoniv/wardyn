// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package agentconfig

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// fdMount is the mount the folder fd is on: its device and mount ID. A bind mount of a folder on the home's own
// device has its own mount ID, so it is told apart from the home. The ID comes from statx (STATX_MNT_ID, Linux
// 5.8); a kernel that does not give it there is read from /proc/self/mountinfo by the folder's path. With
// neither, it is an error, and nothing is installed.
func fdMount(fd int) (mount, error) {
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &st); err != nil {
		return mount{}, err
	}
	m := mount{dev: unix.Mkdev(st.Dev_major, st.Dev_minor)}
	if st.Mask&unix.STATX_MNT_ID != 0 {
		m.id = strconv.FormatUint(st.Mnt_id, 10)
		return m, nil
	}
	id, err := mountInfoID(fd)
	m.id = id
	return m, err
}

// mountInfoID is the ID of the mount /proc/self/mountinfo lists for the folder fd: the one whose mount point is
// the longest that holds the folder's path, the last listed when one is mounted over another.
func mountInfoID(fd int) (string, error) {
	p, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return "", fmt.Errorf("the mount cannot be told: %v", err)
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return "", fmt.Errorf("the mount cannot be told: %v", err)
	}
	defer f.Close()
	id, best := "", -1
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) < 5 {
			continue
		}
		mp := unescapeMount(fs[4])
		if (p == mp || mp == "/" || strings.HasPrefix(p, mp+"/")) && len(mp) >= best {
			id, best = fs[0], len(mp)
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("the mount cannot be told: %v", err)
	}
	if id == "" {
		return "", errors.New("the mount cannot be told: no mount holds the folder")
	}
	return id, nil
}

// unescapeMount undoes mountinfo's octal escapes (\040 for a space, and the like).
func unescapeMount(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
