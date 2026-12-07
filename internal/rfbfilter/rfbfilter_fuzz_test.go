// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package rfbfilter

import (
	"io"
	"testing"
)

// FuzzClientFrames: the browser's WebSocket frames are hostile input to the frame checks. Run as a test it runs the
// seeds only.
func FuzzClientFrames(f *testing.F) {
	f.Add([]byte{})
	f.Add(clientFrame(0x82, []byte{0, 1, 2}))
	f.Add(clientFrame(0x81, []byte("text")))
	f.Add(closeFrame(1000, "bye"))
	f.Add(closeFrame(1005, ""))
	f.Add(append(clientFrame(0x02, []byte("a")), clientFrame(0x80, []byte("b"))...))
	f.Add([]byte{0x82, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, in []byte) {
		_, _ = io.Copy(io.Discard, CheckClientFrames(&fakeBackend{chunks: [][]byte{in}}))
	})
}

// FuzzServerStream: the desktop server's bytes (the RFB handshake, then its messages) are read through the relay's
// parser, and no input may panic it. Run as a test it runs the seeds only.
func FuzzServerStream(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("RFB 003.008\n"))
	f.Add([]byte("RFB 003.008\n\x01\x01"))
	f.Add([]byte("RFB 003.003\n\x00\x00\x00\x01"))
	f.Add([]byte("RFB 003.008\n\x00\x00\x00\x00\x04fail"))
	f.Add([]byte("RFB 003.008\n\x01\x02\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, in []byte) {
		c := Wrap(&fakeBackend{chunks: [][]byte{in}}, Rules{PasteIn: true}, func(Event) {}, func(error) {})
		_, _ = io.Copy(io.Discard, c)
	})
}
