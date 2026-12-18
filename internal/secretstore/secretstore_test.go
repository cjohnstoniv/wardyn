// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package secretstore

import (
	"context"
	"testing"
)

func TestSplitVersion(t *testing.T) {
	for _, c := range []struct{ ref, obj, ver string }{
		{"https://v.vault.azure.net/secrets/w-a#2@0123abcd", "https://v.vault.azure.net/secrets/w-a#2", "0123abcd"},
		{"https://v.vault.azure.net/secrets/w-a#2", "https://v.vault.azure.net/secrets/w-a#2", ""},
		{"owner/name", "owner/name", ""},
		{"user@example/name", "user@example/name", ""},
		{"a@b#1@v1", "a@b#1", "v1"},
		{"a#1@v1@x", "a#1", "v1@x"},
		{"", "", ""},
	} {
		obj, ver := SplitVersion(c.ref)
		if obj != c.obj || ver != c.ver {
			t.Errorf("SplitVersion(%q) = %q, %q; want %q, %q", c.ref, obj, ver, c.obj, c.ver)
		}
	}
}

func TestKeepRecoverable(t *testing.T) {
	ctx := context.Background()
	if KeepRecoverable(ctx) {
		t.Fatal("a plain context keeps recoverable")
	}
	if !KeepRecoverable(WithKeepRecoverable(ctx)) {
		t.Fatal("WithKeepRecoverable is not seen")
	}
}
