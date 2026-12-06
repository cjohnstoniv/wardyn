// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"math"
	"sync/atomic"
)

// orgSpoolVersion is the spool record version runnerd's organisation stores, as its last AUTH_OK in this process
// said: 1 until the first connect, so a runner that starts offline grants no call spans. The sink's accept and the
// replay read it; onChange runs whenever it changes, so a live proxy session whose grant of call spans or named
// version no longer matches is ended and reconnects to the accept the new version gives, in either direction.
type orgSpoolVersion struct {
	v        atomic.Int32
	onChange func(from, to int)
}

// Set records v, read as at least 1. The first AUTH_OK after a start compares with 1 too: a proxy reads its grant only
// at its accept, so a session accepted before that connect keeps version 1's grant until it reconnects, and the sink
// ends only the sessions whose grant the new version changes (renegotiate). A first version of 1 changes nothing.
func (o *orgSpoolVersion) Set(v int) {
	v = min(max(v, 1), math.MaxInt32)
	from := max(int(o.v.Swap(int32(v))), 1)
	if v != from && o.onChange != nil {
		o.onChange(from, v)
	}
}

// Get is the version, never below 1.
func (o *orgSpoolVersion) Get() int { return max(int(o.v.Load()), 1) }

// connectHook is RunnerHooks.SpoolVersion: it records the version an AUTH_OK named and tells the replay (set).
//
//lint:ignore U1000 used by the docker build (production_docker.go)
func (o *orgSpoolVersion) connectHook(set func(int)) func(int) {
	return func(v int) {
		o.Set(v)
		set(o.Get())
	}
}
