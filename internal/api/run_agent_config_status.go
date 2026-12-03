// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/agentconfig"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// What a run's launcher installed from the drives it asked agent config of (run_agent_config.go): dispatch records
// the paths asked for, the launcher writes agentconfig.State to ~/.wardyn/agent-config.json, and the run watcher
// reads that file over the exec channel, as the clone status sweep reads clones.json (run_clone_status.go), and
// writes run.agent_config.load once. The file is written by the agent's own user in its home, so the sandbox can
// write anything there: it is decoded strictly and read as the sandbox's report, never as proof.
//
// A run whose file never decodes is settled not_reported only at its end, never on a timer: the installer runs after
// the run's clones, so a slow image pull and a long clone can hold it past any grace, and the file has no
// in-progress marker to tell a launcher still working from one that never will. Meanwhile each missing or invalid
// read doubles the wait before the next, up to agentConfigReadMaxWait. The file names the run it was written for,
// so one an earlier run left in a home this run reuses is invalid. The path read is fixed at the agent home
// (/home/agent, /Users/agent on a macOS VM): an image whose home is elsewhere ends missing.
const (
	agentConfigStatePath     = "/home/agent/.wardyn/" + agentconfig.StateFile
	agentConfigStateMaxBytes = 16 << 10
	agentConfigStateMaxPath  = 512
	agentConfigStateMaxCount = 8192 // the installer's own bound on a drive's entries

	// agentConfigReadWait is the wait after a run's first missing or invalid read; each more doubles it, up to
	// agentConfigReadMaxWait.
	agentConfigReadWait    = time.Minute
	agentConfigReadMaxWait = 8 * time.Minute
)

// agentConfigReasons is every refusal reason the installer writes.
var agentConfigReasons = []string{agentconfig.ReasonPath, agentconfig.ReasonLink, agentconfig.ReasonLimit,
	agentconfig.ReasonDeadline, agentconfig.ReasonChanged, agentconfig.ReasonUnreadable, agentconfig.ReasonStage}

// agentConfigStateFile is where the run's launcher writes its state: the guest's home on a macOS VM. A VM's exec
// runs its argv as given (the guest agent moves no path), so the guest's own path is named here.
func agentConfigStateFile(run types.AgentRun) string {
	if run.MachineKind.IsMacOSVM() {
		return runner.MacGuestPath(agentConfigStatePath)
	}
	return agentConfigStatePath
}

// requestAgentConfigStatus records the drives dispatch named in agentConfigDirsEnv, so the sweep reads what the
// launcher made of them. dirs are container paths; the row keeps them as the launcher is handed them, the guest's on
// a macOS VM. A run that asked for none gets no row; a store failure is logged and never fails dispatch.
func (s *Server) requestAgentConfigStatus(ctx context.Context, run types.AgentRun, dirs string) {
	st, ok := s.cfg.Store.(store.RunAgentConfigStatusStore)
	if dirs == "" || !ok {
		return
	}
	var requested []string
	for d := range strings.SplitSeq(dirs, ",") {
		if run.MachineKind.IsMacOSVM() {
			d = runner.MacGuestPath(d)
		}
		requested = append(requested, d)
	}
	if err := st.RequestAgentConfigStatus(ctx, run.ID, requested); err != nil {
		slog.WarnContext(ctx, "wardynd: recording a run's agent config request failed", slog.String("run_id", run.ID.String()), slog.Any("err", err))
	}
}

