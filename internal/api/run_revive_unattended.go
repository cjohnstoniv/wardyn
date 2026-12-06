// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// raiseRevivedUnattended sets cfg.Unattended on a revive when the run is one nobody drives (not interactive) and its
// revived rules now include a require-review path, as dispatch decides it (runUnattended). A restriction can add
// review paths to a run stored without any: left as stored, the proxy would hold its push for an approval the run's
// owner is not there to give, where an unattended run's push is refused. It never lowers the marker. As in
// raiseRevivedPushHoldRemovals, a config sealed per entry carries the run-wide rules in PushRuleBase.
func raiseRevivedUnattended(run types.AgentRun, cfg *proxy.Config) {
	if cfg.Unattended || run.Interactive {
		return
	}
	policy := cfg.Policy
	if policy.PushRules == nil {
		policy.PushRules = cfg.PushRuleBase
	}
	cfg.Unattended = pushReviewRules(policy, cfg.PushRuleSets)
}
