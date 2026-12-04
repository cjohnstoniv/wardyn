// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package enforcegate

import (
	"fmt"
	"io"
)

// Main refuses off Linux: the verifier runs only in a Linux agent pod.
func Main(_ []string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "wardyn-enforce: Linux only")
	return ExitUsage
}
