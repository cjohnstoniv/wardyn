// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package headerfold compares HTTP header names the way the most lenient server reads them. Servers
// differ: some fold '_' to '-', some map every byte that is not a letter or digit to '_', and all
// ignore case. A strip that removes a header must remove every spelling some server would read as
// that header, so it compares names after Fold.
package headerfold

// Fold returns name reduced to its ASCII letters and digits, lower-cased: "X-Wardyn-Caller",
// "X_Wardyn_Caller" and "x.wardyn.caller" all fold to "xwardyncaller".
func Fold(name string) string {
	b := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b = append(b, c)
		case c >= 'A' && c <= 'Z':
			b = append(b, c+('a'-'A'))
		}
	}
	return string(b)
}
