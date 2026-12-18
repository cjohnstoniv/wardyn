// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// githubPermissionCeiling is the branch-confinement maximum for github_token
// grants: contents and pull_requests up to "write", nothing stronger.
// Requested permissions are intersected DOWN to this; narrowing is fine.
var githubPermissionCeiling = map[string]string{
	"contents":      "write",
	"pull_requests": "write",
	"metadata":      "read", // implicitly granted by GitHub; record it explicitly
}

// permissionRank orders GitHub permission access levels for clamping.
var permissionRank = map[string]int{"read": 1, "write": 2, "admin": 3}

// clampGitHubPermissions intersects requested permissions DOWN to the
// branch-confinement ceiling. Keys outside the ceiling are dropped (fail
// closed); values stronger than the ceiling are reduced to it; a key whose level
// is not read, write or admin (empty, "none", anything else) is left out, so it
// holds nothing. The ceiling's metadata:read is always included so clone/fetch
// works. This NEVER widens.
func clampGitHubPermissions(requested map[string]string) map[string]string {
	out := map[string]string{"metadata": "read"}
	for perm, maxLevel := range githubPermissionCeiling {
		req, ok := requested[perm]
		if !ok {
			continue
		}
		if level, ok := minLevel(req, maxLevel); ok {
			out[perm] = level
		}
	}
	return out
}

// minLevel returns the weaker of two access levels (read < write < admin). A
// level outside those three has no rank, so it grants nothing: ok is false and
// the caller leaves the permission out.
func minLevel(a, b string) (level string, ok bool) {
	ra, oka := permissionRank[a]
	rb, okb := permissionRank[b]
	if !oka || !okb {
		return "", false
	}
	if ra <= rb {
		return a, true
	}
	return b, true
}

// ttlFor returns the minted credential TTL, clamped to defaultMaxTTL. A zero or
// over-max GrantSpec.TTLSeconds yields the 1h cap; narrowing is honored.
func ttlFor(spec types.GrantSpec) time.Duration {
	if spec.TTLSeconds <= 0 {
		return defaultMaxTTL
	}
	// Bound the seconds before scaling them: a huge stored value would overflow the Duration.
	if spec.TTLSeconds > int(defaultMaxTTL/time.Second) {
		return defaultMaxTTL
	}
	return time.Duration(spec.TTLSeconds) * time.Second
}

// GitPATUsername resolves the git username to pair with a brokered PAT for a
// non-GitHub host. An explicit override always wins; otherwise Azure DevOps
// (dev.azure.com and *.visualstudio.com) uses "pat" and everything else uses
// "oauth2".
func GitPATUsername(host, override string) string {
	if override != "" {
		return override
	}
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "dev.azure.com" || strings.HasSuffix(h, ".visualstudio.com") {
		return "pat"
	}
	return "oauth2"
}

// newJTI returns a fresh, opaque credential id for the audit/revocation join.
func newJTI() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand should not fail; fall back to a uuid so we never panic.
		return uuid.NewString()
	}
	return hex.EncodeToString(b[:])
}

// defaultTrustDomain is the SPIFFE trust domain a Broker names runs under until
// WithTrustDomain says otherwise; it matches the embedded provider's default.
const defaultTrustDomain = "wardyn.local"

// spiffeForRun builds the canonical run SPIFFE id used as the audit actor when
// the caller claims are synthesized (e.g. a run-scoped approval-path mint /
// revoke cascade), under the deployment's trust domain.
func spiffeForRun(trustDomain string, runID uuid.UUID) string {
	return "spiffe://" + trustDomain + "/agent-run/" + runID.String()
}
