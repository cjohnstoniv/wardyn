// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package cliutil

import "testing"

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"simple": "'simple'", "it's": `'it'\''s'`, "has spaces": "'has spaces'",
		"": "''", "a'b'c": `'a'\''b'\''c'`, "/plain/path": "'/plain/path'",
	} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
