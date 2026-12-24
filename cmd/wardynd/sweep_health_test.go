// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// healthClock is a settable clock for the fake-clock tests below.
type healthClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *healthClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *healthClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// defaultSweepFlags parses the daemon's real flags with nothing set, so the
// default intervals under test are the shipped ones.
func defaultSweepFlags(t *testing.T) *bootFlags {
	t.Helper()
	for _, k := range []string{"WARDYN_AUTOSTOP_INTERVAL", "WARDYN_APPROVAL_EXPIRY_INTERVAL", "WARDYN_RECORDING_RETENTION_DAYS"} {
		ensureUnset(t, k)
	}
	prevArgs, prevFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args = prevArgs; flag.CommandLine = prevFlags })
	resetFlags(t)
	os.Args = []string{"wardynd-test"}
	return parseBootFlags()
}

// stubRunner is a non-nil runner: the registration only asks whether one exists.
type stubRunner struct{ runner.Runner }

func registeredFor(t *testing.T, in sweepInstall, clk *healthClock) *sweephealth.Tracker {
	t.Helper()
	tr := sweephealth.New(sweephealth.NewMemStore(), "r1", clk.now)
	registerSweepHealth(tr, in)
	return tr
}

func staleNames(t *testing.T, tr *sweephealth.Tracker) []string {
	t.Helper()
	st, err := tr.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	var out []string
	for _, s := range st {
		if s.Stale {
			out = append(out, s.Name)
		}
	}
	return out
}

