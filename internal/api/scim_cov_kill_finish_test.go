// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A run the suspension killed whose row then could not be finished keeps an attempt on the row, so a later pass that
// finds the person active again counts the kill instead of sparing the row.
func TestSCIMCovAKillWhoseFinishFailedIsCountedLater(t *testing.T) {
	st := newSCIMCovStore()
	pat := scimCovPerson(st, "sub-pat")
	e := newSCIMCovEnv(t, st)
	ctx := context.Background()
	run := st.addRun("sub-pat", types.RunRunning, "sandbox-1")
	key := store.JobKey{Step: jobStepKillRun, Target: run.String()}
	if err := st.EnsureDeprovisionJobs(ctx, pat.ID, store.JobKindSuspend, []store.JobKey{key}); err != nil {
		t.Fatal(err)
	}
	st.failAfter("FinishDeprovisionJob:"+store.JobKindSuspend, errors.New("finish down"), 0)

	j := st.ledger(pat.ID, store.JobKindSuspend)[0]
	if err := e.srv.killPendingRun(ctx, e.srv.scimOrigin(), st, pat.ID, j, run, false); err == nil || !strings.Contains(err.Error(), "finish down") {
		t.Fatalf("killPendingRun = %v, want the finish failure", err)
	}
	j = st.ledger(pat.ID, store.JobKindSuspend)[0]
	if j.Done || j.Attempts != 1 {
		t.Fatalf("row done %t, attempts %d, want pending with the failed finish recorded as one attempt", j.Done, j.Attempts)
	}
	if got, err := st.GetRun(ctx, run); err != nil || got.State != types.RunKilled {
		t.Fatalf("run = %v %v, want KILLED by the first pass", got.State, err)
	}

	if err := e.srv.killPendingRun(ctx, e.srv.scimOrigin(), st, pat.ID, j, run, true); err != nil {
		t.Fatalf("spared pass = %v", err)
	}
	j = st.ledger(pat.ID, store.JobKindSuspend)[0]
	if !j.Done || j.Detail["runs_killed"] != 1 {
		t.Errorf("row done %t, runs_killed %d, want done with the kill counted", j.Done, j.Detail["runs_killed"])
	}
}