// decodeAgentConfigState reads the file strictly: one JSON object of exactly the known keys and nothing after it,
// agentconfig.StateVersion, written for the run runID, at most maxRunDrives drives, each a path the run asked for (once), a known outcome, a reason only on
// refused and one the installer writes, and counts in 0..agentConfigStateMaxCount. Anything else is an error, and
// the caller counts the file unreadable.
func decodeAgentConfigState(raw []byte, runID uuid.UUID, requested []string) (agentconfig.State, error) {
	var f agentconfig.State
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return agentconfig.State{}, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return agentconfig.State{}, errors.New("agent config state: trailing data")
	}
	switch {
	case f.V != agentconfig.StateVersion:
		return agentconfig.State{}, errors.New("agent config state: unknown version")
	case f.Run != runID.String():
		return agentconfig.State{}, errors.New("agent config state: written for another run")
	case len(f.Drives) > maxRunDrives:
		return agentconfig.State{}, errors.New("agent config state: too many drives")
	}
	seen := map[string]bool{}
	for _, d := range f.Drives {
		switch {
		case len(d.Path) > agentConfigStateMaxPath || !slices.Contains(requested, d.Path) || seen[d.Path]:
			return agentconfig.State{}, errors.New("agent config state: a path the run did not ask for, or repeated")
		case !slices.Contains([]string{agentconfig.OutcomeLoaded, agentconfig.OutcomePartial, agentconfig.OutcomeRefused, agentconfig.OutcomeNone}, d.Outcome):
			return agentconfig.State{}, errors.New("agent config state: unknown outcome")
		case (d.Outcome == agentconfig.OutcomeRefused) != (d.Reason != "") || d.Reason != "" && !slices.Contains(agentConfigReasons, d.Reason):
			return agentconfig.State{}, errors.New("agent config state: a reason that does not fit the outcome")
		}
		for _, n := range []int{d.Installed, d.Kept, d.Skipped, d.Failed} {
			if n < 0 || n > agentConfigStateMaxCount {
				return agentconfig.State{}, errors.New("agent config state: a count out of range")
			}
		}
		seen[d.Path] = true
	}
	return f, nil
}

// readAgentConfigState runs `cat path` once on readCloneState's pattern (exec, drain, close), bounded by ctx and
// agentConfigStateMaxBytes, and returns the bytes with cloneProbeRead. It decodes nothing.
func (s *Server) readAgentConfigState(ctx context.Context, ref, path string) ([]byte, cloneProbe) {
	sess, err := s.cfg.Runner.ExecStream(ctx, ref, runner.ExecSpec{Argv: []string{"cat", path}, NoStdin: true})
	if sess != nil && sess.Close != nil {
		defer func() { _ = sess.Close() }() // tears down only this exec, never the sandbox
	}
	if err != nil || sess == nil || sess.Stdout == nil {
		return nil, cloneProbeUnreachable
	}
	if sess.Stderr != nil {
		go func() { _, _ = io.Copy(io.Discard, sess.Stderr) }()
	}
	type answer struct {
		raw  []byte
		code int
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		raw, rerr := io.ReadAll(io.LimitReader(sess.Stdout, agentConfigStateMaxBytes+1))
		if rerr != nil || len(raw) > agentConfigStateMaxBytes || sess.Wait == nil {
			done <- answer{raw: raw, err: rerr}
			return
		}
		code, werr := sess.Wait()
		done <- answer{raw, code, werr}
	}()
	select {
	case a := <-done:
		switch {
		case a.err != nil || len(a.raw) > agentConfigStateMaxBytes:
			return nil, cloneProbeUnreachable
		case a.code != 0: // cat found no file (or could not read it)
			return nil, cloneProbeMissing
		}
		return a.raw, cloneProbeRead
	case <-ctx.Done():
		return nil, cloneProbeUnreachable
	}
}

// agentConfigSweepStates holds each server's per-run memory between passes (cloneSweepState's shape), so the sweep
// adds nothing to the Server struct.
var agentConfigSweepStates sync.Map // *Server -> *cloneSweepState

func (s *Server) agentConfigSweepMemory() *cloneSweepState {
	v, _ := agentConfigSweepStates.LoadOrStore(s, &cloneSweepState{runs: map[uuid.UUID]*cloneSweepRun{}})
	return v.(*cloneSweepState)
}

// agentConfigRead is one run a pass reads, with the context it is read under.
type agentConfigRead struct {
	ctx context.Context
	run store.AgentConfigStatusRun
}