// runDefaultInstall ticks every registered sweep on its own schedule, minute by
// minute, for d, skipping the sweeps in stopped.
func runDefaultInstall(t *testing.T, tr *sweephealth.Tracker, clk *healthClock, d time.Duration, stopped ...string) {
	t.Helper()
	ctx := context.Background()
	sweeps := tr.Registered()
	start := clk.now()
	for clk.now().Sub(start) < d {
		clk.advance(time.Minute)
		elapsed := clk.now().Sub(start)
		for _, s := range sweeps {
			if elapsed%s.Interval != 0 || slices.Contains(stopped, s.Name) {
				continue
			}
			if err := tr.Tick(ctx, s.Name, func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The default install registers its sweeps at their shipped intervals, and
// leaves out the ones whose start condition does not hold: recording retention
// is off by default.
func TestSweepHealth_DefaultInstallRegistersItsSweepsAtDefaultIntervals(t *testing.T) {
	f := defaultSweepFlags(t)
	srv := api.New(api.Config{Runner: stubRunner{}, ImageBuilder: &fakeSweepImageBuilder{}})
	clk := &healthClock{t: time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)}
	tr := registeredFor(t, sweepInstall{
		runner: true, autoStop: *f.autoStopInterval, approvalExpiry: *f.approvalExpiryInterval,
		recordingSweepable: true, recordingRetentionDays: *f.recordingRetention, runOutputPersist: *f.runOutputPersist, api: srv.HealthSweeps(),
	}, clk)

	want := map[string]time.Duration{
		sweephealth.IdleReaper:        time.Minute,
		sweephealth.ApprovalExpiry:    10 * time.Minute,
		sweephealth.TerminalSandbox:   5 * time.Minute,
		sweephealth.RunSecret:         15 * time.Minute,
		sweephealth.CredentialExpiry:  24 * time.Hour,
		sweephealth.RunWatcher:        time.Minute,
		sweephealth.RunMove:           time.Minute,
		sweephealth.OrphanedBuild:     30 * time.Minute,
		sweephealth.RunOutput:         time.Minute,
		sweephealth.RunQueue:          10 * time.Second,
		sweephealth.RunSchedule:       30 * time.Second,
		sweephealth.AWSSSORenewal:     time.Minute,
		sweephealth.EgressListRefresh: time.Minute,
	}
	got := map[string]time.Duration{}
	for _, s := range tr.Registered() {
		got[s.Name] = s.Interval
	}
	if len(got) != len(want) {
		t.Fatalf("registered %v, want %v (recording_retention is off by default and must not be registered)", got, want)
	}
	for name, iv := range want {
		if got[name] != iv {
			t.Errorf("%s registered at %s, want %s", name, got[name], iv)
		}
	}
}

// Advanced 73h with every tick succeeding, the default install reports no
// sweep_stale. With credential_expiry stopped, it reports it after 72h and
// not before, and names nothing else.
func TestSweepHealth_DefaultInstallFakeClock(t *testing.T) {
	f := defaultSweepFlags(t)
	srv := api.New(api.Config{Runner: stubRunner{}, ImageBuilder: &fakeSweepImageBuilder{}})
	in := sweepInstall{
		runner: true, autoStop: *f.autoStopInterval, approvalExpiry: *f.approvalExpiryInterval,
		recordingSweepable: true, recordingRetentionDays: *f.recordingRetention, runOutputPersist: *f.runOutputPersist, api: srv.HealthSweeps(),
	}

	t.Run("every tick succeeds", func(t *testing.T) {
		clk := &healthClock{t: time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)}
		tr := registeredFor(t, in, clk)
		runDefaultInstall(t, tr, clk, 73*time.Hour)
		if stale := staleNames(t, tr); len(stale) != 0 {
			t.Fatalf("after 73h of clean ticks, stale = %v, want none", stale)
		}
	})

	t.Run("credential_expiry stopped", func(t *testing.T) {
		clk := &healthClock{t: time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)}
		tr := registeredFor(t, in, clk)
		runDefaultInstall(t, tr, clk, 72*time.Hour-time.Minute, sweephealth.CredentialExpiry)
		if stale := staleNames(t, tr); len(stale) != 0 {
			t.Fatalf("one minute before 72h, stale = %v, want none", stale)
		}
		runDefaultInstall(t, tr, clk, time.Minute, sweephealth.CredentialExpiry)
		if stale := staleNames(t, tr); len(stale) != 1 || stale[0] != sweephealth.CredentialExpiry {
			t.Fatalf("at 72h with credential_expiry stopped, stale = %v, want only credential_expiry", stale)
		}
	})
}

// A default install with recording retention off and the approval sweeper
// disabled reports no sweep_stale, however long it runs: those sweeps are not
// registered, so they cannot be stale.
func TestSweepHealth_DisabledSweepsAreNeverStale(t *testing.T) {
	clk := &healthClock{t: time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)}
	tr := registeredFor(t, sweepInstall{
		runner: true, autoStop: time.Minute, approvalExpiry: 0,
		recordingSweepable: true, recordingRetentionDays: 0,
	}, clk)
	for _, s := range tr.Registered() {
		if s.Name == sweephealth.ApprovalExpiry || s.Name == sweephealth.RecordingRetention {
			t.Fatalf("%s registered although its start condition does not hold", s.Name)
		}
	}
	runDefaultInstall(t, tr, clk, 100*time.Hour)
	if stale := staleNames(t, tr); len(stale) != 0 {
		t.Fatalf("stale = %v, want none", stale)
	}
}

// A replica registers the sweeps whose condition holds on this install whether
// or not it ever holds the sweeper lock, and a retention window turns the
// recording sweep on.
func TestSweepHealth_RegistrationDoesNotDependOnTheLock(t *testing.T) {
	clk := &healthClock{t: time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)}
	tr := registeredFor(t, sweepInstall{
		runner: false, autoStop: time.Minute, approvalExpiry: time.Hour,
		recordingSweepable: true, recordingRetentionDays: 30,
	}, clk)
	got := map[string]bool{}
	for _, s := range tr.Registered() {
		got[s.Name] = true
	}
	for _, name := range []string{sweephealth.ApprovalExpiry, sweephealth.RecordingRetention, sweephealth.RunSecret, sweephealth.CredentialExpiry} {
		if !got[name] {
			t.Errorf("%s not registered", name)
		}
	}
	for _, name := range []string{sweephealth.IdleReaper, sweephealth.TerminalSandbox} {
		if got[name] {
			t.Errorf("%s registered with no runner", name)
		}
	}
}

