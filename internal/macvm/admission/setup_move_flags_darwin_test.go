// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package admission

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestUserAppendFlagIsTheSystemsValue(t *testing.T) {
	if flagUserAppend != unix.UF_APPEND {
		t.Fatalf("flagUserAppend = %#x, want %#x", flagUserAppend, unix.UF_APPEND)
	}
}
