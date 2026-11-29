// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"maps"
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

// domainReasonsDiffer reports whether two units' reasons differ, an absent map equal to an empty one. Reasons are
// compared trimmed, as the server stores them, so a document reason with outer whitespace is not a change.
func domainReasonsDiffer(a, b map[string]string) bool {
	return !(len(a) == 0 && len(b) == 0) && !maps.Equal(trimmedReasons(a), trimmedReasons(b))
}

// trimmedReasons is m with each reason trimmed of outer whitespace.
func trimmedReasons(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = strings.TrimSpace(v)
	}
	return out
}