// failingSweeps stands in for the sweeps of this package, each with a
// dependency that fails.
type failingSweeps struct{ err error }

func (f failingSweeps) SweepRunSecrets(context.Context) (int, error)         { return 0, f.err }
func (f failingSweeps) SweepExpiredCredentials(context.Context) (int, error) { return 0, f.err }
func (f failingSweeps) RenewAWSSSOCredentials(context.Context) (int, error)  { return 0, f.err }
func (f failingSweeps) RefreshListSources(context.Context) (int, error)      { return 0, f.err }
func (f failingSweeps) MaskListSourceCredentials(context.Context) error      { return f.err }
func (f failingSweeps) Sweep(time.Duration) (int, error)                     { return 0, f.err }
func (f failingSweeps) SweepTerminalSandboxesAfter(context.Context, store.RunCursor, int) (int, int, store.RunCursor, error) {
	return 0, 0, store.RunCursor{}, f.err
}

// An erroring tick moves the attempt and never the success, for each sweep in
// this package; a clean one moves both. The sweeps run their real loops.
func TestSweepers_ErroringTickIsAnAttemptNotASuccess(t *testing.T) {
	type run func(ctx context.Context, tr *sweephealth.Tracker, f failingSweeps)
	sweeps := map[string]run{
		sweephealth.RunSecret: func(ctx context.Context, tr *sweephealth.Tracker, f failingSweeps) {
			runSecretSweeper(ctx, f, time.Millisecond, tr)
		},
		sweephealth.CredentialExpiry: func(ctx context.Context, tr *sweephealth.Tracker, f failingSweeps) {
			runCredentialSweeper(ctx, f, time.Millisecond, tr)
		},
		sweephealth.AWSSSORenewal: func(ctx context.Context, tr *sweephealth.Tracker, f failingSweeps) {
			runAWSSSORenewer(ctx, f, time.Millisecond, tr)
		},
		sweephealth.EgressListRefresh: func(ctx context.Context, tr *sweephealth.Tracker, f failingSweeps) {
			runEgressListRefresher(ctx, f, time.Millisecond, tr)
		},
		sweephealth.RecordingRetention: func(ctx context.Context, tr *sweephealth.Tracker, f failingSweeps) {
			runRecordingSweeper(ctx, f, nil, time.Millisecond, time.Hour, tr)
		},
		sweephealth.TerminalSandbox: func(ctx context.Context, tr *sweephealth.Tracker, f failingSweeps) {
			runTerminalSandboxSweeper(ctx, f, nil, time.Millisecond, tr)
		},
		sweephealth.ApprovalExpiry: func(ctx context.Context, tr *sweephealth.Tracker, f failingSweeps) {
			st := &sweepStore{}
			failing := listFailingApprovals{sweepStore: st, err: f.err}
			runApprovalSweeper(ctx, failing, time.Millisecond, time.Hour, nil, tr)
		},
	}
	for name, runSweep := range sweeps {
		for _, tc := range []struct {
			label string
			err   error
		}{{"erroring", errors.New("dependency down")}, {"clean", nil}} {
			t.Run(name+"/"+tc.label, func(t *testing.T) {
				ticks := sweephealth.NewMemStore()
				tr := sweephealth.New(ticks, "r1", nil)
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() { defer close(done); runSweep(ctx, tr, failingSweeps{err: tc.err}) }()
				deadline := time.Now().Add(5 * time.Second)
				for {
					got, _ := ticks.Ticks(context.Background())
					if tk := got[name]; !tk.AttemptedAt.IsZero() && (tc.err != nil || !tk.SucceededAt.IsZero()) {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("the sweep recorded nothing")
					}
					time.Sleep(time.Millisecond)
				}
				cancel()
				<-done
				got, _ := ticks.Ticks(context.Background())
				tk := got[name]
				if tc.err != nil && !tk.SucceededAt.IsZero() {
					t.Fatalf("an erroring tick recorded a success at %s", tk.SucceededAt)
				}
				if tc.err == nil && tk.SucceededAt.IsZero() {
					t.Fatal("a clean tick recorded no success")
				}
			})
		}
	}
}

