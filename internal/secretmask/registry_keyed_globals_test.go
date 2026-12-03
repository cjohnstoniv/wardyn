// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package secretmask

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/uuid"
)

// CS-4 (F5): process-wide mask copies of a person's credential used to live for
// the daemon's whole life, superseded tokens included. They are keyed by the
// credential's row now: a refresh retires the values it replaced, a delete
// retires them all, and a retired value is still masked until SweepGlobals
// drops it — masking fails open, so letting go is never immediate.
func TestAddGlobal_ReplacedAndDeletedValuesAreRetiredThenSwept(t *testing.T) {
	r := NewRegistry()
	const owner, name = "alice", "wardyn-harness-aws-oauth"
	oldAccess, newAccess, refresh := "access-token-before-refresh", "access-token-after-refresh", "the-refresh-token-kept"
	bobs := "bobs-token-under-the-same-name"
	r.AddGlobal(0, "bob", name, time.Now(), []byte(bobs))

	r.AddGlobal(0, owner, name, time.Now(), []byte(oldAccess), []byte(refresh))
	r.AddGlobal(0, owner, name, time.Now(), []byte(newAccess), []byte(refresh))
	masked := func(v string) bool {
		return !bytes.Contains(r.Masker(uuid.New()).Mask([]byte("x "+v+" y")), []byte(v))
	}
	for _, v := range []string{oldAccess, newAccess, refresh, bobs} {
		if !masked(v) {
			t.Fatalf("%q is not masked right after the refresh; a replaced value must stay masked until it is swept", v)
		}
	}

	if n := r.SweepGlobals(time.Now().Add(-time.Hour)); n != 0 {
		t.Fatalf("a sweep with a cutoff before the refresh dropped %d values, want 0", n)
	}
	if n := r.SweepGlobals(time.Now().Add(time.Second)); n != 1 {
		t.Fatalf("the sweep after the grace dropped %d values, want 1 (the replaced access token)", n)
	}
	if masked(oldAccess) {
		t.Error("the replaced access token is still held after the sweep: superseded tokens never leave memory")
	}
	for _, v := range []string{newAccess, refresh, bobs} {
		if !masked(v) {
			t.Errorf("%q, a current value, stopped being masked after the sweep", v)
		}
	}

	r.EvictGlobal(owner, name, time.Now())
	if !masked(newAccess) || !masked(refresh) {
		t.Fatal("a deleted credential stopped being masked at once; it must stay masked until swept")
	}
	if n := r.SweepGlobals(time.Now().Add(time.Second)); n != 2 {
		t.Fatalf("the sweep after the delete dropped %d values, want 2", n)
	}
	if masked(newAccess) || masked(refresh) {
		t.Error("a deleted credential's values are still held after the sweep")
	}
	if !masked(bobs) {
		t.Error("deleting alice's credential let go of bob's under the same name")
	}
}

// A value that comes back under its key is current again, and a sweep must not
// drop it.
func TestAddGlobal_AValueThatComesBackIsNotSwept(t *testing.T) {
	r := NewRegistry()
	r.AddGlobal(0, "", "wardyn-harness-anthropic-oauth", time.Now(), []byte("setup-token-one"))
	r.AddGlobal(0, "", "wardyn-harness-anthropic-oauth", time.Now(), []byte("setup-token-two"))
	r.AddGlobal(0, "", "wardyn-harness-anthropic-oauth", time.Now(), []byte("setup-token-one"))
	if n := r.SweepGlobals(time.Now().Add(time.Second)); n != 1 {
		t.Errorf("the sweep dropped %d values, want 1 (only setup-token-two is retired)", n)
	}
	if got := r.Masker(uuid.Nil).Mask([]byte("setup-token-one")); bytes.Contains(got, []byte("setup-token-one")) {
		t.Error("a re-captured value was swept as retired")
	}
}

// A value retired twice holds two retired entries. When the older one's grace ends, the newer one still masks the
// value, so the sweep does not count it as dropped.
func TestSweepGlobals_AValueStillRetiredIsNotCounted(t *testing.T) {
	r := NewRegistry()
	const name = "wardyn-harness-anthropic-oauth"
	t0 := time.Now()
	r.AddGlobal(0, "", name, t0, []byte("setup-token-one"))
	r.AddGlobal(0, "", name, t0.Add(time.Minute), []byte("setup-token-two"))   // one retired at +1m
	r.AddGlobal(0, "", name, t0.Add(2*time.Minute), []byte("setup-token-one")) // two retired at +2m
	r.AddGlobal(0, "", name, t0.Add(3*time.Minute), []byte("setup-token-two")) // one retired again at +3m
	if n := r.SweepGlobals(t0.Add(90 * time.Second)); n != 0 {
		t.Errorf("the sweep reported %d values dropped, want 0: setup-token-one's later retirement still masks it", n)
	}
	if got := r.Masker(uuid.Nil).Mask([]byte("setup-token-one")); bytes.Contains(got, []byte("setup-token-one")) {
		t.Fatal("setup-token-one is not masked inside its later retirement's grace")
	}
	if n := r.SweepGlobals(t0.Add(4 * time.Minute)); n != 1 {
		t.Errorf("the sweep past every grace reported %d values dropped, want 1: setup-token-one, since setup-token-two is current", n)
	}
}

