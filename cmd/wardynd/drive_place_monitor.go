// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "context"

// drivePlaceMonitor is what startDrivePlaceMonitor starts: api.Server's rolling sample of the database's other
// clients, which a drive place write reads and its alarm reports from while any drive has a place.
type drivePlaceMonitor interface {
	RunDrivePlaceMonitor(ctx context.Context)
}

// startDrivePlaceMonitor starts the monitor once on this replica, with the replica's own context. Every replica runs
// it (not only the sweeper leader): a place write is answered from the replica it reaches, and an older server is a
// client of the database whichever replica sees it.
func startDrivePlaceMonitor(ctx context.Context, m drivePlaceMonitor) {
	go goSafe("drive.place.monitor", func() { m.RunDrivePlaceMonitor(ctx) })
}