// sweepAgentConfigStatus is the run watcher's agent config pass. First, a requested row whose run ended is settled
// not_reported, with what its latest read found as the reason. Then each running run with a requested row is read
// for the launcher's state file once its wait (agentConfigReadDue) is over, on sweepCloneStatus's terms: a run with a runner by the replica that holds that
// runner's session, one with none by the sweep leader alone, the least recently checked first, within
// cloneSweepBudget. Every settle is write-once, so a run is audited once whichever replica settles it.
func (s *Server) sweepAgentConfigStatus(ctx context.Context) error {
	st, ok := s.cfg.Store.(store.RunAgentConfigStatusStore)
	if !ok {
		return nil
	}
	ended, err := st.SettleEndedAgentConfigStatus(ctx)
	if err != nil {
		return err
	}
	for _, e := range ended {
		s.auditAgentConfigLoad(ctx, e.RunID, store.AgentConfigStateNotReported, e.Requested, nil, cmp.Or(e.LastRead, agentConfigNotRead))
	}
	if s.cfg.Runner == nil {
		return nil
	}
	runs, err := st.ListAgentConfigStatusRuns(ctx)
	if err != nil {
		return err
	}
	mem := s.agentConfigSweepMemory()
	listed := make(map[uuid.UUID]bool, len(runs))
	for _, r := range runs {
		listed[r.Run.ID] = true
	}
	mem.keepOnly(listed)
	ctx, cancel := context.WithTimeout(ctx, cloneSweepBudget)
	defer cancel()
	var reads, led []agentConfigRead
	now := s.cfg.Now()
	for _, r := range runs {
		switch {
		case now.Before(agentConfigReadDue(mem.get(r.Run.ID))):
		case r.Run.RunnerID == nil:
			led = append(led, agentConfigRead{ctx: ctx, run: r})
		case s.runnerOnline(*r.Run.RunnerID):
			reads = append(reads, agentConfigRead{ctx: ctx, run: r})
		}
	}
	if len(led) > 0 {
		if lctx, end, ok := s.beginLeaderSweep(ctx); ok {
			defer end()
			for _, rd := range led {
				rd.ctx = lctx
				reads = append(reads, rd)
			}
		} else {
			sweephealth.NotOwner(ctx)
		}
	}
	slices.SortStableFunc(reads, func(a, b agentConfigRead) int {
		if c := mem.lastChecked(a.run.Run.ID).Compare(mem.lastChecked(b.run.Run.ID)); c != 0 {
			return c
		}
		return a.run.Run.CreatedAt.Compare(b.run.Run.CreatedAt)
	})
	var wg sync.WaitGroup
	slots := make(chan struct{}, cloneProbeWorkers)
	defer wg.Wait()
	for _, rd := range reads {
		select {
		case slots <- struct{}{}:
		case <-rd.ctx.Done():
			continue
		}
		if rd.ctx.Err() != nil {
			<-slots
			continue
		}
		mem.pick(rd.run.Run.ID, s.cfg.Now())
		wg.Go(func() {
			defer func() { <-slots }()
			defer func() {
				if r := recover(); r != nil {
					slog.ErrorContext(rd.ctx, "wardynd: PANIC in agent config status read (contained)",
						slog.String("run_id", rd.run.Run.ID.String()), slog.Any("panic", r))
				}
			}()
			s.readAgentConfigRun(rd.ctx, st, mem, rd.run)
		})
	}
	return nil
}

// agentConfigReadDue is when a run is next read: at once after no missing or invalid read, then agentConfigReadWait
// after the last pick, doubling with each more, up to agentConfigReadMaxWait.
func agentConfigReadDue(e cloneSweepRun) time.Time {
	if e.attempts == 0 {
		return time.Time{}
	}
	wait := agentConfigReadMaxWait
	if e.attempts < 4 {
		wait = min(agentConfigReadWait<<(e.attempts-1), agentConfigReadMaxWait)
	}
	return e.checked.Add(wait)
}

// readAgentConfigRun reads one run's state file and settles its row reported when the file decodes. Short of that it
// notes what the read found (missing, invalid or unreachable), the reason the run's end settles it with; a missing or
// invalid read also counts toward the run's wait (agentConfigReadDue), and an unreachable one is read again next
// tick. It never calls TouchRun: a probe must not keep a run alive past an idle wall.
func (s *Server) readAgentConfigRun(ctx context.Context, st store.RunAgentConfigStatusStore, mem *cloneSweepState, ar store.AgentConfigStatusRun) {
	run := ar.Run
	pctx, cancel := context.WithTimeout(ctx, cloneProbeTimeout)
	raw, probe := s.readAgentConfigState(pctx, run.SandboxRef, agentConfigStateFile(run))
	cancel()
	seen := store.AgentConfigReadUnreachable
	switch probe {
	case cloneProbeRead:
		f, err := decodeAgentConfigState(raw, run.ID, ar.Requested)
		if err == nil {
			s.settleAgentConfig(ctx, st, mem, run.ID, f.Drives)
			return
		}
		seen = store.AgentConfigReadInvalid
	case cloneProbeMissing:
		seen = store.AgentConfigReadMissing
	}
	if seen != store.AgentConfigReadUnreachable {
		mem.update(run.ID, func(e *cloneSweepRun) { e.attempts++ })
	}
	if err := st.NoteAgentConfigRead(ctx, run.ID, seen); err != nil {
		slog.WarnContext(ctx, "wardynd: noting a run's agent config read failed", slog.String("run_id", run.ID.String()), slog.Any("err", err))
	}
}

