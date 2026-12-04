// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeIDMap(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestUserNSProbe is the in-pod half of the K-3 qualification: a user namespace's id maps pass, the host's own map
// fails, and a missing or unwritable directory fails, each with its reason on stderr.
func TestUserNSProbe(t *testing.T) {
	tmp := t.TempDir()
	userns := "         0    1048576      65536\n"
	host := "         0          0 4294967295\n"
	unmapped := "      1000    1048576      65536\n"
	rw := filepath.Join(tmp, "rw")
	if err := os.Mkdir(rw, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, uid, gid, dirs, want string
		code                       int
	}{
		{"user namespace, writable and read-only dirs", userns, userns, rw + ",ro:" + rw, "", 0},
		{"the host's uid map", host, userns, rw, "not in a user namespace", 1},
		{"the host's gid map", userns, host, rw, "not in a user namespace", 1},
		{"id 0 unmapped", unmapped, userns, rw, "maps no id 0", 1},
		{"missing directory", userns, userns, filepath.Join(tmp, "absent"), "list ", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			got := runUserNSProbe(tc.dirs, writeIDMap(t, tmp, "uid", tc.uid), writeIDMap(t, tmp, "gid", tc.gid), &stderr)
			if got != tc.code || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("code %d stderr %q, want code %d containing %q", got, stderr.String(), tc.code, tc.want)
			}
		})
	}
	if _, err := os.Stat(rw); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(rw, ".userns-probe-*")); len(left) != 0 {
		t.Fatalf("probe files left behind: %v", left)
	}
}

func TestUserNSProbeFlagIsOffByDefault(t *testing.T) {
	if *usernsProbeFlag != "" {
		t.Fatalf("flag default = %q", *usernsProbeFlag)
	}
}
