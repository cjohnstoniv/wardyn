// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Two absence passes can both retire one name. The second keeps the first retirement's time, so a registration
// that lands after both ends with the first retirement's grace, not a later one.
func TestListCredSecondEvictionKeepsTheFirstCutoff(t *testing.T) {
	reg := secretmask.NewRegistry()
	t0 := time.Now()
	now := t0
	s := &Server{cfg: Config{MaskRegistry: reg, Now: func() time.Time { return now }}}
	name, token := types.EgressListCredentialSecretName(uuid.New()), "listsrc-cutoff-token-cccc-0003"
	masked := func() bool {
		return !bytes.Contains(reg.JSONVariantMasker(uuid.Nil).Mask([]byte(token)), []byte(token))
	}
	if err := s.registerListCredMask(0, name, token); err != nil {
		t.Fatal(err)
	}
	now = t0.Add(time.Minute)
	s.evictListCredMask(name)
	now = t0.Add(10 * time.Minute)
	s.evictListCredMask(name) // a second pass that snapshotted the name before the first retired it
	if at := s.listCreds.evicted[name]; !at.Equal(t0.Add(time.Minute)) {
		t.Fatalf("the second retirement moved the cutoff to %v, want the first's %v", at, t0.Add(time.Minute))
	}
	now = t0.Add(11 * time.Minute)
	if err := s.registerListCredMask(0, name, token); err != nil { // a late read registers the value again
		t.Fatal(err)
	}
	reg.SweepGlobals(t0.Add(time.Minute + 30*time.Second)) // the first retirement's grace has ended
	if masked() {
		t.Fatal("the value outlived the first retirement's grace: a later retirement moved its cutoff")
	}
}

// Two passes can both find a retired version unmasked inside its grace. One reads it, records the read and retires
// its mask before the other claims it; the late claim then reads nothing, so the read is one secret.read row.
func TestListCredLateClaimAfterAnotherPassRetiredReadsNothing(t *testing.T) {
	now := time.Now()
	rec := &lsReadAudit{reads: map[string]int{}}
	s := &Server{cfg: Config{MaskRegistry: secretmask.NewRegistry(), Audit: rec, Now: func() time.Time { return now }}}
	name := types.EgressListCredentialSecretName(uuid.New())
	sec := &memSecrets{m: map[string][]byte{name: []byte(`{"v":1,"token":"listsrc-retired-token-rrrr-0006"}`)}}
	retiredAt := now.Add(-time.Minute)
	c := types.EgressListCredential{ID: uuid.New(), SecretName: name, State: types.ListCredentialRetired, RetiredAt: &retiredAt}
	ctx := context.Background()
	if !s.remaskListCred(ctx, sec, c) { // the first pass reads and masks it,
		t.Fatal("the first pass did not mask the retired version")
	}
	s.evictListCredMask(name) // then retires its mask
	if s.remaskListCred(ctx, sec, c) {
		t.Fatal("the late pass reports a name another pass retired as masked")
	}
	if n := rec.count("success of " + name); n != 1 {
		t.Fatalf("a late claim after another pass retired the name: %d success rows, want 1", n)
	}
}

// A staged or active version whose secret is missing is a failed mask read, recorded once for the run and once more
// when the secret is back. A writing version's secret may not exist yet, so its absence records nothing.
func TestListCredMissingLiveSecretRecordedOnce(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{types.ListCredentialActive, types.ListCredentialStaged, types.ListCredentialWriting} {
		rec := &lsReadAudit{reads: map[string]int{}}
		s := &Server{cfg: Config{MaskRegistry: secretmask.NewRegistry(), Audit: rec, Now: time.Now}}
		name := types.EgressListCredentialSecretName(uuid.New())
		sec := &memSecrets{m: map[string][]byte{}}
		c := types.EgressListCredential{ID: uuid.New(), SecretName: name, State: state}
		wantFail := 1
		if state == types.ListCredentialWriting {
			wantFail = 0
		}
		for range 3 {
			if s.remaskListCred(ctx, sec, c) {
				t.Fatalf("%s: a missing secret reports the version masked", state)
			}
		}
		if n := rec.count("failure of " + name); n != wantFail {
			t.Fatalf("%s: three passes over a missing secret wrote %d failure rows, want %d", state, n, wantFail)
		}
		sec.m[name] = []byte(`{"v":1,"token":"listsrc-missing-token-mmmm-0007"}`)
		if !s.remaskListCred(ctx, sec, c) {
			t.Fatalf("%s: the pass after the secret returned did not mask the version", state)
		}
		if n := rec.count("success of " + name); n != 1 {
			t.Fatalf("%s: restoration wrote %d success rows, want 1", state, n)
		}
	}
}

// A version that expires while its activation waits for the commit's locks is refused there, whatever the plan
// read; a retirement of an expired version is not an activation.
func TestCheckListCredExpiry(t *testing.T) {
	expiry := time.Now().Add(time.Hour)
	live, spent := uuid.New(), uuid.New()
	st := listState{creds: []types.EgressListCredential{{ID: live, ExpiresOn: expiry}, {ID: spent, ExpiresOn: expiry.Add(-2 * time.Hour)}}}
	activate := &listPlan{credSteps: []listCredStep{{id: live, to: types.ListCredentialActive}}}
	if err := checkListCredExpiry(st, activate, expiry.Add(-time.Minute)); err != nil {
		t.Fatalf("before the expiry: %v", err)
	}
	var fenced *listFenceError
	if err := checkListCredExpiry(st, activate, expiry); !errors.As(err, &fenced) || fenced.class != egresslist.ClassCredentialExpired {
		t.Fatalf("at the expiry = %v, want credential_expired", err)
	}
	retire := &listPlan{credSteps: []listCredStep{{id: spent, to: types.ListCredentialRetired}}}
	if err := checkListCredExpiry(st, retire, expiry); err != nil {
		t.Fatalf("retiring an expired version = %v, want none", err)
	}
}
