// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"sync"
)

// ProxyProver keeps at most one proof of a proxy image going: the one for the image now in use. Starting another
// image's proof ends the earlier one's reads at once, so a superseded mirror is not read again for as long as the
// process lives, and nothing the earlier proof finds late is acted on. Starting the image already being proven changes
// nothing. The zero value is ready.
type ProxyProver struct {
	mu      sync.Mutex
	gen     uint64
	image   string
	running bool
	cancel  context.CancelFunc
}

// Start proves w.Image as StartProxyProof does, in the background, for as long as ctx (the runner's lifetime) lasts
// and the image is still the one last started. w.OnProven runs only while that is so.
func (p *ProxyProver) Start(ctx context.Context, w ProxyProofWatch) {
	if w.Image == "" {
		return
	}
	p.mu.Lock()
	if p.running && p.image == w.Image {
		p.mu.Unlock()
		return
	}
	if p.cancel != nil {
		p.cancel()
	}
	rctx, cancel := context.WithCancel(ctx)
	p.gen++
	gen := p.gen
	p.image, p.running, p.cancel = w.Image, true, cancel
	p.mu.Unlock()

	if onProven := w.OnProven; onProven != nil {
		w.OnProven = func() {
			p.mu.Lock()
			current := p.gen == gen && rctx.Err() == nil
			p.mu.Unlock()
			if current {
				onProven()
			}
		}
	}
	go func() {
		defer func() {
			cancel()
			p.mu.Lock()
			if p.gen == gen {
				p.running = false
			}
			p.mu.Unlock()
		}()
		attempt := proofAttemptFor(rctx, w)
		if attempt() && rctx.Err() == nil {
			retryProof(rctx, w.Retry, attempt)
		}
	}()
}
