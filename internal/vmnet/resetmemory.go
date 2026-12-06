// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package vmnet

import (
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// resetWindow is how long the relay answers a SYN it just reset, identified by its exact 4-tuple and its
// initial sequence number, with another reset, and with nothing else. The forwarder forgets a SYN when the
// relay completes it (tcp.ForwarderRequest.Complete), so a retransmit the guest sent before the reset reached
// it would otherwise arrive as a new flow: a second ask to the proxy, and an opaque slot held for it, which
// at the bound refuses a real flow as over the tunnel limit (#3932). A retransmit repeats its SYN's sequence
// number; a guest that connects again on the same source port (a new attempt, with a new sequence number)
// or on a new one is a new flow, which this usually does not match: a guest that binds a fixed source port and
// reconnects within the window can pick the same sequence number again.
const resetWindow = 10 * time.Second

// maxResets bounds the memory. Full, it records nothing new until an entry is older than resetWindow: a
// retransmit of a SYN dropped for want of room is a new flow, as before, and the guest's later attempt on
// the same tuple, with a new sequence number, gets its own decision once there is room.
const maxResets = 4096

// resetKey is one attempt: a 4-tuple and the initial sequence number of its SYN. The forwarder's request
// exposes only the tuple, so the number is the one synTable bound to this very request.
type resetKey struct {
	id  stack.TransportEndpointID
	isn uint32
}

// resetMemory is the SYNs the relay reset within resetWindow, by attempt (tuple and initial sequence
// number). It holds at most maxResets entries: at that size a new reset is not remembered (see maxResets).
type resetMemory struct {
	now func() time.Time
	mu  sync.Mutex
	at  map[resetKey]time.Time
}

func newResetMemory(now func() time.Time) *resetMemory {
	return &resetMemory{now: now, at: map[resetKey]time.Time{}}
}

// add records that id's SYN, with initial sequence number isn, is being answered with a reset. Call it
// before Complete(true).
func (m *resetMemory) add(id stack.TransportEndpointID, isn uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if len(m.at) >= maxResets {
		for k, t := range m.at {
			if now.Sub(t) >= resetWindow {
				delete(m.at, k)
			}
		}
		if len(m.at) >= maxResets {
			return
		}
	}
	m.at[resetKey{id, isn}] = now
}

// recent reports whether id's SYN with initial sequence number isn was reset within resetWindow.
func (m *resetMemory) recent(id stack.TransportEndpointID, isn uint32) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := resetKey{id, isn}
	t, ok := m.at[k]
	if ok && m.now().Sub(t) >= resetWindow {
		delete(m.at, k)
		return false
	}
	return ok
}

// synTable binds each SYN the forwarder admits to its initial sequence number. It mirrors the forwarder's
// in-flight set under one lock: a SYN is recorded exactly when HandlePacket admits it (its tuple is not in
// flight and the set is below max), and the entry goes in the same critical section as the request's
// Complete. So a second SYN on a tuple whose first decision is pending, which the forwarder ignores, never
// replaces the first's number, and the handler reads the number of the very SYN it was given.
type synTable struct {
	mu       sync.Mutex
	max      int
	inflight map[stack.TransportEndpointID]uint32
	next     func(stack.TransportEndpointID, *stack.PacketBuffer) bool
}

func newSynTable(max int, next func(stack.TransportEndpointID, *stack.PacketBuffer) bool) *synTable {
	return &synTable{max: max, inflight: map[stack.TransportEndpointID]uint32{}, next: next}
}

// handlePacket is the transport handler: the forwarder's HandlePacket, with the admitted SYN's number kept.
func (t *synTable) handlePacket(id stack.TransportEndpointID, pkt *stack.PacketBuffer) bool {
	hdr := header.TCP(pkt.TransportHeader().Slice())
	if len(hdr) < header.TCPMinimumSize || hdr.Flags()&(header.TCPFlagSyn|header.TCPFlagAck) != header.TCPFlagSyn {
		return t.next(id, pkt)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, busy := t.inflight[id]
	room := !busy && len(t.inflight) < t.max
	if ok := t.next(id, pkt); !ok || !room {
		return ok
	}
	t.inflight[id] = hdr.SequenceNumber()
	return true
}

// isn is the initial sequence number of the SYN admitted for id, which stays until its request completes.
func (t *synTable) isn(id stack.TransportEndpointID) uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inflight[id]
}

// complete completes r and ends its entry, as one step with respect to handlePacket.
func (t *synTable) complete(r *tcp.ForwarderRequest, sendReset bool) {
	id := r.ID()
	t.mu.Lock()
	defer t.mu.Unlock()
	r.Complete(sendReset)
	delete(t.inflight, id)
}
