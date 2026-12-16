// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A measurement, not a gate (#4064): how long a UI session's starts wait for one run's start lock when 50 browsers
// open it at once. Each browser runs a launcher probe, a relay dial and a desktop open, the three starts a UI
// session makes under the lock (uiEnsureApp, uiDial's relay exec, openDesktopDisplay), on the Postgres lock the
// production server takes, against a run whose runner is an in-process fake. The wait is read from outside the lock
// code: every operation is timed from the moment it begins to the moment it ends, the one interval every outcome has
// (a refusal never reaches the runner), and the moment a start reaches the runner, which it does only once it holds
// the lock and has read the run, is logged apart. The test logs the numbers and asserts only that every operation
// ends within loadLimit of beginning, whatever it returns.

const (
	loadBrowsers = 50
	loadOps      = 3 * loadBrowsers
	loadLimit    = 60 * time.Second
)

// loadStamp is one operation's clock: when it began and when its start reached the runner.
type loadStamp struct {
	begin   time.Time
	once    sync.Once
	reached time.Time
}

type loadStampKey struct{}

// stampArrival marks the moment ctx's operation reached the runner, once.
func stampArrival(ctx context.Context) {
	if s, ok := ctx.Value(loadStampKey{}).(*loadStamp); ok {
		s.once.Do(func() { s.reached = time.Now() })
	}
}

// loadRunner is a runner whose exec and desktop dial answer at once, stamping the operation that made them.
type loadRunner struct{ *sshFakeRunner }

func (r loadRunner) ExecStream(ctx context.Context, ref string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	stampArrival(ctx)
	return r.sshFakeRunner.ExecStream(ctx, ref, spec)
}

func (r loadRunner) DialDesktop(ctx context.Context, _ string) (io.ReadWriteCloser, error) {
	stampArrival(ctx)
	a, b := net.Pipe()
	go func() { _, _ = io.Copy(io.Discard, b); _ = b.Close() }() // ends when a closes
	return a, nil
}

// loadResult is one operation's outcome.
type loadResult struct {
	kind     string
	err      error
	took     time.Duration // begin to the operation's end, for every outcome
	arrival  time.Duration // begin to the runner; meaningful only when reached
	reached  bool
	finished bool
}

// TestUIStartLockLoad_PG logs how long 50 concurrent browsers' launcher probes, relay dials and desktop opens wait
// for one run's start lock (#4064). Skipped under -short. It asserts liveness only: each operation ends within
// loadLimit of beginning, whether it succeeded, was refused or timed out.
func TestUIStartLockLoad_PG(t *testing.T) {
	if testing.Short() {
		t.Skip("a load measurement")
	}
	rig, _ := desktopPGRig(t)
	rig.srv.locks.override = rig.env.st.Locker() // the cross-replica lock, as production takes it
	lr := loadRunner{rig.runner}
	rig.srv.cfg.Runner = lr
	run := rig.run

	sessionFor := func(app string) uiSession {
		now := time.Now()
		return uiSession{Run: run.ID, App: app, Port: uiTestPort, Desktop: app == uiDesktopAppName, Principal: rig.principal,
			Role: oidc.RoleUser, Expires: now.Add(time.Hour).Unix(), IssuedAt: now.Unix(), AuthorizedAt: now.Unix(),
			Via: &types.DelegationVia{Delegate: rig.d.ID, Grant: rig.grant.ID}}
	}
	// probe is a browser's launcher probe: each browser opens its own app, so none is answered from another's ready
	// mark (uiProbeTurn) and every probe takes the lock.
	probe := func(ctx context.Context, i int) error {
		return rig.srv.uiEnsureApp(ctx, run, sessionFor(fmt.Sprintf("load-%d", i)))
	}
	// relay is uiDial's relay exec into the app's port.
	relay := func(ctx context.Context, _ int) error {
		sess, err := rig.srv.execFresh(ctx, run.ID, uiLiveRunWords, runner.ExecSpec{Argv: sshRelayArgv(run.MachineKind, uiTestPort)})
		if err == nil {
			closeExecSession(sess)
		}
		return err
	}
	// open is a desktop stream's display dial.
	open := func(ctx context.Context, _ int) error {
		display, _, code, why := rig.srv.openDesktopDisplay(ctx, sessionFor(uiDesktopAppName), lr, false, time.Time{})
		if display != nil {
			_ = display.Close()
			return nil
		}
		return fmt.Errorf("desktop open refused (%d): %s", code, why)
	}
	kinds := []struct {
		name string
		do   func(context.Context, int) error
	}{{"probe", probe}, {"relay", relay}, {"desktop", open}}

	// One pass first, so the pool's connections and the backend's are open before the goroutines are counted.
	for _, k := range kinds {
		ctx := context.WithValue(context.Background(), loadStampKey{}, &loadStamp{})
		if err := k.do(ctx, -1); err != nil {
			t.Logf("warm-up %s: %v", k.name, err)
		}
	}
	time.Sleep(time.Second) // what the warm-up left running winds down
	before := runtime.NumGoroutine()

	results := make([]loadResult, loadOps)
	stamps := make([]*loadStamp, loadOps)
	gate := make(chan struct{})
	var ready, done sync.WaitGroup
	for b := range loadBrowsers {
		for ki, k := range kinds {
			idx := b*len(kinds) + ki
			stamps[idx] = &loadStamp{}
			results[idx].kind = k.name
			ready.Add(1)
			done.Add(1)
			go func() {
				defer done.Done()
				ready.Done()
				<-gate
				// The deadline runs from the barrier, so an operation the context stops has taken at least loadLimit.
				stamps[idx].begin = time.Now()
				ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), loadStampKey{}, stamps[idx]), loadLimit)
				defer cancel()
				err := k.do(ctx, b)
				end := time.Now()
				r := &results[idx]
				r.err, r.finished = err, true
				r.took = end.Sub(stamps[idx].begin)
				if !stamps[idx].reached.IsZero() {
					r.arrival, r.reached = stamps[idx].reached.Sub(stamps[idx].begin), true
				}
			}()
		}
	}
	ready.Wait()
	began := time.Now()
	close(gate)
	finished := make(chan struct{})
	go func() { done.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(loadLimit + 10*time.Second):
		t.Fatalf("operations still running %v after the barrier", time.Since(began))
	}
	total := time.Since(began)

	var all, arrivals []time.Duration
	byKind := map[string][]time.Duration{}
	refused := 0
	for _, r := range results {
		if late := lateOperation(r, loadLimit); late != "" {
			t.Error(late)
		}
		if r.reached {
			arrivals = append(arrivals, r.arrival)
		}
		if r.err != nil {
			refused++
		}
		all = append(all, r.took)
		byKind[r.kind] = append(byKind[r.kind], r.took)
	}
	t.Logf("start-lock load: n=%d p50=%v p95=%v max=%v total=%v (end to end: begin to end of the operation, every outcome)", len(all), quantile(all, 0.50), quantile(all, 0.95), quantile(all, 1), total)
	for _, k := range kinds {
		w := byKind[k.name]
		t.Logf("start-lock load: end to end: %s n=%d p50=%v p95=%v max=%v", k.name, len(w), quantile(w, 0.50), quantile(w, 0.95), quantile(w, 1))
	}
	t.Logf("start-lock load: runner arrival (begin to the runner, only the operations that reached it): n=%d of %d p50=%v p95=%v max=%v", len(arrivals), len(all), quantile(arrivals, 0.50), quantile(arrivals, 0.95), quantile(arrivals, 1))
	t.Logf("start-lock load: %d of %d operations ended in a refusal or error", refused, len(all))
	for _, r := range results {
		if r.err != nil {
			t.Logf("start-lock load: first refusal: %s: %v", r.kind, r.err)
			break
		}
	}

	if after := settledGoroutines(before, 15*time.Second); after > before {
		buf := make([]byte, 1<<16)
		t.Errorf("goroutines left behind: before=%d after=%d\n%s", before, after, buf[:runtime.Stack(buf, true)])
	}
}

