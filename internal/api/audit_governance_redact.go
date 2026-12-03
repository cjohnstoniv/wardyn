// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// auditGovernanceWithheld is every run.policy.resolve data key a reader below the security tier is not served.
// domain_reasons is written by admins of units whose names the run's owner may not see; list_revisions names the
// chain's units and the list sources that keep their knobs.
var auditGovernanceWithheld = []string{"domain_reasons", "list_revisions"}

// withoutGovernanceDetail is evs as a reader below the security tier is served them: each run.policy.resolve row
// (its legacy name included) without the auditGovernanceWithheld keys, which are named in redacted_fields. It
// edits a copy; the stored row, the sinks and the security and super-admin reads keep the row whole.
func withoutGovernanceDetail(evs []types.AuditEvent) []types.AuditEvent {
	out := slices.Clone(evs)
	for i, ev := range out {
		if canonicalAction(ev.Action) != "run.policy.resolve" || len(ev.Data) == 0 {
			continue
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(ev.Data, &m) != nil || m == nil {
			continue
		}
		var redacted []string
		_ = json.Unmarshal(m[auditRedactedFieldsKey], &redacted)
		withheld := false
		for _, k := range auditGovernanceWithheld {
			if _, ok := m[k]; ok {
				delete(m, k)
				withheld = true
				if !slices.Contains(redacted, k) {
					redacted = append(redacted, k)
				}
			}
		}
		if !withheld {
			continue
		}
		slices.Sort(redacted)
		m[auditRedactedFieldsKey] = mustJSON(redacted)
		out[i].Data = mustJSON(m)
	}
	return out
}
