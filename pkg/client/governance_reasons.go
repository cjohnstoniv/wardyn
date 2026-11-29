// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"maps"
	"slices"
	"strings"
)

// withDomainReasons sets the request's reasons from p the way the locks are set: the document's map when it has
// one or the replaced unit had one, so an emptied map is sent as {} and clears; nothing otherwise, which keeps them.
func (r *GovernanceUnitRequest) withDomainReasons(p GovernanceUnit, replacing *GovernanceUnit) {
	if len(p.DomainReasons) == 0 && (replacing == nil || len(replacing.DomainReasons) == 0) {
		return
	}
	reasons := map[string]string{}
	maps.Copy(reasons, p.DomainReasons)
	r.DomainReasons = &reasons
}

// domainReasonsDiffer reports whether p's reasons would change the stored ones, an absent map equal to an empty one.
// It compares what the server keeps: reasons trimmed, and only those of entries in p's allowlist (the server drops a
// key naming any other entry), so neither outer whitespace nor such a key reads as a change on every apply.
func domainReasonsDiffer(stored map[string]string, p GovernanceUnit) bool {
	kept := keptReasons(p)
	return !(len(stored) == 0 && len(kept) == 0) && !maps.Equal(trimmedReasons(stored), kept)
}

// keptReasons is p's reasons as the server stores them: trimmed, for entries of p's allowlist only.
func keptReasons(p GovernanceUnit) map[string]string {
	listed := unitAllowlist(p)
	out := map[string]string{}
	for k, v := range p.DomainReasons {
		if slices.Contains(listed, k) {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// unitAllowlist is the list p's reasons are keyed by: the overlay's for a composed unit, the ceiling's otherwise.
func unitAllowlist(p GovernanceUnit) []string {
	if p.Overlay != nil {
		if p.Overlay.AllowedDomains == nil {
			return nil
		}
		return *p.Overlay.AllowedDomains
	}
	return p.Ceiling.AllowedDomains
}

// trimmedReasons is m with each reason trimmed of outer whitespace.
func trimmedReasons(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = strings.TrimSpace(v)
	}
	return out
}
