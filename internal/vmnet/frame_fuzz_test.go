// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package vmnet

import (
	"bytes"
	"testing"
)

// FuzzGuestFrame: a guest writes every byte of its frames, so the length framing, the frame filter and the DHCP
// reader take any input without a panic. Run as a test it runs the seeds only.
func FuzzGuestFrame(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 14, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 8, 0})
	f.Add([]byte{0, 0, 0, 14, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 8, 6})
	f.Add([]byte{0, 1, 0, 15})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})
	f.Add(dhcpRequestFrame(dhcpDiscover, 7))
	f.Fuzz(func(t *testing.T, in []byte) {
		buf := make([]byte, maxFrame)
		fr, err := readFrame(bytes.NewReader(in), buf)
		if err != nil {
			fr = in
		}
		if len(fr) >= minFrame {
			filterFrame(fr)
		}
		if isDHCPRequest(in) { // the relay parses a frame only after this check
			parseDHCP(in)
		}
	})
}
