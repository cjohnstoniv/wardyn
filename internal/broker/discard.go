// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// discardMinted revokes a credential that was minted and then not returned to
// its issuer. Only github_token has an issuer-side revoke; git_pat, ssh_key and
// api_key are no-ops by design, not omissions. Best effort: failures are logged,
// never returned, so they don't mask the caller's own error. The revoke is
// detached from ctx, under the probe token's short hand-back bound: a caller
// that hung up is exactly when the token would otherwise stay live. runID and
// grantID name the token on the warning: m.GrantID is unset until the commit.
func (b *Broker) discardMinted(ctx context.Context, runID, grantID uuid.UUID, m Minted) {
	if b.github == nil || m.Kind != types.GrantGitHubToken || m.Token == "" {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refRevokeTimeout)
	defer cancel()
	if err := b.github.Revoke(rctx, m.Token); err != nil {
		class, status := githubErrClass(err)
		slog.WarnContext(ctx, "broker: discarded github token could not be revoked; it stays live until GitHub expires it",
			"run_id", runID, "grant_id", grantID, "jti", m.JTI, "class", class, "status", status)
	}
}
