// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/agentconfig"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var _ store.RunAgentConfigStatusStore = (*agentConfigStatusStore)(nil)

// agentConfigStatusStore is the agent-config-status surface over maps, with Postgres's write-once settle. The
// embedded Store is nil on purpose: a pass that called any other store method would panic and fail its test.
type agentConfigStatusStore struct {
	store.Store
	mu    sync.Mutex
	runs  map[uuid.UUID]types.AgentRun
	ended map[uuid.UUID]bool
	rows  map[uuid.UUID]*agentConfigRow
}

type agentConfigRow struct {
	state     string
	requested []string
	drives    json.RawMessage
	lastRead  string
}

func (s *agentConfigStatusStore) RequestAgentConfigStatus(_ context.Context, id uuid.UUID, requested []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rows[id]; !ok {
		s.rows[id] = &agentConfigRow{state: store.AgentConfigStateRequested, requested: requested}
	}
	return nil
}

func (s *agentConfigStatusStore) ListAgentConfigStatusRuns(context.Context) ([]store.AgentConfigStatusRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.AgentConfigStatusRun
	for id, r := range s.runs {
		if row, ok := s.rows[id]; ok && row.state == store.AgentConfigStateRequested && !s.ended[id] {
			out = append(out, store.AgentConfigStatusRun{Run: r, Requested: row.requested})
		}
	}
	slices.SortFunc(out, func(a, b store.AgentConfigStatusRun) int { return a.Run.CreatedAt.Compare(b.Run.CreatedAt) })
	return out, nil
}

func (s *agentConfigStatusStore) NoteAgentConfigRead(_ context.Context, id uuid.UUID, lastRead string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if row, ok := s.rows[id]; ok && row.state == store.AgentConfigStateRequested {
		row.lastRead = lastRead
	}
	return nil
}

func (s *agentConfigStatusStore) SettleAgentConfigStatus(_ context.Context, id uuid.UUID, state string, drives json.RawMessage) ([]string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[id]
	if !ok || row.state != store.AgentConfigStateRequested {
		return nil, false, nil
	}
	row.state, row.drives = state, drives
	return row.requested, true, nil
}

func (s *agentConfigStatusStore) SettleEndedAgentConfigStatus(context.Context) ([]store.EndedAgentConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.EndedAgentConfig
	for id, row := range s.rows {
		if s.ended[id] && row.state == store.AgentConfigStateRequested {
			row.state, row.drives = store.AgentConfigStateNotReported, json.RawMessage(`[]`)
			out = append(out, store.EndedAgentConfig{RunID: id, Requested: row.requested, LastRead: row.lastRead})
		}
	}
	return out, nil
}

func (s *agentConfigStatusStore) state(id uuid.UUID) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if row, ok := s.rows[id]; ok {
		return row.state
	}
	return ""
}

type agentConfigFixture struct {
	srv *Server
	h   *harness
	st  *agentConfigStatusStore
	rn  *serviceStateRunner
	now time.Time
}

func newAgentConfigFixture(t *testing.T, answer func(ref string) (*runner.ExecSession, error)) *agentConfigFixture {
	t.Helper()
	f := &agentConfigFixture{now: time.Now().UTC().Truncate(time.Second)}
	f.st = &agentConfigStatusStore{runs: map[uuid.UUID]types.AgentRun{}, ended: map[uuid.UUID]bool{}, rows: map[uuid.UUID]*agentConfigRow{}}
	f.rn = &serviceStateRunner{fakeRunner: &fakeRunner{}, answer: answer}
	f.h = newHarness(t)
	cfg := baseTestConfig(f.h, f.st)
	cfg.Runner = f.rn
	cfg.Now = func() time.Time { return f.now }
	f.srv = New(cfg)
	return f
}

// addRun adds a RUNNING run admitted age ago in sandbox ref, whose dispatch asked for dirs (container paths).
func (f *agentConfigFixture) addRun(t *testing.T, ref string, age time.Duration, kind types.MachineKind, dirs string) types.AgentRun {
	t.Helper()
	run := types.AgentRun{ID: uuid.New(), State: types.RunRunning, SandboxRef: ref, CreatedAt: f.now.Add(-age), MachineKind: kind}
	f.st.runs[run.ID] = run
	f.srv.requestAgentConfigStatus(context.Background(), run, dirs)
	return run
}

