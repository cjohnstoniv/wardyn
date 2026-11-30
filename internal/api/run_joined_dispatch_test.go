// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// joinedExtrasStore is the held-start rig's store answering the run's extra containers.
type joinedExtrasStore struct {
	*gateStore
	cs []types.RunExtraContainer
}

func (s joinedExtrasStore) RunContainers(context.Context, uuid.UUID) ([]types.RunExtraContainer, error) {
	return s.cs, nil
}

// joinedHoldRunner is the held-start fake whose create is traced and answers the proxy's config hash, so a whole
// dispatch can run against it.
type joinedHoldRunner struct {
	*gateFake
	sha string
}

func (r *joinedHoldRunner) CreateSandbox(ctx context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	r.tr.add(ctx, "create")
	sb, err := r.gateFake.CreateSandbox(ctx, spec)
	sb.ProxyConfigSHA256 = r.sha
	return sb, err
}

// joinedExtras is the one extra container both tests' runs carry.
var joinedExtras = []types.RunExtraContainer{{Name: "kernel", Image: kernelImage, CPUMillis: 250, MemoryMiB: 256}}

// A run with extra containers, start-after-readback on and a runner that holds, goes through the whole dispatch: the
// create carries the hold and the extras, the hold then the release then the await happen in that order, and the
// run reaches RUNNING with its proxy start enforced.
func TestJoinedDispatch_HoldingRunnerHoldsAndReleasesExtras(t *testing.T) {
	sha := hashHex([]byte("bytes"))
	d := newDispatchReadback(t, sha, false)
	tr := &gateTrace{}
	rn := &joinedHoldRunner{gateFake: &gateFake{fakeRunner: &fakeRunner{}, tr: tr}, sha: sha}
	gst := &gateStore{readbackDispatchStore: d.st, tr: tr}
	d.srv.cfg.Runner, d.srv.cfg.StartAfterReadback = rn, true
	d.srv.cfg.Store = joinedExtrasStore{gateStore: gst, cs: joinedExtras}
	d.srv.cfg.Audit = &gateAudit{recRecorder: d.audit, tr: tr}
	key := db.NewLockKey(db.RunOpLockClass, d.run.ID.String())
	d.srv.locks.override = &gateLocker{LocalLocker: db.NewLocalLocker(), key: key, tr: tr}
	old := startReadbackPoll
	startReadbackPoll = 5 * time.Millisecond
	t.Cleanup(func() { startReadbackPoll = old })

	done := make(chan struct{})
	go func() { d.dispatch(); close(done) }()
	d.answered(t)
	postLoaded(t, d.srv, d.run.ID, d.jti, sha)
	waitDone(t, done)

	rn.fakeRunner.mu.Lock()
	creates, spec := rn.fakeRunner.createCalls, rn.fakeRunner.lastSpec
	rn.fakeRunner.mu.Unlock()
	if creates != 1 || !spec.GateAgent || len(spec.Containers) != 1 || spec.Containers[0].Name != "kernel" {
		t.Errorf("creates %d, GateAgent %t, containers %+v; want 1 create asking for the hold with the kernel extra",
			creates, spec.GateAgent, spec.Containers)
	}
	create, release, await, running := tr.first("create"), tr.first("release"), tr.first("await"), tr.first("cas:RUNNING")
	if create.seq == 0 || create.seq >= release.seq || release.seq >= await.seq || await.seq >= running.seq {
		t.Errorf("steps: create %d, release %d, await %d, RUNNING write %d; want them in that order",
			create.seq, release.seq, await.seq, running.seq)
	}
	if r, a, s := rn.counts(); r != 1 || a != 1 || s != 0 {
		t.Errorf("releases, awaits, stops = %d, %d, %d; want 1, 1, 0", r, a, s)
	}
	if got := d.st.State(); got != types.RunRunning {
		t.Errorf("run state = %s, want RUNNING", got)
	}
	if p := d.st.get(d.run.ID, 1); p.State != types.ProxyStartEnforced {
		t.Errorf("proxy start = %q, want enforced", p.State)
	}
	if ev := findAudit(d.audit.snapshot(), d.run.ID, "run.create", "failure"); ev != nil {
		t.Errorf("unexpected run.create failure row: %v", ev)
	}
}

// The same run on a runner that cannot hold its agent pod is refused before any create, with no proxy start.
func TestJoinedDispatch_UnholdingRunnerRefusesExtras(t *testing.T) {
	for name, wrap := range map[string]func(*fakeRunner) runner.Runner{
		"no gated start":          func(f *fakeRunner) runner.Runner { return extrasRunner{f} },
		"no extras support":       func(f *fakeRunner) runner.Runner { return gateOnlyRunner{f} },
		"capabilities unreadable": func(f *fakeRunner) runner.Runner { return unreadableHoldingRunner{holdingRunner{f}} },
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := newHeldSeedGate(t, 0)
			d.srv.cfg.Runner = wrap(d.rn.fakeRunner)
			d.srv.cfg.Store = extrasReadbackStore{readbackDispatchStore: d.st, cs: joinedExtras}
			d.dispatch()
			d.rn.fakeRunner.mu.Lock()
			creates := d.rn.fakeRunner.createCalls
			d.rn.fakeRunner.mu.Unlock()
			if creates != 0 {
				t.Errorf("creates = %d, want 0", creates)
			}
			if got := d.st.State(); got != types.RunFailed {
				t.Errorf("run state = %s, want FAILED", got)
			}
			if p := d.st.get(d.run.ID, 1); p.State != "" {
				t.Errorf("a proxy start was recorded (%s): the refusal must come first", p.State)
			}
			d.wantCreateFailure(t, "extra_containers_before_readback")
		})
	}
}
