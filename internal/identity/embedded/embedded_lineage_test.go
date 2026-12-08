// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package embedded

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/identity/identitytest"
)

var _ identity.LineageRunMinter = (*Provider)(nil)

// actOf decodes the token's act claim without verifying the token.
func actOf(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	act, _ := m["act"].(map[string]any)
	return act
}

// A child run's token nests its ancestors' SPIFFE IDs under its own, nearest first, and Verify still reads the
// run's own ID as act.sub.
func TestMintLineageNestsActNearestFirst(t *testing.T) {
	ctx := context.Background()
	p := newProvider(t, identitytest.NewMemRevocationStore(), &recordingRecorder{})
	runID := uuid.New()
	parent := "spiffe://" + DefaultTrustDomain + "/agent-run/" + uuid.NewString()
	grand := "spiffe://" + DefaultTrustDomain + "/workload/alice/web/run/" + uuid.NewString()
	ri, err := p.MintLineageRunIdentity(ctx, runID, identity.Workload{}, "alice", "", testAudience, false, []string{parent, grand})
	if err != nil {
		t.Fatalf("MintLineageRunIdentity: %v", err)
	}
	act := actOf(t, ri.Token)
	if act["sub"] != ri.SPIFFEID {
		t.Errorf("act.sub = %v, want the run's own %s", act["sub"], ri.SPIFFEID)
	}
	inner, _ := act["act"].(map[string]any)
	if inner["sub"] != parent {
		t.Errorf("act.act.sub = %v, want the parent %s", inner["sub"], parent)
	}
	innermost, _ := inner["act"].(map[string]any)
	if innermost["sub"] != grand || innermost["act"] != nil {
		t.Errorf("act.act.act = %v, want the grandparent %s alone", innermost, grand)
	}
	cl, err := p.Verify(ctx, ri.Token, testAudience)
	if err != nil || cl.RunID != runID || cl.SPIFFEID != ri.SPIFFEID {
		t.Fatalf("Verify = (%+v, %v), want the run and its SPIFFE id", cl, err)
	}
}

// A run with no ancestors is minted exactly as before: act is its own ID alone, through every entry point.
func TestMintWithoutLineageUnchanged(t *testing.T) {
	ctx := context.Background()
	p := newProvider(t, identitytest.NewMemRevocationStore(), &recordingRecorder{})
	w := identity.Workload{Owner: "alice", Name: "web"}
	for name, mint := range map[string]func() (identity.RunIdentity, error){
		"MintRunIdentity": func() (identity.RunIdentity, error) {
			return p.MintRunIdentity(ctx, uuid.New(), "alice", "", testAudience, false)
		},
		"MintWorkloadRunIdentity": func() (identity.RunIdentity, error) {
			return p.MintWorkloadRunIdentity(ctx, uuid.New(), w, "alice", "", testAudience, false)
		},
		"MintLineageRunIdentity nil": func() (identity.RunIdentity, error) {
			return p.MintLineageRunIdentity(ctx, uuid.New(), w, "alice", "", testAudience, false, nil)
		},
	} {
		ri, err := mint()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		act := actOf(t, ri.Token)
		if len(act) != 1 || act["sub"] != ri.SPIFFEID {
			t.Errorf("%s: act = %v, want the run's own ID alone", name, act)
		}
	}
}
