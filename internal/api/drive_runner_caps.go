// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"slices"

	"github.com/google/uuid"
)

// runnerPlacedDriveCaps is what runner id last reported about drives kept on it, read through runnerCapsWithin
// (runner_inventory.go:151), which asks the replica holding the runner's session within ctx: whether it mounts them
// (runnerwire.Caps.Drives) and its runs namespaces. known is false when nothing this process can reach reports it.
func (s *Server) runnerPlacedDriveCaps(ctx context.Context, id uuid.UUID) (drives bool, namespaces []string, known bool) {
	caps, ok := s.runnerCapsWithin(ctx, id)
	if !ok {
		return false, nil, false
	}
	return caps.Drives, slices.Clone(caps.RunsNamespaces), true
}

// runnerMountsPlacedDrives reports whether runner id last reported that it mounts drives kept on it in namespace ns.
func (s *Server) runnerMountsPlacedDrives(ctx context.Context, id uuid.UUID, ns string) bool {
	drives, namespaces, known := s.runnerPlacedDriveCaps(ctx, id)
	return known && drives && slices.Contains(namespaces, ns)
}
