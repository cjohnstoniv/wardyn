// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// stoppableBuilder is an image builder whose builds run until their context
// ends, as a pull or a build that honours cancellation does. A closed release
// ends them built instead. stopErr is what stopping cost the builder.
type stoppableBuilder struct {
	entered chan struct{} // one send per build that started
	release chan struct{}
	stopErr error
	calls   atomic.Int32
}

func newStoppableBuilder() *stoppableBuilder {
	return &stoppableBuilder{entered: make(chan struct{}, 4), release: make(chan struct{})}
}

func (b *stoppableBuilder) build(ctx context.Context, tag string) (BuiltImage, error) {
	b.calls.Add(1)
	b.entered <- struct{}{}
	select {
	case <-b.release:
		return BuiltImage{Ref: tag, ID: "sha256:built"}, nil
	case <-ctx.Done():
		return BuiltImage{}, errors.Join(fmt.Errorf("envbuild: build cancelled or timed out: %w", ctx.Err()), b.stopErr)
	}
}

func (b *stoppableBuilder) FinalizeBase(ctx context.Context, _, tag string, _ io.Writer, _ bool) (BuiltImage, error) {
	return b.build(ctx, tag)
}

func (b *stoppableBuilder) BuildDevcontainer(ctx context.Context, _, _, tag string, _ io.Writer) (BuiltImage, error) {
	return b.build(ctx, tag)
}

func (b *stoppableBuilder) BuildFromDevcontainerFiles(ctx context.Context, _ map[string]string, tag string, _ io.Writer) (BuiltImage, error) {
	return b.build(ctx, tag)
}

// liveCtxAudit counts the rows written on a context that had already ended.
type liveCtxAudit struct {
	recRecorder
	dead atomic.Int32
}

func (a *liveCtxAudit) Record(ctx context.Context, ev types.AuditEvent) error {
	if ctx.Err() != nil {
		a.dead.Add(1)
	}
	return a.recRecorder.Record(ctx, ev)
}

// runBuildDoors are the four places a run's image is built: the three arms of
// create (a wrapped base image, a devcontainer repo, an onboarded workspace) and
// a workspace run's launch. build reports whether the launch goes on to
// dispatch the run.
//
// step is the failed step the door's row names in place of the build's error (the create doors that wrap a base
// image, build a devcontainer repo or build a workspace's saved image), whose error is in the server log; "" for a door whose row keeps the builder's
// own output.
var runBuildDoors = []struct {
	name  string
	step  string
	build func(*Server, context.Context, uuid.UUID) bool
}{
	{"create wraps a base image", auditStepBuildRunImage, func(s *Server, ctx context.Context, id uuid.UUID) bool {
		_, _, failed := s.resolveCreateRunImage(ctx, createRunRequest{Agent: "claude-code", Image: "ubuntu:24.04"}, types.AgentRun{ID: id}, nil)
		return !failed
	}},
	{"create builds a devcontainer repo", auditStepBuildRunImage, func(s *Server, ctx context.Context, id uuid.UUID) bool {
		_, _, failed := s.resolveCreateRunImage(ctx, createRunRequest{Agent: "claude-code", DevcontainerRepo: "https://github.com/acme/widgets"}, types.AgentRun{ID: id}, nil)
		return !failed
	}},
	{"create builds a workspace's image", auditStepBuildRunImage, func(s *Server, ctx context.Context, id uuid.UUID) bool {
		_, _, failed := s.resolveCreateRunImage(ctx, createRunRequest{Agent: "claude-code"}, types.AgentRun{ID: id}, []types.Workspace{buildDoorWorkspace()})
		return !failed
	}},
	{"a workspace run builds its image", "", func(s *Server, ctx context.Context, id uuid.UUID) bool {
		_, _, err := s.workspaceRunImage(ctx, id, buildDoorWorkspace())
		return err == nil
	}},
}

func buildDoorWorkspace() types.Workspace {
	return types.Workspace{ID: uuid.New(), BaseImage: &types.WorkspaceBaseImage{Kind: "registry", Image: "ubuntu:24.04"}}
}

