// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// fakeExpiryStore counts passes and records the window and batch of the last one.
type fakeExpiryStore struct {
	calls  atomic.Int32
	window atomic.Int64
	limit  atomic.Int32
}

func (f *fakeExpiryStore) WarnExpiringServiceTokens(_ context.Context, window time.Duration, limit int, _ func(context.Context, types.AuditEvent) (types.AuditEvent, error)) (int, error) {
	f.window.Store(int64(window))
	f.limit.Store(int32(limit))
	f.calls.Add(1)
	return 0, nil
}

// TestServiceTokenExpirySweeper_ZeroIsOff pins WARDYN_SERVICE_TOKEN_EXPIRY_WARN_DAYS=0: the sweep never runs.
func TestServiceTokenExpirySweeper_ZeroIsOff(t *testing.T) {
	st := &fakeExpiryStore{}
	startServiceTokenExpirySweeper(t.Context(), nil, st, 0, nil, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	if n := st.calls.Load(); n != 0 {
		t.Fatalf("with 0 days the sweep ran %d passes, want none", n)
	}
}

// TestServiceTokenExpirySweeper_RunsWithTheWindow pins that a set window runs a pass at once and again each interval,
// with the window in days and the batch bound.
func TestServiceTokenExpirySweeper_RunsWithTheWindow(t *testing.T) {
	st := &fakeExpiryStore{}
	startServiceTokenExpirySweeper(t.Context(), nil, st, 14, nil, time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for st.calls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the sweep ran %d passes in 5s, want at least 2", st.calls.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if got := time.Duration(st.window.Load()); got != 14*24*time.Hour {
		t.Errorf("window = %s, want 336h", got)
	}
	if got := int(st.limit.Load()); got != serviceTokenExpiryBatch {
		t.Errorf("batch = %d, want %d", got, serviceTokenExpiryBatch)
	}
}

// TestValidateServiceTokenExpiryWarnDays pins the boot check: 0 to 90 days, nothing else.
func TestValidateServiceTokenExpiryWarnDays(t *testing.T) {
	for n, ok := range map[int]bool{-1: false, 0: true, 1: true, 14: true, 90: true, 91: false} {
		if err := validateServiceTokenExpiryWarnDays(n); (err == nil) != ok {
			t.Errorf("validateServiceTokenExpiryWarnDays(%d) = %v, want ok %v", n, err, ok)
		}
	}
}