func (f *agentConfigFixture) sweep(t *testing.T) {
	t.Helper()
	if err := f.srv.sweepAgentConfigStatus(context.Background()); err != nil {
		t.Fatalf("sweepAgentConfigStatus: %v", err)
	}
}

// loads is the run's run.agent_config.load rows.
func (f *agentConfigFixture) loads(id uuid.UUID) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range f.h.audit.snapshot() {
		if ev.Action == "run.agent_config.load" && ev.RunID != nil && *ev.RunID == id {
			out = append(out, ev)
		}
	}
	return out
}

type agentConfigLoadData struct {
	State     string              `json:"state"`
	Reason    string              `json:"reason"`
	Requested []string            `json:"requested"`
	Drives    []agentconfig.Drive `json:"drives"`
}

func (f *agentConfigFixture) onlyLoad(t *testing.T, id uuid.UUID) (types.AuditEvent, agentConfigLoadData) {
	t.Helper()
	rows := f.loads(id)
	if len(rows) != 1 {
		t.Fatalf("run.agent_config.load rows: %d, want 1", len(rows))
	}
	var d agentConfigLoadData
	if err := json.Unmarshal(rows[0].Data, &d); err != nil {
		t.Fatalf("data %s: %v", rows[0].Data, err)
	}
	if rows[0].Target != id.String() || rows[0].ActorType != types.ActorSystem {
		t.Errorf("target %q actor %q, want the run id and system", rows[0].Target, rows[0].ActorType)
	}
	return rows[0], d
}

func agentConfigFileText(drives ...string) string {
	return fmt.Sprintf(`{"v":1,"drives":[%s]}`+"\n", strings.Join(drives, ","))
}

func agentConfigDriveText(path, outcome, reason string, installed int) string {
	r := ""
	if reason != "" {
		r = fmt.Sprintf(`"reason":%q,`, reason)
	}
	return fmt.Sprintf(`{"path":%q,"outcome":%q,%s"installed":%d,"kept":0,"skipped":1,"failed":0}`, path, outcome, r, installed)
}

func TestDecodeAgentConfigState_Strict(t *testing.T) {
	asked := []string{"/home/agent/drive", "/home/agent/drives/team"}
	ok := agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 2)
	cases := map[string]struct {
		text string
		ok   bool
	}{
		"valid":               {agentConfigFileText(ok, agentConfigDriveText("/home/agent/drives/team", agentconfig.OutcomeRefused, agentconfig.ReasonLink, 0)), true},
		"no drives":           {agentConfigFileText(), true},
		"unknown field":       {`{"v":1,"drives":[],"extra":1}`, false},
		"unknown drive field": {agentConfigFileText(strings.Replace(ok, `"kept"`, `"other":1,"kept"`, 1)), false},
		"version 2":           {`{"v":2,"drives":[]}`, false},
		"trailing data":       {agentConfigFileText(ok) + `{}`, false},
		"not asked for":       {agentConfigFileText(agentConfigDriveText("/home/agent/drives/other", agentconfig.OutcomeLoaded, "", 1)), false},
		"repeated":            {agentConfigFileText(ok, ok), false},
		"unknown outcome":     {agentConfigFileText(agentConfigDriveText("/home/agent/drive", "great", "", 1)), false},
		"refused, no reason":  {agentConfigFileText(agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeRefused, "", 0)), false},
		"reason not refused":  {agentConfigFileText(agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, agentconfig.ReasonLink, 0)), false},
		"unknown reason":      {agentConfigFileText(agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeRefused, "why", 0)), false},
		"count too high":      {agentConfigFileText(agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 8193)), false},
		"count negative":      {agentConfigFileText(agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", -1)), false},
	}
	for name, c := range cases {
		_, err := decodeAgentConfigState([]byte(c.text), asked)
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok %v", name, err, c.ok)
		}
	}
}

