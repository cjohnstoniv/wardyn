// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package auditsign

import (
	"context"
	"log/slog"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auditreceipt"
)

// Layout 3 is written only while every live replica can sign it. A replica of an earlier release would refuse
// a layout 3 statement and latch on it as a foreign row; a FIPS replica signs layout 2 only. So each replica
// writes a capability row every CapabilityBeat, and the signer writes layout 3 only when every live server
// replica has a row seen within CapabilityFresh that names the hybrid set (or CapNone). A missing or stale row
// means not capable.

// Capability is the capability rows as the signer reads and writes them (cmd/wardynd adapts the store).
type Capability interface {
	// Announce records this replica's capability, seen now.
	Announce(ctx context.Context, algSet string) error
	// AllHybrid reports whether every live server replica has a row seen within fresh naming AlgHybrid or
	// CapNone (all), and else whether every replica that has not is starting: no row, and its oldest session
	// younger than fresh.
	AllHybrid(ctx context.Context, fresh time.Duration) (all, starting bool, err error)
}

// CapNone is the capability of a replica that signs no checkpoint (signing off, or no key): it cannot write a
// layout 2 checkpoint after a layout 3 one, so it does not hold layout 3 back.
const CapNone = "none"

// CapabilityBeat is how often a replica writes its capability row; CapabilityFresh is how old a row may be and
// still count.
const (
	CapabilityBeat  = 15 * time.Second
	CapabilityFresh = time.Minute
)

// CapabilityOf is what a replica with key announces: CapNone without a key, AlgHybrid when it can sign layout
// 3, else AlgEd25519.
func CapabilityOf(key *Key) string {
	switch {
	case key == nil:
		return CapNone
	case key.CanSignHybrid():
		return auditreceipt.AlgHybrid
	default:
		return auditreceipt.AlgEd25519
	}
}

// RunCapability announces algSet every CapabilityBeat until ctx ends, the first at once. A failed write is
// logged and retried at the next beat; the row then goes stale, which only holds layout 3 back.
func RunCapability(ctx context.Context, c Capability, algSet string) {
	t := time.NewTicker(CapabilityBeat)
	defer t.Stop()
	for {
		if err := c.Announce(ctx, algSet); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "wardynd: audit checkpoint: could not write this replica's signing capability row; trying next beat", slog.Any("err", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
