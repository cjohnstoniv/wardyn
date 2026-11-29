// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// ctxBoundRunner ends an exec's Wait at its context, as a real runner kills an exec whose context ended.
type ctxBoundRunner struct{ *sshFakeRunner }

func (r ctxBoundRunner) ExecStream(ctx context.Context, ref string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	sess, err := r.sshFakeRunner.ExecStream(ctx, ref, spec)
	if err != nil || sess == nil || sess.Wait == nil {
		return sess, err
	}
	inner := sess.Wait
	sess.Wait = func() (int, error) {
		type answer struct {
			code int
			err  error
		}
		done := make(chan answer, 1)
		go func() { c, e := inner(); done <- answer{c, e} }()
		select {
		case a := <-done:
			return a.code, a.err
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
	return sess, nil
}

// TestUIGateway_AWaiterProbesWithItsOwnBound: a connection that waited on another's probe, which then failed,
// runs its own probe under a fresh bound, and answers with its launcher's message, not that the other
// connection's start did not finish in time. Each probe holds 1.2 s of a 2 s bound, so the waiter's
// probe fits only if the wait is not taken from it (2.4 s > 2 s), and under -race it still has 0.8 s to spare.
func TestUIGateway_AWaiterProbesWithItsOwnBound(t *testing.T) {
	prev := uiEnsureTimeout
	uiEnsureTimeout = 2 * time.Second
	t.Cleanup(func() { uiEnsureTimeout = prev })

	h := newUIHarness(t, okBackend())
	h.srv.cfg.Runner = ctxBoundRunner{h.runner}
	var probes atomic.Int32
	firstRunning := make(chan struct{})
	inner := h.runner.execFn
	h.runner.execFn = func(spec runner.ExecSpec) (*runner.ExecSession, error) {
		if spec.Argv[0] != "sh" {
			return inner(spec)
		}
		wait, code := 1200*time.Millisecond, 4 // the waiter's own probe: the launcher ran and nothing listened
		if probes.Add(1) == 1 {
			wait, code = 1200*time.Millisecond, 3 // the first connection's probe: it fails after a slow answer
			close(firstRunning)
		}
		return &runner.ExecSession{Wait: func() (int, error) { time.Sleep(wait); return code, nil }}, nil
	}
	sess := uiSession{Run: h.run.ID, App: "code", Port: uiTestPort, Principal: h.owner}
	first := make(chan error, 1)
	go func() { first <- h.srv.uiEnsureApp(context.Background(), h.run, sess) }()
	<-firstRunning
	err := h.srv.uiEnsureApp(context.Background(), h.run, sess)
	if err == nil || !strings.Contains(err.Error(), "started but nothing was listening") {
		t.Errorf("the waiter's error = %v, want its launcher's exit-4 message", err)
	}
	if ferr := <-first; ferr == nil {
		t.Error("the first connection's failed probe answered nil")
	}
	if got := probes.Load(); got != 2 {
		t.Errorf("probes = %d, want the first's and the waiter's own", got)
	}
}
