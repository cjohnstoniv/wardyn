// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// failResetMarkStore is a store whose kept-machine reset mark cannot be written.
type failResetMarkStore struct {
	*readbackDispatchStore
	runKeptMachineStore
}

func (failResetMarkStore) MarkKeptMachineResetting(context.Context, uuid.UUID, uuid.UUID) error {
	return errors.New("store: mark kept machine resetting: connection reset")
}

// TestCreateRunSandbox_PreCreateRefusalAbandonsTheStart: a dispatch that is refused after its pending proxy
// start was recorded and before the runner is asked to create leaves no pending start, and asks the runner
// for nothing.
func TestCreateRunSandbox_PreCreateRefusalAbandonsTheStart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []residentValue
		kept   keptDispatch
		store  func(*dispatchReadback)
	}{
		{name: "the delivery refuses the run", values: []residentValue{{value: []byte("secret")}}},
		{name: "the reset mark cannot be written",
			kept: keptDispatch{plan: &keptMachinePlan{mode: keptModeFresh}, machine: types.KeptMachine{ID: uuid.New()}},
			store: func(d *dispatchReadback) {
				d.srv.cfg.Store = failResetMarkStore{readbackDispatchStore: d.st}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDispatchReadback(t, fakeProxyConfigSHA256, false)
			if tc.store != nil {
				tc.store(d)
			}
			_, _, start, ok := d.srv.createRunSandbox(context.Background(), context.Background(), d.run, runner.SandboxSpec{},
				tc.values, tc.kept, d.token, func() {})
			if ok {
				t.Fatal("createRunSandbox = true, want the dispatch refused")
			}
			if !start.active {
				t.Fatal("no pending start was recorded before the refusal")
			}
			if p := d.st.get(d.run.ID, start.gen); p.State != types.ProxyStartAbandoned {
				t.Errorf("start state = %s, want abandoned: no report or answer can arrive for it", p.State)
			}
			if _, active, _ := d.st.ActiveProxyStart(context.Background(), d.run.ID); active {
				t.Error("the run still has an active pending start")
			}
			d.rn.fakeRunner.mu.Lock()
			creates := d.rn.fakeRunner.createCalls
			d.rn.fakeRunner.mu.Unlock()
			if creates != 0 {
				t.Errorf("runner create calls = %d, want none", creates)
			}
		})
	}
}