// runBuildFixture is a server with no runner and one PENDING run, on a context
// that ends with the test so a build nothing stopped does not outlive it.
func runBuildFixture(t *testing.T, b *stoppableBuilder) (*Server, *createDetachStore, *liveCtxAudit, types.AgentRun, context.Context) {
	t.Helper()
	st := newCreateDetachStore()
	audit := &liveCtxAudit{}
	cfg := baseTestConfig(newHarness(t), st)
	cfg.Audit, cfg.ImageBuilder = audit, b
	run := newFinalizeRun()
	run.State = types.RunPending
	if _, err := st.CreateRun(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return New(cfg), st, audit, run, ctx
}

// killClaim is the first half of a kill: the KILLED write, then the notice that
// stops what is starting the run.
func killClaim(t *testing.T, srv *Server, run types.AgentRun) {
	t.Helper()
	if ok, err := srv.claimKillTransition(context.Background(), run); err != nil || !ok {
		t.Fatalf("kill claim = %v, %v", ok, err)
	}
}

func waitBuild(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestRunBuild_AKillStopsTheBuild: a kill of a run whose image is building ends
// the build's context at each of the four doors, the run stays KILLED, and the
// build's failure row is written on a context the kill did not end. The row
// carries whatever the builder reported about stopping; nothing says the host
// is clean.
func TestRunBuild_AKillStopsTheBuild(t *testing.T) {
	uncleared := errors.New("envbuild: remove the build container: daemon unreachable")
	for _, door := range runBuildDoors {
		for _, stopErr := range []error{nil, uncleared} {
			name := door.name
			if stopErr != nil {
				name += ", and the builder could not clean up"
			}
			t.Run(name, func(t *testing.T) {
				logs := captureSlog(t)
				b := newStoppableBuilder()
				b.stopErr = stopErr
				srv, st, audit, run, ctx := runBuildFixture(t, b)
				done := make(chan struct{})
				go func() {
					defer close(done)
					door.build(srv, ctx, run.ID)
				}()
				waitBuild(t, b.entered, "the build to start")

				killClaim(t, srv, run)
				waitBuild(t, done, "the build to end with its run's kill")

				if got := st.state(run.ID); got != types.RunKilled {
					t.Errorf("state = %s, want the kill's KILLED left alone", got)
				}
				row := findAudit(audit.snapshot(), run.ID, "run.build", "failure")
				// Where the row names a step, the cancelled build and what it could not clean up are in the log.
				where, text := "row", ""
				if row != nil {
					text = string(row.Data)
				}
				if door.step != "" {
					if row == nil || !strings.Contains(text, door.step) {
						t.Fatalf("run.build failure row = %v, want one naming the step %q", row, door.step)
					}
					where, text = "log", logs.String()
				}
				if row == nil || !strings.Contains(text, "context canceled") {
					t.Fatalf("run.build failure %s = %q, want the cancelled build", where, text)
				}
				if stopErr != nil && !strings.Contains(text, "daemon unreachable") {
					t.Errorf("run.build failure %s = %s, want what the builder could not clean up", where, text)
				}
				if n := audit.dead.Load(); n != 0 {
					t.Errorf("%d audit rows were written on a context that had ended", n)
				}
			})
		}
	}
}

// TestRunBuild_AKilledRunBuildsNothing: a kill that landed before the build
// registered found nothing to cancel, so the run is read again after the
// registration and a terminal one starts no build.
func TestRunBuild_AKilledRunBuildsNothing(t *testing.T) {
	for _, door := range runBuildDoors {
		t.Run(door.name, func(t *testing.T) {
			b := newStoppableBuilder()
			close(b.release)
			srv, st, _, run, ctx := runBuildFixture(t, b)
			killClaim(t, srv, run)

			door.build(srv, ctx, run.ID)

			if n := b.calls.Load(); n != 0 {
				t.Errorf("builds started for a killed run = %d, want 0", n)
			}
			if got := st.state(run.ID); got != types.RunKilled {
				t.Errorf("state = %s, want KILLED", got)
			}
		})
	}
}

// builtImageStore is createDetachStore that also caches a workspace's built image.
type builtImageStore struct{ *createDetachStore }

func (builtImageStore) SetWorkspaceBuiltImage(context.Context, uuid.UUID, string, string, string, string, *types.ImageBuild) (bool, error) {
	return true, nil
}

// unreadRunStore is builtImageStore whose run reads fail.
type unreadRunStore struct{ builtImageStore }

func (unreadRunStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{}, errors.New("store: get run: connection reset")
}

// TestRunBuild_AnUnreadRunIsNotBuiltOrDispatched: a run that cannot be read
// when its build registers may be one a kill ended before the registration, so
// at each door no build starts and the launch does not go on to dispatch. The
// build's failure row names why; a run still PENDING is failed, and a run the
// kill already ended stays KILLED. A readable live run still builds and
// dispatches.
func TestRunBuild_AnUnreadRunIsNotBuiltOrDispatched(t *testing.T) {
	for _, door := range runBuildDoors {
		for _, tc := range []struct {
			name      string
			killed    bool
			unread    bool
			wantState types.RunState
		}{
			{name: "killed before the registration", killed: true, unread: true, wantState: types.RunKilled},
			{name: "still pending", unread: true, wantState: types.RunFailed},
			{name: "readable and live", wantState: types.RunPending},
		} {
			t.Run(door.name+", "+tc.name, func(t *testing.T) {
				b := newStoppableBuilder()
				close(b.release)
				srv, st, audit, run, ctx := runBuildFixture(t, b)
				if tc.killed {
					killClaim(t, srv, run)
				}
				srv.cfg.Store = builtImageStore{st}
				if tc.unread {
					srv.cfg.Store = unreadRunStore{builtImageStore{st}}
				}

				dispatches := door.build(srv, ctx, run.ID)

				if builds := b.calls.Load(); (builds != 0) != !tc.unread {
					t.Errorf("builds = %d, want one only for a readable run", builds)
				}
				if dispatches != !tc.unread {
					t.Errorf("dispatches = %t, want %t", dispatches, !tc.unread)
				}
				if door.name == "a workspace run builds its image" {
					return // the launch's own abort fails the run (TestLaunchRecordRun_AnUnreadRunAborts)
				}
				if got := st.state(run.ID); got != tc.wantState {
					t.Errorf("state = %s, want %s", got, tc.wantState)
				}
				row := findAudit(audit.snapshot(), run.ID, "run.build", "failure")
				if (row != nil) != tc.unread {
					t.Fatalf("run.build failure row = %v, want one exactly when the run could not be read", row)
				}
				if row != nil && (!strings.Contains(string(row.Data), errRunUnreadBeforeBuild.Error()) || strings.Contains(string(row.Data), "connection reset")) {
					t.Errorf("run.build failure row = %s, want the fixed reason and not the store's error", row.Data)
				}
			})
		}
	}
}

// launchStore is dispatchTestStore with the image write a launch makes.
type launchStore struct{ *dispatchTestStore }

func (launchStore) SetRunImage(context.Context, uuid.UUID, string) error { return nil }

// heldCreateRunner holds CreateSandbox until its context ends.
type heldCreateRunner struct {
	*fakeRunner
	entered chan struct{}
}

func (r *heldCreateRunner) CreateSandbox(ctx context.Context, _ runner.SandboxSpec) (runner.Sandbox, error) {
	r.entered <- struct{}{}
	<-ctx.Done()
	return runner.Sandbox{}, ctx.Err()
}

// TestRunBuild_KeepsTheQueueAndDispatchRegistrations: a run started from a pool
// queue is registered for its kill three times in turn, by the queue start, the
// build and the dispatch. The build's registration is its own: a kill during the
// build reaches the queue start's too, a finished build leaves the queue start's
// in place, and a kill during the create that follows still stops that create.
func TestRunBuild_KeepsTheQueueAndDispatchRegistrations(t *testing.T) {
	launch := func(t *testing.T, withRunner bool) (*Server, *dispatchTestStore, *stoppableBuilder, *heldCreateRunner, context.Context, func(), <-chan struct{}) {
		t.Helper()
		rn := &heldCreateRunner{fakeRunner: &fakeRunner{}, entered: make(chan struct{}, 1)}
		srv, st, _, run := dispatchTeardownFixture(t, rn, types.RunPending)
		srv.cfg.Store = launchStore{st}
		if !withRunner {
			srv.cfg.Runner = nil
		}
		b := newStoppableBuilder()
		srv.cfg.ImageBuilder = b
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		// What startQueuedRun holds across the launch.
		queued, untrack := srv.creates.track(ctx, run.ID)
		t.Cleanup(untrack)
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.finishCreateRunLaunch(ctx, createRunLaunch{
				req:     createRunRequest{Agent: "claude-code", Image: "ubuntu:24.04"},
				spec:    types.RunPolicySpec{MinConfinementClass: types.CC1},
				ceiling: ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()),
				created: run, runToken: "run-token",
			})
		}()
		waitBuild(t, b.entered, "the build to start")
		kill := func() {
			st.mu.Lock()
			st.state = types.RunKilled
			st.mu.Unlock()
			srv.cancelCreate(run.ID)
		}
		return srv, st, b, rn, queued, kill, done
	}

	t.Run("a kill during the build reaches the queue start as well", func(t *testing.T) {
		_, st, _, rn, queued, kill, done := launch(t, true)
		kill()
		waitBuild(t, done, "the launch to end with its run's kill")
		if queued.Err() == nil {
			t.Error("the queue start's registration was not cancelled")
		}
		if len(rn.entered) != 0 || st.State() != types.RunKilled {
			t.Errorf("creates = %d, state = %s; want no sandbox and the run KILLED", len(rn.entered), st.State())
		}
	})

	t.Run("a finished build leaves the queue start's registration in place", func(t *testing.T) {
		_, _, b, _, queued, kill, done := launch(t, false)
		close(b.release)
		waitBuild(t, done, "the launch to end")
		if queued.Err() != nil {
			t.Fatal("the build ended the queue start's context")
		}
		kill()
		if queued.Err() == nil {
			t.Error("the build removed the queue start's registration: a later kill no longer reaches it")
		}
	})

	t.Run("a kill during the create after the build stops the create", func(t *testing.T) {
		_, st, b, rn, _, kill, done := launch(t, true)
		close(b.release)
		waitBuild(t, rn.entered, "CreateSandbox to start")
		kill()
		waitBuild(t, done, "the launch to end with its run's kill")
		if got := st.State(); got != types.RunKilled {
			t.Errorf("state = %s, want KILLED", got)
		}
	})
}

