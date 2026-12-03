// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package agentconfig

import "golang.org/x/sys/unix"

// renameNoReplace renames from under fromfd to to under tofd, failing with EEXIST when to exists, in one call.
func renameNoReplace(fromfd int, from string, tofd int, to string) error {
	return unix.Renameat2(fromfd, from, tofd, to, unix.RENAME_NOREPLACE)
}
