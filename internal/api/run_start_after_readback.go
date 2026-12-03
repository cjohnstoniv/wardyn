// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Start after readback (WARDYN_START_AFTER_READBACK=on, Config.StartAfterReadback). Off, the default, a
// dispatch goes RUNNING once its driver answers, and its proxy's report may land up to proxyReportGrace
// later (run_proxy_readback.go). On, a dispatch holds its run STARTING until that start is enforced. The
// agent's task exec, an attach and every other exec need RUNNING, so none of them runs before the
// readback, on any substrate: the hold is the control plane's, between the create and the first exec.
// It holds a run's first start only. A revive, a restart with current limits or a live egress edit keeps
// the readback's 60 s window: its proxy is replaced under the revive's run lock, whose bound
// (reviveClaimedTimeout) is shorter than the readback's deadline, and its claim reopens attach and exec.
// A start that is not enforced (a store with no readback, a legacy runner or proxy image, a failed,
// superseded or abandoned start, or no report by the wait's end) fails the run with its sandbox stopped.
// What still runs at create is the sandbox's own idle main process (runner.AgentIdleScript, or agent-run
// --idle's workspace prep for an interactive run). An interactive run's boot seed starts the agent from
// that process, so with the hold on an interactive container run's task is held in the sandbox until the
// release after the readback (run_held_seed.go), and an interactive VM run with a task is refused. A run with
// extra containers is held the same way where the placement can hold its agent pod (Capabilities.GatedStart): an
// extra's command or its image's entrypoint starts with the pod, with the work folder and the run's drives
// mounted. Where it cannot, the run is refused at create (containersPlacementRefusal) and again here before any
// create.

// startReadbackPoll is how often a held dispatch reads its start, and startReadbackWait bounds the hold
// past the start's own deadline. Variables so a test can shorten them.
var (
	startReadbackPoll = 500 * time.Millisecond
	startReadbackWait = proxyReportGrace + 15*time.Second
)

// envInteractiveSeed is the sandbox variable an interactive run's boot seed rides (applyDispatchModeEnv).
const envInteractiveSeed = "WARDYN_INTERACTIVE_SEED"

// startAfterReadbackSeedHint fails an interactive VM run whose task would start its agent as the machine boots.
const startAfterReadbackSeedHint = "This deployment starts an agent only after the run's proxy confirms its policy (WARDYN_START_AFTER_READBACK=on), and an interactive VM run's task starts its agent as the machine boots, before that. Start the interactive run without a task, or ask an admin to turn the setting off"

// startAfterReadbackExtrasHint fails a run with extra containers that reaches dispatch while the hold is on and
// whose sandbox cannot hold them until the readback: one created before the setting was turned on, or queued since.
const startAfterReadbackExtrasHint = "This deployment starts an agent only after the run's proxy confirms its policy (WARDYN_START_AFTER_READBACK=on), and this run's sandbox cannot hold its extra containers until then " +
	"(it needs the agent pod held, a Kubernetes 1.30 or later cluster with pods: patch for wardynd, and a runner from this release or later). Start the run without extra containers, or ask an admin to turn the setting off"

// startAfterReadbackExtrasRecheck follows startAfterReadbackExtrasHint only on Kubernetes, whose answer a grant can change.
const startAfterReadbackExtrasRecheck = "; on Kubernetes, Wardyn checks again every 30 seconds, so no restart is needed after a grant"

// startAfterReadbackExtrasHintFor is startAfterReadbackExtrasHint, with the Kubernetes clause on that driver only.
func startAfterReadbackExtrasHintFor(driver string) string {
	if driver == "k8s" {
		return startAfterReadbackExtrasHint + startAfterReadbackExtrasRecheck
	}
	return startAfterReadbackExtrasHint
}

