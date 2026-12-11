// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"net/http"
)

// RevokeSessionsOnly is RevokeSessions for one principal with only the session cut: their browser and CLI
// sign-ins end, and their personal API tokens and SSH keys keep working. POST /api/v1/sessions/revoke with
// sessions_only.
func (c *Client) RevokeSessionsOnly(ctx context.Context, sub string) error {
	return c.do(ctx, http.MethodPost, "/api/v1/sessions/revoke",
		map[string]any{"sub": sub, "sessions_only": true}, nil)
}