// unreadRecordStore is recordAbortStore whose run reads fail.
type unreadRecordStore struct{ *recordAbortStore }

func (unreadRecordStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{}, errors.New("store: get run: connection reset")
}

// TestLaunchRecordRun_AnUnreadRunAborts: a workspace run whose run cannot be
// read before its image build is not launched on the convention image in the
// built one's place: the launch aborts, which fails the run, revokes it and
// frees the workspace's step slot, and no sandbox is created.
func TestLaunchRecordRun_AnUnreadRunAborts(t *testing.T) {
	h := newHarness(t)
	fake := &recordAbortStore{ws: buildDoorWorkspace()}
	fake.ws.Kind, fake.ws.Source, fake.ws.Status = types.WorkspaceKindLocalDir, "/w", types.WorkspaceScanned
	b := newStoppableBuilder()
	close(b.release)
	rn := &fakeRunner{}
	cfg := baseTestConfig(h, unreadRecordStore{fake})
	cfg.Runner, cfg.Broker, cfg.ImageBuilder = rn, h.broker, b
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)

	_, _, err := srv.launchRecordRun(context.Background(), "alice@example.com", fake.ws, "build", "build", false)
	if !errors.Is(err, errRunUnreadBeforeBuild) {
		t.Fatalf("launch err = %v, want errRunUnreadBeforeBuild", err)
	}
	if builds := b.calls.Load(); builds != 0 {
		t.Errorf("builds = %d, want none for a run nobody could read", builds)
	}
	if rn.createCalls != 0 {
		t.Errorf("sandboxes created = %d, want none", rn.createCalls)
	}
	if !fake.stateUpdated || fake.stateFrom != types.RunPending || fake.stateTo != types.RunFailed || !fake.clearedActive {
		t.Errorf("abort: updated=%v %q->%q cleared=%v; want the run failed from PENDING and the slot freed",
			fake.stateUpdated, fake.stateFrom, fake.stateTo, fake.clearedActive)
	}
	if len(h.broker.revoked) == 0 || h.broker.revoked[len(h.broker.revoked)-1] != fake.createdRunID {
		t.Errorf("broker.revoked = %v, want the aborted run %s revoked", h.broker.revoked, fake.createdRunID)
	}
}

