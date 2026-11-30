// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A stored, mapped runner_resident git_pat or ssh_key grant naming an egress
// list credential as its token, its key or its known_hosts is skipped before the
// store is read, so the value never reaches the run's runner. A mapped grant
// naming an ordinary key still mints, so the mapping itself is proved.
func TestAuthorResidentMints_ReservedNameIsNeverRead(t *testing.T) {
	s, run, listCred, reads := residentReservedFixture(t)
	grant := func(kind types.GrantKind, scope string) types.CredentialGrant {
		return types.CredentialGrant{ID: uuid.New(), RunID: run.ID, Delivery: types.GrantDeliveryResident,
			Spec: types.GrantSpec{Kind: kind, Scope: json.RawMessage(scope)}}
	}
	pat := grant(types.GrantGitPAT, `{"host":"git.corp.test","secret_name":"`+listCred+`"}`)
	key := grant(types.GrantSSHKey, `{"host":"a.corp.test","key_secret_ref":"`+listCred+`"}`)
	hosts := grant(types.GrantSSHKey, `{"host":"b.corp.test","key_secret_ref":"op-key","known_hosts_secret_ref":"`+listCred+`"}`)
	plain := grant(types.GrantSSHKey, `{"host":"c.corp.test","key_secret_ref":"op-key"}`)
	spec := runner.SandboxSpec{Env: map[string]string{
		"WARDYN_GIT_PAT_GRANTS": `{"git.corp.test":"` + pat.ID.String() + `"}`,
		"WARDYN_SSH_GRANTS": `{"a.corp.test":"` + key.ID.String() + `","b.corp.test":"` + hosts.ID.String() +
			`","c.corp.test":"` + plain.ID.String() + `"}`,
	}}
	var resident []residentValue
	if !s.authorResidentMints(t.Context(), run, []types.CredentialGrant{pat, key, hosts, plain}, false, &spec, &resident) {
		t.Fatal("the run was failed; want each reserved grant skipped")
	}
	if !slices.Equal(*reads, []string{"op-key"}) {
		t.Fatalf("store reads %q, want only the ordinary grant's op-key", *reads)
	}
	mints := spec.ProxyConfig.ResidentMints
	if len(mints) != 1 || mints[0].GrantID != plain.ID || len(resident) != 1 || resident[0].grant.ID != plain.ID {
		t.Fatalf("mints %+v, values %d; want the ordinary grant's alone", mints, len(resident))
	}
}
