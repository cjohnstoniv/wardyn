// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "testing"

func TestDockerUserNSState(t *testing.T) {
	for _, tc := range []struct {
		opts []string
		want string
	}{
		{nil, "none"},
		{[]string{"name=seccomp,profile=builtin", "name=cgroupns"}, "none"},
		{[]string{"name=seccomp,profile=builtin", "name=userns"}, "remap"},
		{[]string{"name=rootless", "name=userns"}, "remap"},
	} {
		if got := DockerUserNSState(tc.opts); got != tc.want {
			t.Errorf("DockerUserNSState(%v) = %q, want %q", tc.opts, got, tc.want)
		}
	}
}
