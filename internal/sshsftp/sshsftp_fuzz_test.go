// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sshsftp

import (
	"io"
	"testing"
)

// FuzzReplyGuard: an sftp reply stream is read through the framer and the DATA guard, which hold bytes until a
// packet's type is known. It checks only that no input, in any read size, panics them; the DATA guarantee is
// pinned by TestSFTPReplyGuardStopsData. Run as a test it runs the seeds only.
func FuzzReplyGuard(f *testing.F) {
	f.Add([]byte{}, uint8(1))
	f.Add(packet(101, 4), uint8(3))
	f.Add(append(packet(101, 2), packet(TypeData, 9)...), uint8(2))
	f.Add([]byte{0, 0, 0, 0}, uint8(1))
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, TypeData}, uint8(4))
	f.Fuzz(func(t *testing.T, in []byte, n uint8) {
		g := &ReplyGuard{R: &chunked{b: in, n: int(n) + 1}}
		_, _ = io.Copy(io.Discard, g)
	})
}
