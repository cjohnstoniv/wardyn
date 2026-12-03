// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix && !linux && !darwin

package agentconfig

import "errors"

// fdMount has no way here to tell a mount of the home's own device from the home, so nothing is installed.
func fdMount(int) (mount, error) {
	return mount{}, errors.New("this system cannot tell which mount a folder is on")
}
