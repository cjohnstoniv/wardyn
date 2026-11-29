// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import "maps"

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

// domainReasonsDiffer reports whether two units' reasons differ, an absent map equal to an empty one.
func domainReasonsDiffer(a, b map[string]string) bool {
	return !(len(a) == 0 && len(b) == 0) && !maps.Equal(a, b)
}
