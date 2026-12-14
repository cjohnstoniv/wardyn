// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recordmode

import (
	"encoding/json"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// A recorded profile is durable, shareable and addressable by id. Copying a
// shared-subscription sentinel into one would turn a single recording into a
// permanent grant on ONE operator's live Anthropic OAuth token, usable by anyone
// who can launch a run against that profile long after the recording. The
// injection sink refuses off-posture anyway; this stops the grant being written
// down at all, which is the difference between a refusal and an artifact nobody
// notices for a year.
func TestSynthesize_DropsSharedSubscriptionSentinelGrants(t *testing.T) {
	for _, sentinel := range []string{types.SubscriptionOAuthSecret, types.ManagedOAuthSecret,
		types.ModelProviderSecretPrefix + uuid.NewString() + "-oauth"} {
		run := types.AgentRun{ID: uuid.New()}
		id := uuid.New()
		spec := types.GrantSpec{
			Kind: types.GrantAPIKey,
			Scope: json.RawMessage(`{"host":"api.anthropic.com","header":"Authorization",` +
				`"format":"Bearer %s","secret_name":"` + sentinel + `"}`),
		}
		grants := []types.CredentialGrant{{ID: id, RunID: run.ID, Spec: spec}}
		obs := Observations{MintedGrantIDs: []uuid.UUID{id}}

		got, warns := Synthesize(obs, grants, run)
		if len(got.EligibleGrants) != 0 {
			t.Fatalf("%s: sentinel grant was copied into the profile: %+v", sentinel, got.EligibleGrants)
		}
		if !containsSubstr(warns, "subscription OAuth sentinel") {
			t.Fatalf("%s: dropped silently; a synthesize that quietly removes a grant is worse than one that says so. warns=%v", sentinel, warns)
		}
	}
}

// Unparseable scope reads as "sentinel" — a grant we cannot inspect is not one to
// write into a durable least-privilege profile.
func TestSynthesize_DropsUninspectableAPIKeyGrant(t *testing.T) {
	run := types.AgentRun{ID: uuid.New()}
	id := uuid.New()
	grants := []types.CredentialGrant{{ID: id, RunID: run.ID, Spec: types.GrantSpec{
		Kind: types.GrantAPIKey, Scope: json.RawMessage(`not json`),
	}}}
	got, _ := Synthesize(Observations{MintedGrantIDs: []uuid.UUID{id}}, grants, run)
	if len(got.EligibleGrants) != 0 {
		t.Fatalf("api_key grant with unreadable scope must not be recorded: %+v", got.EligibleGrants)
	}
}

// An ordinary api_key grant naming a real stored secret is unaffected — the rule
// targets the two sentinels, not the grant kind.
func TestSynthesize_KeepsOrdinaryAPIKeyGrant(t *testing.T) {
	run := types.AgentRun{ID: uuid.New()}
	id := uuid.New()
	grants := []types.CredentialGrant{{ID: id, RunID: run.ID, Spec: types.GrantSpec{
		Kind:  types.GrantAPIKey,
		Scope: json.RawMessage(`{"host":"api.example","secret_name":"anthropic-api-key"}`),
	}}}
	got, _ := Synthesize(Observations{MintedGrantIDs: []uuid.UUID{id}}, grants, run)
	if len(got.EligibleGrants) != 1 {
		t.Fatalf("ordinary api_key grant must survive, got %+v", got.EligibleGrants)
	}
}

// A model gateway's secret-backed header grant holds an organisation's value for one provider: a stored profile
// never carries it, and the omission is said.
func TestSynthesize_OmitsAProviderHeaderGrant(t *testing.T) {
	run := types.AgentRun{ID: uuid.New()}
	id := uuid.New()
	name := types.ProviderHeaderSecretPrefix + uuid.NewString() + "-org-0123456789abcdef-oauth"
	grants := []types.CredentialGrant{{ID: id, RunID: run.ID, Spec: types.GrantSpec{
		Kind:  types.GrantAPIKey,
		Scope: json.RawMessage(`{"host":"gw.corp.example","header":"X-Upstream-Key","format":"%s","secret_name":"` + name + `"}`),
	}}}
	got, warns := Synthesize(Observations{MintedGrantIDs: []uuid.UUID{id}}, grants, run)
	if len(got.EligibleGrants) != 0 {
		t.Fatalf("a provider header grant was copied into the profile: %+v", got.EligibleGrants)
	}
	if !containsSubstr(warns, id.String()) {
		t.Fatalf("the omission was not said: %v", warns)
	}
}
