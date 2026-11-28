// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// retentionRecovery is a store.AuditRetention whose policy writes numbered in failSets (1-based) fail, as when
// the database is away, and which logs every call in order.
type retentionRecovery struct {
	store.AuditRetention
	failSets map[int]bool
	sets     []int
	calls    []string
}

func (r *retentionRecovery) SetAuditRetentionPolicy(_ context.Context, days int) (store.AuditRetentionPolicyChange, error) {
	r.sets = append(r.sets, days)
	r.calls = append(r.calls, "set")
	if r.failSets[len(r.sets)] {
		return store.AuditRetentionPolicyChange{}, errors.New("database unavailable")
	}
	return store.AuditRetentionPolicyChange{Outcome: "unchanged"}, nil
}

func (r *retentionRecovery) EnsureAuditPartitions(context.Context, int) (int, error) {
	r.calls = append(r.calls, "ensure")
	return 0, nil
}

func (r *retentionRecovery) AutodropAuditPartition(context.Context) (store.AuditRetentionDrop, bool, error) {
	r.calls = append(r.calls, "drop")
	return store.AuditRetentionDrop{}, false, nil
}

// An increase to forever that the boot could not record: a pass whose write fails makes the months and drops
// nothing, a pass whose write lands drops after it, and a later pass whose write fails again (the database is
// away, or a restore lost the policy) withholds the drop again.
func TestAuditRetentionPass_AutodropNeedsThePassOwnWrite(t *testing.T) {
	r := &retentionRecovery{failSets: map[int]bool{1: true, 3: true}}
	ctx := context.Background()

	auditRetentionPass(ctx, r, 0, true)
	if want := []string{"set", "ensure"}; !slices.Equal(r.calls, want) {
		t.Fatalf("failed write: calls=%v, want %v", r.calls, want)
	}
	auditRetentionPass(ctx, r, 0, true)
	if want := []string{"set", "ensure", "set", "ensure", "drop"}; !slices.Equal(r.calls, want) {
		t.Fatalf("after recovery: calls=%v, want %v", r.calls, want)
	}
	auditRetentionPass(ctx, r, 0, true)
	if want := []string{"set", "ensure", "set", "ensure", "drop", "set", "ensure"}; !slices.Equal(r.calls, want) {
		t.Fatalf("failed write after a recorded one: calls=%v, want %v", r.calls, want)
	}
	if !slices.Equal(r.sets, []int{0, 0, 0}) {
		t.Fatalf("policy written with %v, want the configured 0 at every pass", r.sets)
	}
}

// With autodrop off a pass still writes the policy, so an increase the boot could not record reaches the
// window an operator's drop is checked against; nothing is dropped.
func TestAuditRetentionPass_WritesThePolicyWithAutodropOff(t *testing.T) {
	r := &retentionRecovery{}
	auditRetentionPass(context.Background(), r, 365, false)
	if want := []string{"set", "ensure"}; !slices.Equal(r.calls, want) {
		t.Fatalf("calls=%v, want %v", r.calls, want)
	}
	if !slices.Equal(r.sets, []int{365}) {
		t.Fatalf("policy written with %v, want [365]", r.sets)
	}
}
