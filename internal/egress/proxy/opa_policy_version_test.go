// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"strings"
	"testing"
)

// TestPolicyVersionFollowsTheReadersRecordVersion: a runner's sink writes policy_version, and a version-3 body,
// only when the runner's accept says it keeps version-3 records. An accept of 2 or less (a runner from before this
// field, whose organisation would refuse the row for good) gets the same rows with no field and no version above
// 2; an accept of 3 keeps it.
func TestPolicyVersionFollowsTheReadersRecordVersion(t *testing.T) {
	const version = "opa:wardyn-egress/1+0123456789ab"
	for _, tc := range []struct {
		accept int
		want   bool
	}{{0, false}, {1, false}, {2, false}, {3, true}} {
		p, rs, f, _ := runnerTraced(t, false, nil)
		p.sink.policyVersion = version
		acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: tc.accept}, 1)
		plainGet(t, p, nil)
		bodies := queued(t, rs)
		if len(bodies) == 0 {
			t.Fatalf("accept %d: no record queued", tc.accept)
		}
		for _, b := range bodies {
			if got := b.Decision.PolicyVersion; (got == version) != tc.want || (got != "" && got != version) {
				t.Errorf("accept %d: policy_version %q, want kept %v", tc.accept, got, tc.want)
			}
			if tc.want && b.V != 3 || !tc.want && b.V > 1 {
				t.Errorf("accept %d: body version %d (kept %v)", tc.accept, b.V, tc.want)
			}
		}
		rs.mu.Lock()
		for _, r := range rs.buf {
			if has := strings.Contains(string(r.body), `"policy_version"`); has != tc.want {
				t.Errorf("accept %d: body names policy_version %v, want %v: %s", tc.accept, has, tc.want, r.body)
			}
		}
		rs.mu.Unlock()
	}
}