// A valid file is read once: one success row with the counts and the asked-for paths; the next sweep writes no
// second row.
func TestAgentConfigStatus_ReportedOnce(t *testing.T) {
	file := agentConfigFileText(agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 1),
		agentConfigDriveText("/home/agent/drives/team", agentconfig.OutcomeNone, "", 0))
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane(file, 0)(runner.ExecSpec{}) })
	run := f.addRun(t, "ctr-a", time.Minute, "", "/home/agent/drive,/home/agent/drives/team")
	f.sweep(t)
	ev, d := f.onlyLoad(t, run.ID)
	if ev.Outcome != "success" || d.State != store.AgentConfigStateReported || len(d.Drives) != 2 || d.Drives[0].Installed != 1 || d.Drives[0].Skipped != 1 {
		t.Errorf("row %s %+v, want success with the file's counts", ev.Outcome, d)
	}
	if !slices.Equal(d.Requested, []string{"/home/agent/drive", "/home/agent/drives/team"}) {
		t.Errorf("requested %v", d.Requested)
	}
	if got := f.rn.execs[0].Argv; !slices.Equal(got, []string{"cat", "/home/agent/.wardyn/agent-config.json"}) {
		t.Errorf("argv %v", got)
	}
	f.sweep(t)
	if n := len(f.loads(run.ID)); n != 1 {
		t.Errorf("rows after a second sweep: %d, want 1", n)
	}
	if len(f.rn.execs) != 1 {
		t.Errorf("reads: %d, want 1: a settled run is not read again", len(f.rn.execs))
	}
}

// A partial or refused drive makes the row a failure.
func TestAgentConfigStatus_PartialIsFailure(t *testing.T) {
	file := agentConfigFileText(agentConfigDriveText("/home/agent/drive", agentconfig.OutcomePartial, "", 1))
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane(file, 0)(runner.ExecSpec{}) })
	run := f.addRun(t, "ctr-p", time.Minute, "", "/home/agent/drive")
	f.sweep(t)
	if ev, d := f.onlyLoad(t, run.ID); ev.Outcome != "failure" || d.State != store.AgentConfigStateReported {
		t.Errorf("row %s %+v, want a reported failure", ev.Outcome, d)
	}
}

// sweepsOver sweeps every minute for d.
func (f *agentConfigFixture) sweepsOver(t *testing.T, d time.Duration) {
	t.Helper()
	for end := f.now.Add(d); f.now.Before(end); f.now = f.now.Add(time.Minute) {
		f.sweep(t)
	}
}

// A file that is not the installer's writes no row however long the run lasts; the run's end settles it
// not_reported, with what the last read found as the reason.
func TestAgentConfigStatus_BadFileNotReportedAtEnd(t *testing.T) {
	bad := map[string]struct{ text, reason string }{
		"unknown field": {`{"v":1,"drives":[],"extra":true}`, store.AgentConfigReadInvalid},
		"version 2":     {`{"v":2,"drives":[]}`, store.AgentConfigReadInvalid},
		"not asked for": {agentConfigFileText(agentConfigDriveText("/home/agent/drives/other", agentconfig.OutcomeLoaded, "", 1)), store.AgentConfigReadInvalid},
		"oversize":      {agentConfigFileText() + strings.Repeat(" ", agentConfigStateMaxBytes), store.AgentConfigReadUnreachable},
	}
	for name, c := range bad {
		t.Run(name, func(t *testing.T) {
			f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane(c.text, 0)(runner.ExecSpec{}) })
			run := f.addRun(t, "ctr-b", time.Minute, "", "/home/agent/drive")
			f.sweepsOver(t, 3*cloneStateGrace)
			if n := len(f.loads(run.ID)); n != 0 || f.st.state(run.ID) != store.AgentConfigStateRequested {
				t.Fatalf("rows while running: %d, state %q; want none, still requested", n, f.st.state(run.ID))
			}
			f.st.ended[run.ID] = true
			f.sweep(t)
			ev, d := f.onlyLoad(t, run.ID)
			if ev.Outcome != "failure" || d.State != store.AgentConfigStateNotReported || d.Reason != c.reason || len(d.Drives) != 0 {
				t.Errorf("row %s %+v, want a not_reported failure with reason %s", ev.Outcome, d, c.reason)
			}
		})
	}
}