// settleAgentConfig writes the run's reported outcome and audits it when this call was the one that wrote it. A store
// failure is logged; the next tick reads again.
func (s *Server) settleAgentConfig(ctx context.Context, st store.RunAgentConfigStatusStore, mem *cloneSweepState, runID uuid.UUID, drives []agentconfig.Drive) {
	if drives == nil {
		drives = []agentconfig.Drive{}
	}
	raw, err := json.Marshal(drives)
	if err != nil {
		return
	}
	requested, ok, err := st.SettleAgentConfigStatus(ctx, runID, store.AgentConfigStateReported, raw)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: storing a run's agent config status failed", slog.String("run_id", runID.String()), slog.Any("err", err))
		return
	}
	mem.drop(runID)
	if ok {
		s.auditAgentConfigLoad(ctx, runID, store.AgentConfigStateReported, requested, drives, "")
	}
}

// agentConfigNotRead is a not_reported row's reason when its run ended before any read.
const agentConfigNotRead = "not_read"

// auditAgentConfigLoad writes run.agent_config.load: the paths asked for and each drive's outcome and counts, as the
// sandbox reported them, or the reason a not_reported row has none. It is success when the launcher reported every
// asked-for drive loaded or holding none, else failure; the target is the run, never a person.
func (s *Server) auditAgentConfigLoad(ctx context.Context, runID uuid.UUID, state string, requested []string, drives []agentconfig.Drive, reason string) {
	if requested == nil {
		requested = []string{}
	}
	if drives == nil {
		drives = []agentconfig.Drive{}
	}
	outcome := "failure"
	if state == store.AgentConfigStateReported && len(drives) == len(requested) &&
		!slices.ContainsFunc(drives, func(d agentconfig.Drive) bool {
			return d.Outcome != agentconfig.OutcomeLoaded && d.Outcome != agentconfig.OutcomeNone
		}) {
		outcome = "success"
	}
	data := map[string]any{"state": state, "requested": requested, "drives": drives}
	if reason != "" {
		data["reason"] = reason
	}
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.agent_config.load", runID.String(), outcome, mustJSON(data)))
}

// agentConfigPending is a drive's state on GET /runs/{id} while its run's file has not been read.
const agentConfigPending = "pending"

// runAgentConfigLoad is GET /runs/{id}'s agent_config_load: one entry per drive the run asked agent config of, in
// its drive order, keyed by the path its attachment's target shows. Nil for a run that asked for none, or when the
// row cannot be read: the field is a hint, and a store failure is logged rather than failing the run read.
func (s *Server) runAgentConfigLoad(ctx context.Context, runID uuid.UUID) []client.RunAgentConfigLoad {
	st, ok := s.cfg.Store.(store.RunAgentConfigStatusStore)
	if !ok {
		return nil
	}
	row, err := st.GetAgentConfigStatus(ctx, runID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.WarnContext(ctx, "wardynd: reading a run's agent config status failed", slog.String("run_id", runID.String()), slog.Any("err", err))
		}
		return nil
	}
	var drives []agentconfig.Drive
	if row.State == store.AgentConfigStateReported && json.Unmarshal(row.Drives, &drives) != nil {
		drives = nil
	}
	out := make([]client.RunAgentConfigLoad, 0, len(row.Requested))
	for _, path := range row.Requested {
		e := client.RunAgentConfigLoad{Path: path, State: agentConfigPending}
		switch row.State {
		case store.AgentConfigStateNotReported:
			e.State, e.Reason = store.AgentConfigStateNotReported, cmp.Or(row.LastRead, agentConfigNotRead)
		case store.AgentConfigStateReported:
			e.State = store.AgentConfigStateNotReported // the report left this drive out
			if i := slices.IndexFunc(drives, func(d agentconfig.Drive) bool { return d.Path == path }); i >= 0 {
				d := drives[i]
				e = client.RunAgentConfigLoad{Path: path, State: d.Outcome, Reason: d.Reason, Installed: d.Installed, Kept: d.Kept, Skipped: d.Skipped, Failed: d.Failed}
			}
		}
		out = append(out, e)
	}
	return out
}