// Two retired entries of one value that end in the same sweep are one value dropped, not two.
func TestSweepGlobals_AValueRetiredTwiceCountsOnce(t *testing.T) {
	r := NewRegistry()
	const name = "wardyn-harness-anthropic-oauth"
	t0 := time.Now()
	r.AddGlobal(0, "", name, t0, []byte("setup-token-one"))
	r.AddGlobal(0, "", name, t0.Add(time.Minute), []byte("setup-token-two"))   // one retired at +1m
	r.AddGlobal(0, "", name, t0.Add(2*time.Minute), []byte("setup-token-one")) // two retired at +2m
	r.AddGlobal(0, "", name, t0.Add(3*time.Minute), []byte("setup-token-two")) // one retired again at +3m
	if n := r.SweepGlobals(t0.Add(4 * time.Minute)); n != 1 {
		t.Errorf("the sweep reported %d values dropped, want 1: setup-token-one once, though two of its retirements ended", n)
	}
}

// A retired value that a committed row of another credential still holds stays masked, so the sweep that drops
// the retired entry does not count it.
func TestSweepGlobals_AValueARowStillHoldsIsNotCounted(t *testing.T) {
	r := NewRegistry()
	t0 := time.Now()
	r.AddGlobal(0, "", "wardyn-harness-anthropic-oauth", t0, []byte("setup-token-one"))
	r.AddGlobal(0, "", "wardyn-harness-anthropic-oauth", t0.Add(time.Minute), []byte("setup-token-two")) // one retired
	r.ApplyGlobal(uuid.New(), "", "wardyn-other-credential", []byte("setup-token-one"), time.Time{}, time.Time{})
	if n := r.SweepGlobals(t0.Add(2 * time.Minute)); n != 0 {
		t.Errorf("the sweep reported %d values dropped, want 0: a committed row still holds setup-token-one", n)
	}
	if got := r.Masker(uuid.Nil).Mask([]byte("setup-token-one")); bytes.Contains(got, []byte("setup-token-one")) {
		t.Fatal("setup-token-one is not masked while a committed row holds it")
	}
}

// A dispatch that read the credential before a concurrent refresh registers
// the stale pair after the refresh did. MergeGlobal must not retire the
// refresh's values; the next refresh (AddGlobal) retires the stale ones.
func TestMergeGlobal_AStaleReadDoesNotRetireTheRefreshedValues(t *testing.T) {
	r := NewRegistry()
	const owner, name = "alice", "wardyn-harness-aws-oauth"
	oldAccess, oldRefresh := "access-token-before-refresh", "refresh-token-before-refresh"
	newAccess, newRefresh := "access-token-after-refresh", "refresh-token-after-refresh"
	r.AddGlobal(0, owner, name, time.Now(), []byte(oldAccess), []byte(oldRefresh))
	r.AddGlobal(0, owner, name, time.Now(), []byte(newAccess), []byte(newRefresh)) // the refresh
	r.MergeGlobal(0, owner, name, []byte(oldAccess), []byte(oldRefresh))

	if n := r.SweepGlobals(time.Now().Add(time.Second)); n != 0 {
		t.Fatalf("the sweep dropped %d values, want 0: every value is in use by some run", n)
	}
	masked := func(v string) bool { return !bytes.Contains(r.Masker(uuid.Nil).Mask([]byte(v)), []byte(v)) }
	for _, v := range []string{oldAccess, oldRefresh, newAccess, newRefresh} {
		if !masked(v) {
			t.Errorf("%q is not masked after the stale registration", v)
		}
	}

	r.AddGlobal(0, owner, name, time.Now(), []byte("access-token-third"), []byte(newRefresh))
	if n := r.SweepGlobals(time.Now().Add(time.Second)); n != 3 {
		t.Errorf("the sweep after the next refresh dropped %d values, want 3", n)
	}
}

// An AddGlobal whose every value is empty or below MinLen used to retire the
// credential's whole current set — an Entra answer with no refresh_token was
// enough to evict one still in use. It is a no-op now; EvictGlobal is the one
// way to let go of every value.
func TestAddGlobal_NoUsableValueRetiresNothing(t *testing.T) {
	r := NewRegistry()
	const held = "the-refresh-token-still-in-use"
	r.AddGlobal(0, "alice", "ado", time.Now(), []byte(held))
	r.AddGlobal(0, "alice", "ado", time.Now(), []byte(""), []byte("short"))
	if n := r.SweepGlobals(time.Now().Add(time.Second)); n != 0 {
		t.Fatalf("an AddGlobal with no usable value retired %d values, want 0", n)
	}
	if got := r.Masker(uuid.Nil).Mask([]byte(held)); bytes.Contains(got, []byte(held)) {
		t.Error("the held value was swept after an AddGlobal that carried nothing")
	}
}