// The installer runs after the run's clones: a file still missing long past the clone sweep's grace writes nothing,
// and the file that lands after a long clone is reported loaded.
func TestAgentConfigStatus_LongCloneThenLoaded(t *testing.T) {
	ans := &switchable{code: 1} // run_clone_status_test.go
	f := newAgentConfigFixture(t, ans.answer)
	run := f.addRun(t, "ctr-l", time.Minute, "", "/home/agent/drive")
	f.sweepsOver(t, 3*cloneStateGrace)
	if n := len(f.loads(run.ID)); n != 0 || f.st.state(run.ID) != store.AgentConfigStateRequested {
		t.Fatalf("rows during the clone: %d, state %q; want none, still requested", n, f.st.state(run.ID))
	}
	ans.set(agentConfigFileText(agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 1)), 0)
	f.sweep(t)
	ev, d := f.onlyLoad(t, run.ID)
	if ev.Outcome != "success" || d.State != store.AgentConfigStateReported || d.Reason != "" || d.Drives[0].Outcome != agentconfig.OutcomeLoaded {
		t.Errorf("row %s %+v, want reported loaded", ev.Outcome, d)
	}
}

// A run whose file is never there (an older image, a launcher that never reached the step, or a home other than
// /home/agent, the path read) ends not_reported with reason missing; one that ended before any read, not_read.
func TestAgentConfigStatus_EndedRun(t *testing.T) {
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane("", 1)(runner.ExecSpec{}) })
	read := f.addRun(t, "ctr-e", time.Minute, "", "/home/agent/drive")
	f.sweep(t)
	unread := f.addRun(t, "ctr-u", time.Minute, "", "/home/agent/drive")
	f.st.ended[read.ID], f.st.ended[unread.ID] = true, true
	f.sweep(t)
	f.sweep(t)
	for id, reason := range map[uuid.UUID]string{read.ID: store.AgentConfigReadMissing, unread.ID: agentConfigNotRead} {
		ev, d := f.onlyLoad(t, id)
		if ev.Outcome != "failure" || d.State != store.AgentConfigStateNotReported || d.Reason != reason || !slices.Equal(d.Requested, []string{"/home/agent/drive"}) {
			t.Errorf("row %s %+v, want not_reported with reason %s and the asked-for path", ev.Outcome, d, reason)
		}
	}
	if len(f.rn.execs) != 1 {
		t.Errorf("reads: %d, want 1: an ended run is not read", len(f.rn.execs))
	}
}

// A macOS VM run reads the guest's file, and its paths are the guest's: asked for, in the file and on the row.
func TestAgentConfigStatus_MacOSReadsGuestPath(t *testing.T) {
	file := agentConfigFileText(agentConfigDriveText("/Users/agent/drive", agentconfig.OutcomeLoaded, "", 1))
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane(file, 0)(runner.ExecSpec{}) })
	run := f.addRun(t, "vm-1", time.Minute, types.MachineMacOSVM, "/home/agent/drive")
	f.sweep(t)
	if got := f.rn.execs[0].Argv; !slices.Equal(got, []string{"cat", "/Users/agent/.wardyn/agent-config.json"}) {
		t.Errorf("argv %v, want the guest's path", got)
	}
	ev, d := f.onlyLoad(t, run.ID)
	if ev.Outcome != "success" || !slices.Equal(d.Requested, []string{"/Users/agent/drive"}) {
		t.Errorf("row %s %+v, want success on the guest's path", ev.Outcome, d)
	}
}

// A run that asked for no drive gets no row and is never read.
func TestAgentConfigStatus_NoAskNoRow(t *testing.T) {
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane("", 1)(runner.ExecSpec{}) })
	run := f.addRun(t, "ctr-n", time.Hour, "", "")
	f.sweep(t)
	if f.st.state(run.ID) != "" || len(f.rn.execs) != 0 || len(f.loads(run.ID)) != 0 {
		t.Errorf("state %q, reads %d, rows %d; want none", f.st.state(run.ID), len(f.rn.execs), len(f.loads(run.ID)))
	}
}