// listFailingApprovals is the approval store whose listing fails (or works).
type listFailingApprovals struct {
	*sweepStore
	err error
}

func (l listFailingApprovals) ListExpiredPendingApprovals(ctx context.Context, now, cutoff time.Time, afterID uuid.UUID, limit int) ([]types.ApprovalRequest, error) {
	if l.err != nil {
		return nil, l.err
	}
	return l.sweepStore.ListExpiredPendingApprovals(ctx, now, cutoff, afterID, limit)
}

// ephemeralSweepRecorder is a credential-sweep server that also sweeps the expired handoff rows.
type ephemeralSweepRecorder struct {
	failingSweeps
	calls chan struct{}
}

func (e ephemeralSweepRecorder) SweepExpiredEphemeral(context.Context) (int, error) {
	select {
	case e.calls <- struct{}{}:
	default:
	}
	return 0, nil
}

// The credential sweep's tick also clears expired attach tickets and delegated tokens.
func TestRunCredentialSweeper_AlsoSweepsExpiredEphemeralRows(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := ephemeralSweepRecorder{calls: make(chan struct{}, 1)}
	go runCredentialSweeper(ctx, rec, time.Hour, nil)
	select {
	case <-rec.calls:
	case <-time.After(10 * time.Second):
		t.Fatal("the credential sweep never swept the expired attach tickets and delegated tokens")
	}
}

// The run-history retention sweep is registered only when a window is set: unset (0) it never runs, so it has no
// series and can never be stale.
func TestRegisterSweepHealth_RunRetentionOnlyWhenSet(t *testing.T) {
	for _, tc := range []struct {
		days int
		want bool
	}{{0, false}, {30, true}} {
		clk := &healthClock{t: time.Now().UTC().Truncate(time.Second)}
		tr := registeredFor(t, sweepInstall{runHistoryRetentionDays: tc.days}, clk)
		got := false
		for _, s := range tr.Registered() {
			if s.Name == sweephealth.RunRetention {
				got = true
				if s.Interval != runRetentionSweepInterval {
					t.Errorf("run_retention interval = %v, want %v", s.Interval, runRetentionSweepInterval)
				}
			}
		}
		if got != tc.want {
			t.Errorf("days %d: run_retention registered = %v, want %v", tc.days, got, tc.want)
		}
	}
}

// deletingSweep deletes n recordings on every Sweep.
type deletingSweep int

func (n deletingSweep) Sweep(time.Duration) (int, error) { return int(n), nil }

// ctxRecorder records an event only on a live context, as a store write on an ended one fails.
type ctxRecorder struct{ got []types.AuditEvent }

func (c *ctxRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.got = append(c.got, ev)
	return nil
}

// TestRecordingSweepTickAuditsAfterTheTermEnds: a tick whose leader term ended after it deleted recordings still
// writes the recording.retention.sweep row, since the deletions cannot be undone.
func TestRecordingSweepTickAuditsAfterTheTermEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rec := &ctxRecorder{}
	if err := recordingSweepTick(ctx, deletingSweep(3), rec, time.Hour, new([]deletionRow)); err != nil {
		t.Fatal(err)
	}
	if len(rec.got) != 1 || rec.got[0].Action != "recording.retention.sweep" {
		t.Fatalf("audit rows = %v, want one recording.retention.sweep row", rec.got)
	}
}

// answeringRecorder keeps every event and answers each with the next error.
type answeringRecorder struct {
	errs []error
	got  []types.AuditEvent
}

func (r *answeringRecorder) Record(_ context.Context, ev types.AuditEvent) error {
	r.got = append(r.got, ev)
	err := r.errs[0]
	r.errs = r.errs[1:]
	return err
}