// #151: a current access token nobody replaces used to stay masked for the
// daemon's life. AddGlobalUntil lets it go once its expiry is past the sweep's
// cutoff, and never the lasting values beside it.
func TestAddGlobalUntil_TheExpiringValueIsSweptAfterItsExpiry(t *testing.T) {
	r := NewRegistry()
	expiry := time.Now().Add(time.Hour)
	const access, refresh = "access-token-with-an-expiry", "refresh-token-without-one"
	r.AddGlobalUntil(0, "alice", "ado", time.Now(), expiry, []byte(access), []byte(refresh))
	masked := func(v string) bool { return !bytes.Contains(r.Masker(uuid.Nil).Mask([]byte(v)), []byte(v)) }

	if n := r.SweepGlobals(expiry); n != 0 {
		t.Fatalf("a sweep whose cutoff is the expiry itself dropped %d values, want 0", n)
	}
	if n := r.SweepGlobals(expiry.Add(time.Second)); n != 1 {
		t.Fatalf("the sweep past the expiry dropped %d values, want 1 (the access token)", n)
	}
	if masked(access) {
		t.Error("the expired access token is still held after the sweep")
	}
	if !masked(refresh) {
		t.Error("the refresh token, which has no expiry, was swept with the access token")
	}

	// A refresh the sweep never saw coming: the value is current again, bounded
	// by its new expiry, and a plain AddGlobal of the same value lifts the bound.
	r.AddGlobalUntil(0, "alice", "ado", time.Now(), expiry.Add(time.Hour), []byte(access), []byte(refresh))
	r.AddGlobal(0, "alice", "ado", time.Now(), []byte(access), []byte(refresh))
	if n := r.SweepGlobals(expiry.Add(2 * time.Hour)); n != 0 {
		t.Errorf("a value re-registered with no expiry was swept (%d dropped)", n)
	}
}

// A dispatch that read the blob before a renewal merges its stale view; it must
// never shorten a value's expiry, nor put one on a value that had none.
func TestMergeGlobalUntil_KeepsTheLaterExpiry(t *testing.T) {
	r := NewRegistry()
	t0 := time.Now().Add(time.Hour)
	const access, refresh = "access-token-with-an-expiry", "refresh-token-without-one"
	r.AddGlobalUntil(0, "alice", "aws", time.Now(), t0.Add(time.Hour), []byte(access), []byte(refresh))
	r.MergeGlobalUntil(0, "alice", "aws", t0, []byte(access), []byte(refresh))
	if n := r.SweepGlobals(t0.Add(time.Minute)); n != 0 {
		t.Fatalf("a stale merge shortened the access token's expiry: the sweep dropped %d values", n)
	}
	r.MergeGlobalUntil(0, "alice", "aws", t0, []byte(refresh))
	if n := r.SweepGlobals(t0.Add(2 * time.Hour)); n != 1 {
		t.Errorf("the sweep past the access token's expiry dropped %d values, want 1 (a merge must not bound the refresh token)", n)
	}
}

// Replacing an access token does not end it: a cached copy may still be served
// until its own expiry. So a replaced value with an expiry is retired at that
// expiry, not at the replacement, and stays masked for expiry plus grace.
func TestAddGlobalUntil_AReplacedTokenStaysMaskedUntilItsOwnExpiry(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	expiry := now.Add(2 * time.Hour)
	r.AddGlobalUntil(0, "alice", "ado", now, expiry, []byte("access-token-one-still-cached"), []byte("the-refresh-token"))
	r.AddGlobalUntil(0, "alice", "ado", now, expiry, []byte("access-token-two-just-redeemed"), []byte("the-refresh-token"))
	if n := r.SweepGlobals(now.Add(time.Minute)); n != 0 {
		t.Fatalf("a sweep one grace after the replacement dropped %d values; the replaced token has not expired yet", n)
	}
	if n := r.SweepGlobals(expiry.Add(time.Second)); n != 2 {
		t.Errorf("the sweep past both tokens' expiry dropped %d values, want 2", n)
	}
}

// Retiring reads the caller's clock, the one its expiries and the sweep's cutoff
// are on, never the wall clock.
func TestAddGlobal_RetiresOnTheCallersClock(t *testing.T) {
	r := NewRegistry()
	then := time.Now().Add(-3 * time.Hour)
	r.AddGlobal(0, "", "wardyn-harness-anthropic-oauth", then, []byte("setup-token-one"))
	r.AddGlobal(0, "", "wardyn-harness-anthropic-oauth", then, []byte("setup-token-two"))
	if n := r.SweepGlobals(then.Add(time.Minute)); n != 1 {
		t.Errorf("a sweep past the retire time on the caller's clock dropped %d values, want 1", n)
	}
}