// lateOperation is why r broke the load test's one assertion, or "" when it kept it: it must have ended, and within
// limit of beginning. It reads only the times, never r's error, so an operation that returns a success, a refusal or
// a refusal turned into text after limit is as late as one the context stopped.
func lateOperation(r loadResult, limit time.Duration) string {
	if !r.finished {
		return fmt.Sprintf("%s did not end: %v", r.kind, r.err)
	}
	if r.took > limit {
		return fmt.Sprintf("%s ended %v after beginning, over the %v limit (returned: %v)", r.kind, r.took, limit, r.err)
	}
	return ""
}

// quantile is the q-th quantile of d by rank (q=1 is the maximum), 0 for none.
func quantile(d []time.Duration, q float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := slices.Clone(d)
	slices.Sort(s)
	i := min(int(q*float64(len(s))+0.5), len(s)) - 1
	return s[max(i, 0)]
}

// settledGoroutines is the goroutine count once it is at or below want, or after within, whichever comes first.
func settledGoroutines(want int, within time.Duration) int {
	deadline := time.Now().Add(within)
	for {
		n := runtime.NumGoroutine()
		if n <= want || !time.Now().Before(deadline) {
			return n
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestUIStartLockLoadLateOperation: the load test's one assertion reads an operation's times, not its error. A
// success, a refusal and a refusal turned into text (an error that is no deadline) that ended after the limit are all late; one
// that ended on time, even with an error, is not; one that never ended is reported as such.
func TestUIStartLockLoadLateOperation(t *testing.T) {
	const limit = time.Minute
	cases := []struct {
		name string
		r    loadResult
		late bool
	}{
		{"late success", loadResult{kind: "probe", finished: true, took: limit + time.Second}, true},
		{"late refusal", loadResult{kind: "relay", finished: true, took: limit + time.Second, err: errors.New("refused")}, true},
		{"late refusal turned into text", loadResult{kind: "desktop", finished: true, took: 2 * limit, err: fmt.Errorf("desktop open refused (503): busy")}, true},
		{"late deadline", loadResult{kind: "probe", finished: true, took: limit + time.Millisecond, err: context.DeadlineExceeded}, true},
		{"on time", loadResult{kind: "probe", finished: true, took: limit}, false},
		{"on time with a refusal", loadResult{kind: "relay", finished: true, took: time.Second, err: errors.New("refused")}, false},
		{"never ended", loadResult{kind: "desktop"}, true},
	}
	for _, tc := range cases {
		if got := lateOperation(tc.r, limit) != ""; got != tc.late {
			t.Errorf("%s: late = %v (%q), want %v", tc.name, got, lateOperation(tc.r, limit), tc.late)
		}
	}
}