// startAfterReadbackRefused runs before any create while the hold is on. A run with extra containers its sandbox cannot hold is failed:
// its sandbox cannot hold their commands until the readback. A container run's boot seed is moved to envHeldSeed, which a
// current agent image holds until releaseHeldSeed (run_held_seed.go). spec.Env is the map dispatchRun's own spec
// holds, so the move is seen there too. A VM run whose sandbox would start its agent at boot is failed: true is a
// run already failed, and done is called first, as on every create failure.
func (s *Server) startAfterReadbackRefused(ctx context.Context, run types.AgentRun, spec runner.SandboxSpec, done func()) bool {
	if !s.cfg.StartAfterReadback {
		return false
	}
	if len(spec.Containers) > 0 {
		if ready, driver := s.gatedStartReady(ctx, run, spec); !ready {
			s.refuseBeforeReadback(ctx, run, done, startAfterReadbackExtrasHintFor(driver), "extra_containers_before_readback")
			return true
		}
	}
	if spec.Env[envInteractiveSeed] == "" {
		return false
	}
	if !run.MachineKind.IsVM() {
		spec.Env[envHeldSeed] = spec.Env[envInteractiveSeed]
		delete(spec.Env, envInteractiveSeed)
		return false
	}
	s.refuseBeforeReadback(ctx, run, done, startAfterReadbackSeedHint, "boot_seed_before_readback")
	return true
}

// gatedStartReady reports whether run's sandbox will hold its agent pod until the readback: the spec asks
// for the hold, and the run's placement can keep it (extras and a gated start alike). driver is the placement's
// driver from the same read, "" when it could not be read.
func (s *Server) gatedStartReady(ctx context.Context, run types.AgentRun, spec runner.SandboxSpec) (ready bool, driver string) {
	if !spec.GateAgent {
		return false, ""
	}
	caps, err := s.runCapabilities(ctx, run)
	if err != nil {
		return false, ""
	}
	return caps.ExtraContainers && caps.GatedStart, caps.Driver
}

// refuseBeforeReadback fails a run that would start something before its readback, with no sandbox created.
func (s *Server) refuseBeforeReadback(ctx context.Context, run types.AgentRun, done func(), hint, why string) {
	done()
	s.failAndRevoke(ctx, run.ID, types.RunStarting, hint)
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
		run.ID.String(), "failure", mustJSON(map[string]any{"reason": "policy_unconfirmed", "readback": why})))
	s.unoweAgentCast(ctx, run) // no sandbox was created, so it owes no recording
}

// awaitStartReadback holds a dispatch, after its driver's answer and before its run goes RUNNING, until
// the start is enforced. true at once when the hold is off, and for a run killed or ended while held, whose
// conditional RUNNING write in dispatchRun then loses and stops its sandbox. false is a run that must not
// start: one this wait failed with its sandbox stopped, or a failed start, which its report's handler, the deadline
// watchdog or the reconcile sweep contains (stopUnconfirmedProxyAt fails a STARTING run).
func (s *Server) awaitStartReadback(ctx context.Context, run types.AgentRun, ref string, start proxyStartRec) bool {
	if !s.cfg.StartAfterReadback {
		return true
	}
	st, ok := s.cfg.Store.(store.RunProxyStarts)
	if !ok || !start.active || start.mode != store.ProxyStartExpected {
		s.abortUnconfirmedSandbox(ctx, run.ID, ref, proxyStartRec{}, "start_unconfirmable", nil)
		return false
	}
	wctx, cancel := context.WithTimeout(ctx, startReadbackWait)
	defer cancel()
	why := "readback_wait_timeout"
	for wctx.Err() == nil {
		p, found, err := st.ActiveProxyStart(wctx, run.ID)
		switch {
		case err != nil: // read again until the wait runs out
		case !found || p.Generation != start.gen:
			why = "start_superseded"
			cancel()
			continue
		case p.State == types.ProxyStartEnforced:
			return true
		case p.State == types.ProxyStartFailed:
			return false
		case p.State == types.ProxyStartPending:
			if s.runLeftStarting(wctx, run.ID) {
				// Killed or ended while held: the hold ends at once, and dispatch's conditional RUNNING write
				// then loses and stops the sandbox, as it does for a kill during the create.
				return true
			}
			s.expireProxyStart(ctx, run.ID, start.gen) // a no-op before the deadline
		default: // unconfirmed, superseded or abandoned: never enforced
			why = "start_" + string(p.State)
			cancel()
			continue
		}
		select {
		case <-wctx.Done():
		case <-time.After(startReadbackPoll):
		}
	}
	s.abortUnconfirmedSandbox(ctx, run.ID, ref, proxyStartRec{}, why, nil)
	return false
}

// runLeftStarting reports whether the run is gone or no longer STARTING. A read that errors otherwise is
// not evidence, and the hold goes on.
func (s *Server) runLeftStarting(ctx context.Context, id uuid.UUID) bool {
	cur, err := s.cfg.Store.GetRun(ctx, id)
	return errors.Is(err, store.ErrNotFound) || (err == nil && cur.State != types.RunStarting)
}
