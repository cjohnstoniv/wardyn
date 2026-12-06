// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package gitremote

import (
	"strings"
	"testing"
	"testing/iotest"
)

// ReadCapped stops at the cap, reads a short input whole even a byte at a time, and fails safe to nil on a read error.
func TestReadCapped(t *testing.T) {
	if got := string(ReadCapped(strings.NewReader("abcdef"), 4)); got != "abcd" {
		t.Errorf("over the cap: %q", got)
	}
	if got := string(ReadCapped(iotest.OneByteReader(strings.NewReader("abc")), 10)); got != "abc" {
		t.Errorf("under the cap, a byte at a time: %q", got)
	}
	if got := ReadCapped(iotest.ErrReader(iotest.ErrTimeout), 10); got != nil {
		t.Errorf("read error: %q, want nil", got)
	}
}
