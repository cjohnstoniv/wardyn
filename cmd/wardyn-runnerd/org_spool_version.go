// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"math"
	"sync/atomic"
)

// orgSpoolVersion is the spool record version runnerd's organisation stores, as its last AUTH_OK in this process
// said: 1 until the first connect, so a runner that starts offline grants no call spans. The sink's accept and the
// replay read it; onChange runs whenever a version already known changes, so a live proxy session whose grant of
// call spans or named version no longer matches is ended and reconnects to the accept the new version gives, in
// either direction. The value before the first connect is unknown, not version 1: the first AUTH_OK after a start
// sets it without calling onChange, so a restart does not reconnect every live proxy once.
type orgSpoolVersion struct {
	v        atomic.Int32
	onChange func(from, to int)
}

// Set records v, read as at least 1.
func (o *orgSpoolVersion) Set(v int) {
	v = min(max(v, 1), math.MaxInt32)
	prev := int(o.v.Swap(int32(v)))
	if prev != 0 && v != prev && o.onChange != nil {
		o.onChange(prev, v)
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
