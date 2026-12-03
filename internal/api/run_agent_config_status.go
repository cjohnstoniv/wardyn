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

	// agentConfigEndReads bounds the runs a pass reads once more at their end, counted among those this replica may
	// read, which it finds agentConfigEndPage ended rows at a time; agentConfigReplays bounds the settled rows it
	// records run.agent_config.load for again, each settled more than agentConfigReplayAfter ago.
	agentConfigEndReads    = 2 * cloneProbeWorkers
	agentConfigEndPage     = 256
	agentConfigReplays     = 100
	agentConfigReplayAfter = 2 * time.Minute

	// agentConfigEndedSettle is how long after its run's end a requested row waits for the replica that may read it:
	// past it, any replica settles the row not_reported.
	agentConfigEndedSettle = 30 * time.Minute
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

// keepPreCreateRows stores the run's proxy config (keepFinalRunProxyConfig) and then its agent config request
// (keepAgentConfigRequest) before its sandbox is created. false means the run has been failed.
func (s *Server) keepPreCreateRows(ctx context.Context, run types.AgentRun, pc runner.ProxyConfig, dirs string, stopLease func()) bool {
	return s.keepFinalRunProxyConfig(ctx, run, pc, stopLease) && s.keepAgentConfigRequest(ctx, run, dirs, stopLease)
}

// keepAgentConfigRequest records, before the sandbox is created, the drives dispatch named in agentConfigDirsEnv, so
// the sweep reads what the launcher made of them and the run's load is audited. dirs are container paths; the row
// keeps them as the launcher is handed them, the guest's on a macOS VM. A run that asked for none gets no row. A row
// that cannot be stored fails the run, as an unstored proxy config does: no sandbox starts whose load nothing would
// ever audit.
func (s *Server) keepAgentConfigRequest(ctx context.Context, run types.AgentRun, dirs string, stopLease func()) bool {
	err := s.requestAgentConfigStatus(ctx, run, dirs)
	if err == nil {
		return true
	}
	stopLease()
	s.failAndRevoke(ctx, run.ID, types.RunStarting, "the run's agent config request could not be stored")
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
		run.ID.String(), "failure", mustJSON(map[string]any{"error": auditStep(ctx, auditStepAgentConfigRequest, err, slog.String("run_id", run.ID.String()))})))
	return false
}

// requestAgentConfigStatus writes keepAgentConfigRequest's row; nil when the run asked for none.
func (s *Server) requestAgentConfigStatus(ctx context.Context, run types.AgentRun, dirs string) error {
	st, ok := s.cfg.Store.(store.RunAgentConfigStatusStore)
	if dirs == "" || !ok {
		return nil
	}
	var requested []string
	for d := range strings.SplitSeq(dirs, ",") {
		if run.MachineKind.IsMacOSVM() {
			d = runner.MacGuestPath(d)
		}
		requested = append(requested, d)
	}
	return st.RequestAgentConfigStatus(ctx, run.ID, requested)
}

// decodeAgentConfigState reads the file strictly: one JSON object of exactly the known keys and nothing after it,
// agentconfig.StateVersion, written for the run runID, with one drive for each path the run asked for and no other
// (the installer writes every one, even after a panic), each with a known outcome, a reason only on refused and one
// the installer writes, counts in 0..agentConfigStateMaxCount, and counts that fit the outcome (agentConfigCountsFit).
// Anything else is an error, and the caller counts the file invalid: a report that leaves a drive out is not
// settled, so a later full one still can be, and a run that ends without one is not_reported for every drive.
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
	case len(f.Drives) != len(requested):
		return agentconfig.State{}, errors.New("agent config state: not one drive for each path the run asked for")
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
		if !agentConfigCountsFit(d) {
			return agentconfig.State{}, errors.New("agent config state: counts that do not fit the outcome")
		}
		seen[d.Path] = true
	}
	return f, nil
}

