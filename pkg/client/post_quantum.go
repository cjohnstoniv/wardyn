// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The post-quantum posture: every Wardyn link with its configured policy, how its group is observed and what
// authenticates it, and the groups this replica saw.
type (
	PostQuantumPostureView = types.PostQuantumPosture
	PostQuantumLink        = types.PostQuantumLink
	PostQuantumGroup       = types.PostQuantumGroup
)

// PostQuantumPosture is GET /api/v1/post-quantum/posture (security tier). It changes nothing.
func (c *Client) PostQuantumPosture(ctx context.Context) (PostQuantumPostureView, error) {
	var out PostQuantumPostureView
	err := c.do(ctx, http.MethodGet, "/api/v1/post-quantum/posture", nil, &out)
	return out, err
}
