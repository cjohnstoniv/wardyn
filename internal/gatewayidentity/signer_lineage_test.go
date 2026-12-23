// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package gatewayidentity

import (
	"reflect"
	"testing"
)

// Several prior actors nest nearest first under the run's own, with an empty one skipped; the single-actor form
// still nests one.
func TestNamePriorActorsChain(t *testing.T) {
	s := testSigner(t, testRotate(t, nil, false), testRotatedAt)
	c := testClaims()
	c.NamePriorActors([]PriorActor{{Sub: "parent"}, {Sub: ""}, {Sub: "grandparent"}, {Sub: "portal-agent", Iss: "https://idp.example"}})
	token, _, err := s.Sign(c, 0)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	want := map[string]any{
		"sub": "spiffe://wardyn.local/agent-run/" + c.Run,
		"act": map[string]any{
			"sub": "parent",
			"act": map[string]any{
				"sub": "grandparent",
				"act": map[string]any{"sub": "portal-agent", "iss": "https://idp.example"},
			},
		},
	}
	if got := claimsOf(t, token)["act"]; !reflect.DeepEqual(got, want) {
		t.Errorf("act = %v, want %v", got, want)
	}

	one := testClaims()
	one.NamePriorActor("agent-sub", "https://idp.example")
	token, _, err = s.Sign(one, 0)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	inner, _ := claimsOf(t, token)["act"].(map[string]any)["act"].(map[string]any)
	if !reflect.DeepEqual(inner, map[string]any{"sub": "agent-sub", "iss": "https://idp.example"}) {
		t.Errorf("act.act = %v, want the one actor", inner)
	}

	none := testClaims()
	none.NamePriorActors([]PriorActor{{Sub: ""}})
	if none.Actor.Act != nil {
		t.Errorf("an empty actor named %+v", none.Actor.Act)
	}
}

// RunActorSub is the form Sign names a run by, with and without a workload.
func TestRunActorSubForms(t *testing.T) {
	s := testSigner(t, testRotate(t, nil, false), testRotatedAt)
	for _, workload := range []string{"", "service:ci-bot/nightly"} {
		c := testClaims()
		c.Workload = workload
		want, err := RunActorSub(c.Issuer, workload, c.Run)
		if err != nil {
			t.Fatalf("RunActorSub(%q): %v", workload, err)
		}
		if workload == "" && want != c.Issuer+"/agent-run/"+c.Run {
			t.Errorf("no workload: %q, want <issuer>/agent-run/<run>", want)
		}
		if workload != "" {
			direct, err := workloadRunActor(c.Issuer, workload, c.Run)
			if err != nil || want != direct {
				t.Errorf("workload: %q, want workloadRunActor's %q (%v)", want, direct, err)
			}
		}
		token, _, err := s.Sign(c, 0)
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		if got := claimsOf(t, token)["act"].(map[string]any)["sub"]; got != want {
			t.Errorf("Sign's act.sub = %v, want %q", got, want)
		}
	}
	if _, err := RunActorSub("wardyn.local", "nightly", "x"); err == nil {
		t.Error("a malformed workload was named")
	}
}
