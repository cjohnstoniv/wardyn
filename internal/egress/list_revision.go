// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// ListRevision names an allowlist: "sha256:" and the lower-case hex of the sha256 of its entries, sorted and joined
// by a newline. The same entries in any order are the same revision, so a row can say which list it was checked
// against and a reader can recompute it.
func ListRevision(lines []string) string {
	sorted := slices.Clone(lines)
	slices.Sort(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return "sha256:" + hex.EncodeToString(sum[:])
}