// TestRecordingSweepTickCarriesAnUnwrittenCount: a row that was not kept is tried again as it was, id and time
// included, on a tick that deletes nothing too, and later deletions get a row of their own; a stored or spooled
// row is not written again.
func TestRecordingSweepTickCarriesAnUnwrittenCount(t *testing.T) {
	down := errors.New("store down")
	rec := &answeringRecorder{errs: []error{down, down, fmt.Errorf("%w: %w", audit.ErrSpooled, down), nil, nil}}
	var owed []deletionRow
	for _, n := range []int{3, 2, 0, 4, 0} { // the last tick owes nothing and writes no row
		if err := recordingSweepTick(t.Context(), deletingSweep(n), rec, time.Hour, &owed); err != nil {
			t.Fatal(err)
		}
	}
	var counts []int
	for _, ev := range rec.got {
		var d struct{ Deleted int }
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		counts = append(counts, d.Deleted)
	}
	if want := []int{3, 3, 3, 2, 4}; !slices.Equal(counts, want) || len(owed) != 0 {
		t.Fatalf("deleted counts = %v, %d rows owed, want %v and 0", counts, len(owed), want)
	}
	for _, ev := range rec.got[1:3] {
		if ev.ID != rec.got[0].ID || !ev.Time.Equal(rec.got[0].Time) {
			t.Errorf("a retried row has id %s and time %s, want %s and %s", ev.ID, ev.Time, rec.got[0].ID, rec.got[0].Time)
		}
	}
}

// A term that ends with a count still owed tries its row once more, on a context of its own with a bound, and logs
// the count when that fails too.
func TestRecordingSweeperLastTryWhenItsTermEnds(t *testing.T) {
	down := errors.New("store down")
	for name, tc := range map[string]struct {
		last error
		lost bool
	}{"stored": {nil, false}, "spooled": {fmt.Errorf("%w: %w", audit.ErrSpooled, down), false}, "refused": {down, true}} {
		t.Run(name, func(t *testing.T) {
			logs := captureSlog(t)
			ctx, end := context.WithCancel(t.Context())
			rec := &termRecorder{end: end, first: down, last: tc.last}
			runRecordingSweeper(ctx, &onceSweep{n: 3}, rec, 200*time.Millisecond, time.Hour, nil) // no second tick is due when the term ends
			if rec.calls != 2 || !rec.bounded || !strings.Contains(rec.data, `"deleted":3`) {
				t.Errorf("%d writes, the last on a live bounded context %v with %s; want 2, true and 3 deleted", rec.calls, rec.bounded, rec.data)
			}
			if got := strings.Contains(logs.String(), "RECORDING DELETIONS NOT IN THE AUDIT LOG"); got != tc.lost {
				t.Errorf("lost count logged = %v, want %v: %s", got, tc.lost, logs)
			}
		})
	}
}

// onceSweep deletes n recordings on its first Sweep and none after.
type onceSweep struct{ n int }

func (s *onceSweep) Sweep(time.Duration) (int, error) {
	n := s.n
	s.n = 0
	return n, nil
}

// termRecorder ends the term during its first write, which it answers with first, and answers later ones with last.
type termRecorder struct {
	end         context.CancelFunc
	first, last error
	calls       int
	bounded     bool
	data        string
}

func (r *termRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	r.calls++
	if r.calls == 1 {
		r.end()
		return r.first
	}
	_, r.bounded = ctx.Deadline()
	r.bounded = r.bounded && ctx.Err() == nil
	r.data = string(ev.Data)
	return r.last
}

// A stop waits for the recording sweeper, which writes its last rows after its context ended (WaitBackground).
func TestAStopWaitsForTheRecordingSweeper(t *testing.T) {
	src, err := os.ReadFile("boot_serve.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `swept := leaderGo(rootCtx, leader, "recording.sweeper",`) ||
		!strings.Contains(string(src), `srv.GoBackground(func() { <-swept })`) {
		t.Error("boot_serve.go does not have the stop wait for the recording sweeper")
	}
}
