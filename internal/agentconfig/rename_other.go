// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix && !linux && !darwin

package agentconfig

import "golang.org/x/sys/unix"

// renameNoReplace has no single call here, so nothing is installed: replacing is never risked.
func renameNoReplace(int, string, int, string) error { return unix.ENOSYS }