// agentConfigCountsFit is whether d's counts are ones the installer writes with its outcome: loaded counts every
// entry it took and none failed; partial installed or failed one (a failure, or a stop after an install); refused
// installed none, and counts nothing else unless its reason is unreadable (every entry failed, beside any kept or
// skipped); none counts nothing.
func agentConfigCountsFit(d agentconfig.Drive) bool {
	switch d.Outcome {
	case agentconfig.OutcomeLoaded:
		return d.Failed == 0 && d.Installed+d.Kept+d.Skipped > 0
	case agentconfig.OutcomePartial:
		return d.Installed+d.Failed > 0
	case agentconfig.OutcomeRefused: // only a drive none of whose entries could be read counts what it skipped
		return d.Installed == 0 && (d.Reason == agentconfig.ReasonUnreadable || d.Kept+d.Skipped+d.Failed == 0)
	}
	return d.Installed+d.Kept+d.Skipped+d.Failed == 0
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

// sweepAgentConfigStatus is the run watcher's agent config pass. First, on the sweep leader, a settled row whose
// run.agent_config.load was never recorded is recorded again. Then each run that ended with its row still requested
// and that this replica may read (agentConfigReadable) is read once more, up to agentConfigEndReads of them, so a
// short run that wrote its file and ended between two passes is still reported, and the ended rows this replica may
// settle are settled not_reported, with what their latest read found as the reason.
// Last, each running run with a requested row is read for the launcher's state file once its wait
// (agentConfigReadDue) is over. Reads go on sweepCloneStatus's terms: a run with a runner by the replica that holds
// that runner's session, one with none by the sweep leader alone, the least recently checked first, all within one
// cloneSweepBudget.
//
// Who settles a run's requested row once the run has ended:
//
//	run                                                    settled by          reason
//	read at its end by this pass, file decodes             this replica        reported
//	read at its end by this pass, answer not a report      this replica        its latest read
//	no sandbox, so no replica can read it                  any replica         its latest read, else not_read
//	readable only elsewhere, past the cap, or its read     stays requested     -
//	  cut short by the budget or the lease
//	ended more than agentConfigEndedSettle ago             any replica         its latest read, else not_read
//
// Every settle is write-once, and its audit row has an id derived from the run and the settle's stored time,
// written as a replay (store.WithAuditReplay), so a run is audited once whichever replica writes it, however often.
func (s *Server) sweepAgentConfigStatus(ctx context.Context) error {
	st, ok := s.cfg.Store.(store.RunAgentConfigStatusStore)
	if !ok {
		return nil
	}
	lctx, end, leader := s.beginLeaderSweep(ctx)
	if !leader {
		sweephealth.NotOwner(ctx)
	} else {
		defer end()
		if err := s.replayAgentConfigLoads(lctx, st); err != nil {
			return err
		}
	}
	mem := s.agentConfigSweepMemory()
	rctx, cancel := context.WithTimeout(ctx, cloneSweepBudget)
	defer cancel()
	var led context.Context // a run with no runner is read on the leader alone, under its lease
	if leader {
		lrctx, lcancel := context.WithTimeout(lctx, cloneSweepBudget)
		defer lcancel()
		led = lrctx
	}
	var read []uuid.UUID
	if s.cfg.Runner != nil {
		ended, err := s.agentConfigEndReadRuns(ctx, st, leader)
		if err != nil {
			return err
		}
		read = s.readAgentConfigRuns(rctx, led, st, mem, ended)
	}
	settled, err := st.SettleEndedAgentConfigStatus(ctx, read, agentConfigEndedSettle)
	if err != nil {
		return err
	}
	for _, e := range settled {
		s.recordAgentConfigLoad(ctx, st, e.RunID, e.SettledAt, store.AgentConfigStateNotReported, e.Requested, nil, cmp.Or(e.LastRead, agentConfigNotRead))
	}
	if s.cfg.Runner == nil {
		return nil
	}
	runs, err := st.ListAgentConfigStatusRuns(ctx)
	if err != nil {
		return err
	}
	listed := make(map[uuid.UUID]bool, len(runs))
	due := runs[:0:0]
	now := s.cfg.Now()
	for _, r := range runs {
		listed[r.Run.ID] = true
		if !now.Before(agentConfigReadDue(mem.get(r.Run.ID))) {
			due = append(due, r)
		}
	}
	mem.keepOnly(listed)
	s.readAgentConfigRuns(rctx, led, st, mem, due)
	return nil
}

// agentConfigReadable is whether this replica may read run, on sweepCloneStatus's terms: a run with a runner when
// this replica holds that runner's session, one with none when it is the sweep leader.
func (s *Server) agentConfigReadable(run types.AgentRun, leader bool) bool {
	if run.RunnerID == nil {
		return leader
	}
	return s.runnerOnline(*run.RunnerID)
}

// agentConfigEndReadRuns is the ended runs with a requested row that this pass reads once more: the first
// agentConfigEndReads of them, oldest first, that this replica may read. It pages through the ended rows, so rows no
// replica here may read (their runner online elsewhere or nowhere) never crowd out one it may; those settle at
// agentConfigEndedSettle, which also bounds how many there are.
func (s *Server) agentConfigEndReadRuns(ctx context.Context, st store.RunAgentConfigStatusStore, leader bool) ([]store.AgentConfigStatusRun, error) {
	var out []store.AgentConfigStatusRun
	var afterCreated time.Time
	var afterID uuid.UUID
	for len(out) < agentConfigEndReads && ctx.Err() == nil {
		page, err := st.ListEndedAgentConfigStatusRuns(ctx, afterCreated, afterID, agentConfigEndPage)
		if err != nil {
			return nil, err
		}
		for _, r := range page {
			if len(out) < agentConfigEndReads && s.agentConfigReadable(r.Run, leader) {
				out = append(out, r)
			}
		}
		if len(page) < agentConfigEndPage {
			break
		}
		last := page[len(page)-1].Run
		afterCreated, afterID = last.CreatedAt, last.ID
	}
	return out, nil
}

// readAgentConfigRuns reads each of runs this replica may read once, a run with no runner under led (nil when this
// replica is not the sweep leader) and any other under ctx, on sweepCloneStatus's terms. It returns when every read
// has, with the runs whose read finished: a file read, or an answer that the file is missing or that the sandbox
// cannot be reached. Not those this replica may not read, nor those the budget or the lease cut short.
func (s *Server) readAgentConfigRuns(ctx, led context.Context, st store.RunAgentConfigStatusStore, mem *cloneSweepState, runs []store.AgentConfigStatusRun) []uuid.UUID {
	var reads []agentConfigRead
	for _, r := range runs {
		if !s.agentConfigReadable(r.Run, led != nil) {
			continue
		}
		rd := agentConfigRead{ctx: ctx, run: r}
		if r.Run.RunnerID == nil {
			rd.ctx = led
		}
		reads = append(reads, rd)
	}
	slices.SortStableFunc(reads, func(a, b agentConfigRead) int {
		if c := mem.lastChecked(a.run.Run.ID).Compare(mem.lastChecked(b.run.Run.ID)); c != 0 {
			return c
		}
		return a.run.Run.CreatedAt.Compare(b.run.Run.CreatedAt)
	})
	var wg sync.WaitGroup
	slots := make(chan struct{}, cloneProbeWorkers)
	var mu sync.Mutex
	var finished []uuid.UUID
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
			if s.readAgentConfigRun(rd.ctx, st, mem, rd.run) {
				mu.Lock()
				finished = append(finished, rd.run.Run.ID)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return finished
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
// notes what the read found (missing, invalid or unreachable), the reason the run's end settles it with, though an
// unreachable read never replaces a missing or invalid one (NoteAgentConfigRead); a missing or invalid read also
// counts toward the run's wait (agentConfigReadDue), and an unreachable one is read again next tick. It never calls
// TouchRun: a probe must not keep a run alive past an idle wall. It reports whether the read finished: false when ctx
// (the pass's budget or the leader's lease) ended it, which notes nothing, or when a report's settle failed.
func (s *Server) readAgentConfigRun(ctx context.Context, st store.RunAgentConfigStatusStore, mem *cloneSweepState, ar store.AgentConfigStatusRun) bool {
	run := ar.Run
	pctx, cancel := context.WithTimeout(ctx, cloneProbeTimeout)
	raw, probe := s.readAgentConfigState(pctx, run.SandboxRef, agentConfigStateFile(run))
	cancel()
	if probe == cloneProbeUnreachable && ctx.Err() != nil {
		return false
	}
	seen := store.AgentConfigReadUnreachable
	switch probe {
	case cloneProbeRead:
		f, err := decodeAgentConfigState(raw, run.ID, ar.Requested)
		if err == nil {
			return s.settleAgentConfig(ctx, st, mem, run.ID, f.Drives)
		}
		seen = store.AgentConfigReadInvalid
	case cloneProbeMissing:
		seen = store.AgentConfigReadMissing
	}
	if seen != store.AgentConfigReadUnreachable {
		mem.update(run.ID, func(e *cloneSweepRun) { e.attempts++ })
	}
	if err := st.NoteAgentConfigRead(ctx, run.ID, seen); err != nil {
		// Not finished: settled now, the row would carry an older reason, or none.
		slog.WarnContext(ctx, "wardynd: noting a run's agent config read failed", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return false
	}
	return true
}

// agentConfigTeardownRead bounds the read readAgentConfigBeforeTeardown makes.
const agentConfigTeardownRead = 2 * time.Second

// readAgentConfigBeforeTeardown reads a run's state file once more just before finalizeRunEffects stops its sandbox,
// so a run that wrote its file and ended before any pass read it is still reported: the stop clears the run's
// sandbox ref, and the sweep then settles the row with what was read before. Only a row still requested is read,
// within agentConfigTeardownRead (a third of what is left of ctx, if less), so a stuck runner cannot hold the stop.
// What it finds is settled or noted as a pass's read is (readAgentConfigRun). On Kubernetes the read is an exec into
// the agent container, which cannot run once that container has exited, and the home is on no shared volume: there
// the file is read only while the agent runs, and a run that ends before a read settles not_reported, reason
// unreachable (or what an earlier read found).
func (s *Server) readAgentConfigBeforeTeardown(ctx context.Context, runID uuid.UUID, ref string) {
	st, ok := s.cfg.Store.(store.RunAgentConfigStatusStore)
	if !ok || s.cfg.Runner == nil {
		return
	}
	bound := agentConfigTeardownRead
	if dl, ok := ctx.Deadline(); ok {
		bound = min(bound, time.Until(dl)/3)
	}
	if bound <= 0 {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	row, err := st.GetAgentConfigStatus(rctx, runID)
	if err != nil || row.State != store.AgentConfigStateRequested {
		return
	}
	run, err := s.cfg.Store.GetRun(rctx, runID)
	if err != nil {
		return
	}
	run.SandboxRef = ref
	s.readAgentConfigRun(rctx, st, s.agentConfigSweepMemory(), store.AgentConfigStatusRun{Run: run, Requested: row.Requested})
}

// settleAgentConfig writes the run's reported outcome and audits it when this call was the one that wrote it, and
// reports whether the store took the settle. A store failure is logged; the next tick reads again.
func (s *Server) settleAgentConfig(ctx context.Context, st store.RunAgentConfigStatusStore, mem *cloneSweepState, runID uuid.UUID, drives []agentconfig.Drive) bool {
	if drives == nil {
		drives = []agentconfig.Drive{}
	}
	raw, err := json.Marshal(drives)
	if err != nil {
		return false
	}
	requested, at, ok, err := st.SettleAgentConfigStatus(ctx, runID, store.AgentConfigStateReported, raw)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: storing a run's agent config status failed", slog.String("run_id", runID.String()), slog.Any("err", err))
		return false
	}
	mem.drop(runID)
	if ok {
		s.recordAgentConfigLoad(ctx, st, runID, at, store.AgentConfigStateReported, requested, drives, "")
	}
	return true
}

// recordAgentConfigLoad writes the settled row's run.agent_config.load, at the settle's stored time at, and marks the
// row audited once the row is durably accepted. A row left unmarked is recorded again by replayAgentConfigLoads.
func (s *Server) recordAgentConfigLoad(ctx context.Context, st store.RunAgentConfigStatusStore, runID uuid.UUID, at time.Time, state string, requested []string, drives []agentconfig.Drive, reason string) {
	if !s.auditAgentConfigLoad(ctx, runID, at, state, requested, drives, reason) {
		return
	}
	if err := st.MarkAgentConfigAudited(ctx, runID); err != nil {
		slog.WarnContext(ctx, "wardynd: marking a run's agent config load audited failed", slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}

// replayAgentConfigLoads records run.agent_config.load again, called on the sweep leader alone, for each settled row
// that was never marked audited: an audit write that failed, or a process that stopped between the settle and its
// audit. The event's id is the run's and its time the settle's stored time, and every write is a replay, so a row
// written twice (the audit landed, its mark did not) is refused the second time and stays one event.
func (s *Server) replayAgentConfigLoads(ctx context.Context, st store.RunAgentConfigStatusStore) error {
	rows, err := st.ListUnauditedAgentConfigStatus(ctx, agentConfigReplayAfter, agentConfigReplays)
	if err != nil {
		return err
	}
	for _, r := range rows {
		var drives []agentconfig.Drive
		reason := ""
		if r.State == store.AgentConfigStateReported {
			if json.Unmarshal(r.Drives, &drives) != nil {
				drives = nil
			}
		} else {
			reason = cmp.Or(r.LastRead, agentConfigNotRead)
		}
		s.recordAgentConfigLoad(ctx, st, r.RunID, r.SettledAt, r.State, r.Requested, drives, reason)
	}
	return nil
}

// agentConfigNotRead is a not_reported row's reason when its run ended before any read.
const agentConfigNotRead = "not_read"

// auditAgentConfigLoad writes run.agent_config.load: the paths asked for and each drive's outcome and counts, as the
// sandbox reported them, or the reason a not_reported row has none, and says whether the row was durably accepted. It
// is success when the launcher reported every asked-for drive loaded or holding none, else failure; the target is the
// run, never a person. The event's id and time are fixed (the run's, and at, the settle's stored time) and it is
// written as a replay (store.WithAuditReplay, run_output_repair_audit.go's idiom), so a second write of it is refused.
func (s *Server) auditAgentConfigLoad(ctx context.Context, runID uuid.UUID, at time.Time, state string, requested []string, drives []agentconfig.Drive, reason string) bool {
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
	ev := s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.agent_config.load", runID.String(), outcome, mustJSON(data))
	ev.ID, ev.Time = agentConfigLoadEventID(runID), at.UTC()
	return s.recordAuditDurably(store.WithAuditReplay(ctx), ev)
}

// agentConfigLoadEventID is the id of runID's run.agent_config.load: one per run, so a row recorded again is the same
// event.
func agentConfigLoadEventID(runID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(runID, []byte("run.agent_config.load"))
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
			e.State = store.AgentConfigStateNotReported // a drive the stored report lacks is not_reported, never pending
			if i := slices.IndexFunc(drives, func(d agentconfig.Drive) bool { return d.Path == path }); i >= 0 {
				d := drives[i]
				e = client.RunAgentConfigLoad{Path: path, State: d.Outcome, Reason: d.Reason, Installed: d.Installed, Kept: d.Kept, Skipped: d.Skipped, Failed: d.Failed}
			}
		}
		out = append(out, e)
	}
	return out
}
