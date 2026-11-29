// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package vmnet

import (
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

func TestResetMemoryForgetsAfterItsWindowAndStaysBounded(t *testing.T) {
	now := time.Unix(1000, 0)
	m := newResetMemory(func() time.Time { return now })
	id := func(port uint16) stack.TransportEndpointID {
		return stack.TransportEndpointID{LocalPort: 2000, RemotePort: port}
	}
	a, b := id(40000), id(40001)

	m.add(a, 1)
	if !m.recent(a, 1) || m.recent(b, 1) {
		t.Fatalf("recent(a) = %v, recent(b) = %v, want true and false", m.recent(a, 1), m.recent(b, 1))
	}
	now = now.Add(resetWindow)
	if m.recent(a, 1) {
		t.Fatal("a reset is remembered past its window")
	}
	if _, ok := m.at[resetKey{a, 1}]; ok {
		t.Fatal("an expired reset stays in the map")
	}

	for i := 0; i < maxResets; i++ {
		m.add(id(uint16(i+1)), 1)
	}
	x := id(65535)
	m.add(x, 1)
	if m.recent(x, 1) || len(m.at) != maxResets {
		t.Fatalf("a full memory recorded a new reset: recent %v, len %d", m.recent(x, 1), len(m.at))
	}
	now = now.Add(resetWindow)
	m.add(x, 1)
	if !m.recent(x, 1) || len(m.at) != 1 {
		t.Fatalf("after the window the memory did not sweep: recent %v, len %d", m.recent(x, 1), len(m.at))
	}
}

// The same tuple with another initial sequence number is another attempt; a retransmit (the same number) is the
// remembered one. At capacity a new reset is not remembered, so its retransmit is decided afresh; once room is
// back, a new number on the same tuple gets a decision of its own.
func TestResetMemoryKeysOnTheSequenceNumberAndFullMemoryDropsNewEntries(t *testing.T) {
	now := time.Unix(1000, 0)
	m := newResetMemory(func() time.Time { return now })
	id := func(port uint16) stack.TransportEndpointID {
		return stack.TransportEndpointID{LocalPort: 2000, RemotePort: port}
	}
	a := id(40000)
	m.add(a, 7)
	if !m.recent(a, 7) || m.recent(a, 8) {
		t.Fatalf("recent(a, 7) = %v, recent(a, 8) = %v, want true and false", m.recent(a, 7), m.recent(a, 8))
	}

	for i := 0; i < maxResets-1; i++ { // a, plus these, fill it
		m.add(id(uint16(i+1)), 1)
	}
	x := id(65535)
	m.add(x, 5)
	if m.recent(x, 5) || len(m.at) != maxResets {
		t.Fatalf("a full memory remembered a new reset: recent %v, len %d", m.recent(x, 5), len(m.at))
	}
	now = now.Add(resetWindow)
	m.add(x, 9)
	if !m.recent(x, 9) || m.recent(x, 5) {
		t.Fatalf("after room came back: recent(x, 9) = %v, recent(x, 5) = %v, want true and false", m.recent(x, 9), m.recent(x, 5))
	}
}