// failingBaseBuilder fails every base-image wrap, as an unreachable registry or a
// deleted tag does.
type failingBaseBuilder struct{ stoppableBuilder }

func (*failingBaseBuilder) FinalizeBase(context.Context, string, string, io.Writer, bool) (BuiltImage, error) {
	return BuiltImage{}, errors.New("pull denied")
}

// TestCreateRunImage_BaseImageWrapFailureFailsTheRunOnTheWorkspaceDoorsAlike: a
// workspace reached through a mount or repo (no workspace_id) whose chosen base
// image cannot be wrapped ends the run FAILED, as the workspace_id door does,
// instead of launching on the convention image.
func TestCreateRunImage_BaseImageWrapFailureFailsTheRunOnTheWorkspaceDoorsAlike(t *testing.T) {
	srv, st, audit, run, ctx := runBuildFixture(t, newStoppableBuilder())
	srv.cfg.ImageBuilder = &failingBaseBuilder{}
	image, _, failed := srv.resolveCreateRunImage(ctx, createRunRequest{Agent: "claude-code"}, run, []types.Workspace{buildDoorWorkspace()})
	if !failed {
		t.Fatalf("resolveCreateRunImage launched on %q after the chosen base image failed to wrap", image)
	}
	if got := st.state(run.ID); got != types.RunFailed {
		t.Errorf("run state = %s, want FAILED", got)
	}
	rows := 0
	for _, ev := range audit.snapshot() {
		if ev.Action == "run.build" && ev.Outcome == "failure" {
			rows++
		}
	}
	if rows != 1 {
		t.Errorf("run.build failure rows = %d, want exactly one", rows)
	}
}

// TestWorkspaceRunImage_BaseImageWrapFailureIsAnError: a record or verify session's door answers the failure too,
// never another image.
func TestWorkspaceRunImage_BaseImageWrapFailureIsAnError(t *testing.T) {
	srv, _, _, run, ctx := runBuildFixture(t, newStoppableBuilder())
	srv.cfg.ImageBuilder = &failingBaseBuilder{}
	if image, _, err := srv.workspaceRunImage(ctx, run.ID, buildDoorWorkspace()); err == nil {
		t.Errorf("workspaceRunImage answered %q after the chosen base image failed to wrap, want an error", image)
	}
}
