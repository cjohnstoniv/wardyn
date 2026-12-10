// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/agentconfig"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

var _ store.RunAgentConfigStatusStore = (*agentConfigStatusStore)(nil)

// agentConfigStatusStore is the agent-config-status surface over maps, with Postgres's write-once settle. The
// embedded Store is nil on purpose: a pass that called any other store method would panic and fail its test.
// longEnded marks a run that ended more than the settle bound ago; markFail and noteFail fail the next marks and
// notes.
type agentConfigStatusStore struct {
	unsupportedRunStore
	mu        sync.Mutex
	runs      map[uuid.UUID]types.AgentRun
	ended     map[uuid.UUID]bool
	longEnded map[uuid.UUID]bool
	rows      map[uuid.UUID]*agentConfigRow
	markFail  int
	noteFail  int
}

// GetRun is the run as addRun stored it: the teardown read reads its machine kind.
func (s *agentConfigStatusStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.runs[id]; ok {
		return r, nil
	}
	return types.AgentRun{}, store.ErrNotFound
}

type agentConfigRow struct {
	state     string
	requested []string
	drives    json.RawMessage
	lastRead  string
	settledAt time.Time
	audited   bool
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
	if s.noteFail > 0 {
		s.noteFail--
		return errors.New("store down")
	}
	if row, ok := s.rows[id]; ok && row.state == store.AgentConfigStateRequested &&
		(lastRead != store.AgentConfigReadUnreachable || row.lastRead != store.AgentConfigReadMissing && row.lastRead != store.AgentConfigReadInvalid) {
		row.lastRead = lastRead
	}
	return nil
}

func (s *agentConfigStatusStore) GetAgentConfigStatus(_ context.Context, id uuid.UUID) (store.AgentConfigStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[id]
	if !ok {
		return store.AgentConfigStatus{}, store.ErrNotFound
	}
	return store.AgentConfigStatus{State: row.state, Requested: row.requested, Drives: row.drives, LastRead: row.lastRead}, nil
}

func (s *agentConfigStatusStore) SettleAgentConfigStatus(_ context.Context, id uuid.UUID, state string, drives json.RawMessage) ([]string, time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[id]
	if !ok || row.state != store.AgentConfigStateRequested {
		return nil, time.Time{}, false, nil
	}
	row.state, row.drives, row.settledAt = state, drives, time.Now().UTC().Truncate(time.Microsecond)
	return row.requested, row.settledAt, true, nil
}

func (s *agentConfigStatusStore) SettleEndedAgentConfigStatus(_ context.Context, read []uuid.UUID, _ time.Duration) ([]store.EndedAgentConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.EndedAgentConfig
	for id, row := range s.rows {
		if s.ended[id] && row.state == store.AgentConfigStateRequested && (slices.Contains(read, id) || s.runs[id].SandboxRef == "" || s.longEnded[id]) {
			row.state, row.drives, row.settledAt = store.AgentConfigStateNotReported, json.RawMessage(`[]`), time.Now().UTC().Truncate(time.Microsecond)
			out = append(out, store.EndedAgentConfig{RunID: id, Requested: row.requested, LastRead: row.lastRead, SettledAt: row.settledAt})
		}
	}
	return out, nil
}

func (s *agentConfigStatusStore) ListEndedAgentConfigStatusRuns(_ context.Context, afterCreated time.Time, afterID uuid.UUID, limit int) ([]store.AgentConfigStatusRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	order := func(c time.Time, id uuid.UUID, d time.Time, other uuid.UUID) int {
		return cmp.Or(c.Compare(d), slices.Compare(id[:], other[:]))
	}
	var out []store.AgentConfigStatusRun
	for id, r := range s.runs {
		if row, ok := s.rows[id]; ok && row.state == store.AgentConfigStateRequested && s.ended[id] && r.SandboxRef != "" &&
			order(r.CreatedAt, id, afterCreated, afterID) > 0 {
			out = append(out, store.AgentConfigStatusRun{Run: r, Requested: row.requested})
		}
	}
	slices.SortFunc(out, func(a, b store.AgentConfigStatusRun) int {
		return order(a.Run.CreatedAt, a.Run.ID, b.Run.CreatedAt, b.Run.ID)
	})
	return out[:min(len(out), limit)], nil
}

func (s *agentConfigStatusStore) MarkAgentConfigAudited(_ context.Context, id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.markFail > 0 {
		s.markFail--
		return errors.New("store down")
	}
	if row, ok := s.rows[id]; ok && row.state != store.AgentConfigStateRequested {
		row.audited = true
	}
	return nil
}

// ListUnauditedAgentConfigStatus ignores settledBefore: the tests sweep a settled row again only on purpose.
func (s *agentConfigStatusStore) ListUnauditedAgentConfigStatus(_ context.Context, _ time.Duration, limit int) ([]store.UnauditedAgentConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.UnauditedAgentConfig
	for id, row := range s.rows {
		if row.state != store.AgentConfigStateRequested && !row.audited && len(out) < limit {
			out = append(out, store.UnauditedAgentConfig{RunID: id, State: row.state, Requested: row.requested, Drives: row.drives, LastRead: row.lastRead, SettledAt: row.settledAt})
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
	f.st = &agentConfigStatusStore{runs: map[uuid.UUID]types.AgentRun{}, ended: map[uuid.UUID]bool{}, longEnded: map[uuid.UUID]bool{}, rows: map[uuid.UUID]*agentConfigRow{}}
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
	run := types.AgentRun{ID: agentConfigRunID(ref), State: types.RunRunning, SandboxRef: ref, CreatedAt: f.now.Add(-age), MachineKind: kind}
	f.st.runs[run.ID] = run
	if err := f.srv.requestAgentConfigStatus(context.Background(), run, dirs); err != nil {
		t.Fatal(err)
	}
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

// agentConfigRunID is the id addRun gives the run in sandbox ref.
func agentConfigRunID(ref string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("agent-config-test/"+ref))
}

// agentConfigFileText is the state file the installer writes in the run in sandbox ref.
func agentConfigFileText(ref string, drives ...string) string {
	return fmt.Sprintf(`{"v":%d,"run":%q,"drives":[%s]}`+"\n", agentconfig.StateVersion, agentConfigRunID(ref), strings.Join(drives, ","))
}

func agentConfigDriveText(path, outcome, reason string, installed int) string {
	r := ""
	if reason != "" {
		r = fmt.Sprintf(`"reason":%q,`, reason)
	}
	skipped := 1
	if outcome == agentconfig.OutcomeNone || outcome == agentconfig.OutcomeRefused {
		skipped = 0
	}
	return fmt.Sprintf(`{"path":%q,"outcome":%q,%s"installed":%d,"kept":0,"skipped":%d,"failed":0}`, path, outcome, r, installed, skipped)
}

func TestDecodeAgentConfigState_Strict(t *testing.T) {
	asked := []string{"/home/agent/drive", "/home/agent/drives/team"}
	ok := agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 2)
	team := agentConfigDriveText("/home/agent/drives/team", agentconfig.OutcomeRefused, agentconfig.ReasonLink, 0)
	// counts is the team drive with outcome and its counts: installed, kept, skipped, failed.
	counts := func(outcome string, n ...int) string {
		r := ""
		if outcome == agentconfig.OutcomeRefused {
			r = `"reason":"link",`
		}
		return fmt.Sprintf(`{"path":"/home/agent/drives/team","outcome":%q,%s"installed":%d,"kept":%d,"skipped":%d,"failed":%d}`, outcome, r, n[0], n[1], n[2], n[3])
	}
	cases := map[string]struct {
		text string
		ok   bool
	}{
		"valid":                    {agentConfigFileText("ctr-d", ok, team), true},
		"no drives":                {agentConfigFileText("ctr-d"), false},
		"a drive left out":         {agentConfigFileText("ctr-d", ok), false},
		"unknown field":            {strings.Replace(agentConfigFileText("ctr-d", ok, team), `"drives"`, `"extra":1,"drives"`, 1), false},
		"unknown drive field":      {agentConfigFileText("ctr-d", strings.Replace(ok, `"kept"`, `"other":1,"kept"`, 1), team), false},
		"version 1":                {`{"v":1,"drives":[]}`, false},
		"another run's file":       {agentConfigFileText("ctr-old", ok, team), false},
		"no run":                   {strings.Replace(agentConfigFileText("ctr-d", ok, team), agentConfigRunID("ctr-d").String(), "", 1), false},
		"trailing data":            {agentConfigFileText("ctr-d", ok, team) + `{}`, false},
		"not asked for":            {agentConfigFileText("ctr-d", agentConfigDriveText("/home/agent/drives/other", agentconfig.OutcomeLoaded, "", 1), team), false},
		"repeated":                 {agentConfigFileText("ctr-d", ok, ok), false},
		"unknown outcome":          {agentConfigFileText("ctr-d", agentConfigDriveText("/home/agent/drive", "great", "", 1), team), false},
		"refused, no reason":       {agentConfigFileText("ctr-d", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeRefused, "", 0), team), false},
		"reason not refused":       {agentConfigFileText("ctr-d", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, agentconfig.ReasonLink, 0), team), false},
		"unknown reason":           {agentConfigFileText("ctr-d", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeRefused, "why", 0), team), false},
		"count too high":           {agentConfigFileText("ctr-d", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 8193), team), false},
		"count negative":           {agentConfigFileText("ctr-d", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", -1), team), false},
		"loaded":                   {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeLoaded, 0, 1, 0, 0)), true},
		"loaded with a failure":    {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeLoaded, 1, 0, 0, 1)), false},
		"loaded with nothing":      {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeLoaded, 0, 0, 0, 0)), false},
		"partial after an install": {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomePartial, 1, 0, 0, 0)), true},
		"partial with a failure":   {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomePartial, 0, 0, 2, 1)), true},
		"partial with neither":     {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomePartial, 0, 1, 1, 0)), false},
		"refused after skips":      {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeRefused, 0, 0, 3, 0)), false},
		"refused, kept":            {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeRefused, 0, 1, 0, 0)), false},
		"refused, failed":          {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeRefused, 0, 0, 0, 1)), false},
		"refused with an install":  {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeRefused, 1, 0, 0, 0)), false},
		// The installer refuses a drive whose every entry has a name it cannot read, counting each one failed.
		"refused, every name unreadable":  {agentConfigFileText("ctr-d", ok, `{"path":"/home/agent/drives/team","outcome":"refused","reason":"unreadable","installed":0,"kept":0,"skipped":0,"failed":3}`), true},
		"refused, unreadable after skips": {agentConfigFileText("ctr-d", ok, `{"path":"/home/agent/drives/team","outcome":"refused","reason":"unreadable","installed":0,"kept":1,"skipped":2,"failed":3}`), true},
		"none":                            {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeNone, 0, 0, 0, 0)), true},
		"none with an install":            {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeNone, 1, 0, 0, 0)), false},
		"none with a skipped entry":       {agentConfigFileText("ctr-d", ok, counts(agentconfig.OutcomeNone, 0, 0, 1, 0)), false},
	}
	for name, c := range cases {
		_, err := decodeAgentConfigState([]byte(c.text), agentConfigRunID("ctr-d"), asked)
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok %v", name, err, c.ok)
		}
	}
}

// The installer's own output decodes: State marshalled as its writeState writes it (json.Marshal and a newline),
// version and run id included. The same report for another run, or the earlier version, is refused.
func TestDecodeAgentConfigState_InstallerOutput(t *testing.T) {
	asked := []string{"/home/agent/drive", "/home/agent/drives/team"}
	id := agentConfigRunID("ctr-i")
	written := func(st agentconfig.State) []byte {
		b, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		return append(b, '\n')
	}
	st := agentconfig.State{V: agentconfig.StateVersion, Run: id.String(), Drives: []agentconfig.Drive{
		{Path: "/home/agent/drive", Outcome: agentconfig.OutcomePartial, Installed: 1, Skipped: 2, Failed: 1},
		{Path: "/home/agent/drives/team", Outcome: agentconfig.OutcomeRefused, Reason: agentconfig.ReasonLink},
	}}
	got, err := decodeAgentConfigState(written(st), id, asked)
	if err != nil || !slices.Equal(got.Drives, st.Drives) || got.Run != id.String() {
		t.Fatalf("decode = %+v, %v; want the installer's report", got, err)
	}
	other := st
	other.Run = agentConfigRunID("ctr-old").String()
	if _, err := decodeAgentConfigState(written(other), id, asked); err == nil {
		t.Error("another run's report decoded as this run's")
	}
	old := st
	old.V = 1
	if _, err := decodeAgentConfigState(written(old), id, asked); err == nil {
		t.Error("a version 1 report decoded")
	}
}

// A valid file is read once: one success row with the counts and the asked-for paths; the next sweep writes no
// second row.
func TestAgentConfigStatus_ReportedOnce(t *testing.T) {
	file := agentConfigFileText("ctr-a", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 1),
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
	file := agentConfigFileText("ctr-p", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomePartial, "", 1))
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
		"unknown field": {strings.Replace(agentConfigFileText("ctr-b"), `"drives"`, `"extra":true,"drives"`, 1), store.AgentConfigReadInvalid},
		"version 1":     {`{"v":1,"drives":[]}`, store.AgentConfigReadInvalid},
		// An earlier run's file left in a home this run reuses is not this run's report.
		"another run's": {agentConfigFileText("ctr-old", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 1)), store.AgentConfigReadInvalid},
		"not asked for": {agentConfigFileText("ctr-b", agentConfigDriveText("/home/agent/drives/other", agentconfig.OutcomeLoaded, "", 1)), store.AgentConfigReadInvalid},
		"oversize":      {agentConfigFileText("ctr-b") + strings.Repeat(" ", agentConfigStateMaxBytes), store.AgentConfigReadUnreachable},
		// The installer writes every drive it was asked for, so a report that leaves one out is not its report.
		"a drive left out": {agentConfigFileText("ctr-b"), store.AgentConfigReadInvalid},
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
// and the file that lands after a long clone is reported loaded within the longest wait between reads.
func TestAgentConfigStatus_LongCloneThenLoaded(t *testing.T) {
	ans := &switchable{code: 1} // run_clone_status_test.go
	f := newAgentConfigFixture(t, ans.answer)
	run := f.addRun(t, "ctr-l", time.Minute, "", "/home/agent/drive")
	f.sweepsOver(t, 3*cloneStateGrace)
	if n := len(f.loads(run.ID)); n != 0 || f.st.state(run.ID) != store.AgentConfigStateRequested {
		t.Fatalf("rows during the clone: %d, state %q; want none, still requested", n, f.st.state(run.ID))
	}
	ans.set(agentConfigFileText("ctr-l", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 1)), 0)
	f.sweepsOver(t, agentConfigReadMaxWait+time.Minute)
	ev, d := f.onlyLoad(t, run.ID)
	if ev.Outcome != "success" || d.State != store.AgentConfigStateReported || d.Reason != "" || d.Drives[0].Outcome != agentconfig.OutcomeLoaded {
		t.Errorf("row %s %+v, want reported loaded", ev.Outcome, d)
	}
}

// A run whose file is never there (an older image, a launcher that never reached the step, or a home other than
// /home/agent, the path read) is read once more at its end and ends not_reported with reason missing; one with no
// sandbox to read, not_read.
func TestAgentConfigStatus_EndedRun(t *testing.T) {
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane("", 1)(runner.ExecSpec{}) })
	read := f.addRun(t, "ctr-e", time.Minute, "", "/home/agent/drive")
	f.sweep(t)
	unread := f.addRun(t, "", time.Minute, "", "/home/agent/drive")
	f.st.ended[read.ID], f.st.ended[unread.ID] = true, true
	f.sweep(t)
	f.sweep(t)
	for id, reason := range map[uuid.UUID]string{read.ID: store.AgentConfigReadMissing, unread.ID: agentConfigNotRead} {
		ev, d := f.onlyLoad(t, id)
		if ev.Outcome != "failure" || d.State != store.AgentConfigStateNotReported || d.Reason != reason || !slices.Equal(d.Requested, []string{"/home/agent/drive"}) {
			t.Errorf("row %s %+v, want not_reported with reason %s and the asked-for path", ev.Outcome, d, reason)
		}
	}
	if len(f.rn.execs) != 2 {
		t.Errorf("reads: %d, want 2: one while running, one at the end, none once settled", len(f.rn.execs))
	}
}

// A short run that writes its file and ends before any pass reads it is still reported: the pass reads an ended
// run once before it settles not_reported.
func TestAgentConfigStatus_ShortRunReportedAtEnd(t *testing.T) {
	file := agentConfigFileText("ctr-q", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 3))
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane(file, 0)(runner.ExecSpec{}) })
	run := f.addRun(t, "ctr-q", time.Minute, "", "/home/agent/drive")
	f.st.ended[run.ID] = true
	f.sweep(t)
	ev, d := f.onlyLoad(t, run.ID)
	if ev.Outcome != "success" || d.State != store.AgentConfigStateReported || len(d.Drives) != 1 || d.Drives[0].Installed != 3 {
		t.Errorf("row %s %+v, want the short run's report", ev.Outcome, d)
	}
	if len(f.rn.execs) != 1 {
		t.Errorf("reads: %d, want 1", len(f.rn.execs))
	}
}

// flakyAgentConfigAudit refuses the next fail rows, then records into next.
type flakyAgentConfigAudit struct {
	mu   sync.Mutex
	fail int
	next interface {
		Record(context.Context, types.AuditEvent) error
	}
}

func (a *flakyAgentConfigAudit) Record(ctx context.Context, ev types.AuditEvent) error {
	a.mu.Lock()
	failing := a.fail > 0
	if failing {
		a.fail--
	}
	a.mu.Unlock()
	if failing {
		return fmt.Errorf("audit store down")
	}
	return a.next.Record(ctx, ev)
}

// A settle whose audit row is refused is recorded by a later pass, under the run's one event id, and only once.
func TestAgentConfigStatus_AuditReplayedAfterAFailure(t *testing.T) {
	file := agentConfigFileText("ctr-r", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 1))
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane(file, 0)(runner.ExecSpec{}) })
	run := f.addRun(t, "ctr-r", time.Minute, "", "/home/agent/drive")
	ended := f.addRun(t, "", time.Minute, "", "/home/agent/drive")
	f.st.ended[ended.ID] = true
	f.srv.cfg.Audit = &flakyAgentConfigAudit{fail: 2, next: f.h.audit}
	f.sweep(t)
	if n := len(f.loads(run.ID)) + len(f.loads(ended.ID)); n != 0 || f.st.state(run.ID) != store.AgentConfigStateReported || f.st.state(ended.ID) != store.AgentConfigStateNotReported {
		t.Fatalf("rows %d, states %q %q; want both settled with no row", n, f.st.state(run.ID), f.st.state(ended.ID))
	}
	f.sweep(t)
	ev, d := f.onlyLoad(t, run.ID)
	if ev.ID != agentConfigLoadEventID(run.ID) || ev.Outcome != "success" || d.State != store.AgentConfigStateReported || len(d.Drives) != 1 {
		t.Errorf("replayed row %s %s %+v, want the reported row under the run's event id", ev.ID, ev.Outcome, d)
	}
	if ev, d := f.onlyLoad(t, ended.ID); d.State != store.AgentConfigStateNotReported || d.Reason != agentConfigNotRead || ev.ID != agentConfigLoadEventID(ended.ID) {
		t.Errorf("replayed row %s %+v, want not_reported not_read", ev.ID, d)
	}
	f.sweep(t)
	if n := len(f.loads(run.ID)) + len(f.loads(ended.ID)); n != 2 {
		t.Errorf("rows after a third pass: %d, want 2", n)
	}
}

// dedupAgentConfigAudit keeps one row per event id and time, as the audit table does for an event written as a
// replay (store.WithAuditReplay), and keeps every write in writes.
type dedupAgentConfigAudit struct {
	mu     sync.Mutex
	seen   map[string]bool
	writes []types.AuditEvent
	next   interface {
		Record(context.Context, types.AuditEvent) error
	}
}

func (a *dedupAgentConfigAudit) Record(ctx context.Context, ev types.AuditEvent) error {
	a.mu.Lock()
	a.writes = append(a.writes, ev)
	k := ev.ID.String() + "@" + ev.Time.Format(time.RFC3339Nano)
	dup := a.seen[k]
	a.seen[k] = true
	a.mu.Unlock()
	if dup {
		return nil
	}
	return a.next.Record(ctx, ev)
}

// A settle whose audit row lands but whose mark fails is written again by the replay under the same event id and
// time (the settle's stored time), which the audit table refuses as a second row: the run keeps one row.
func TestAgentConfigStatus_ReplayAfterAFailedMarkIsOneRow(t *testing.T) {
	file := agentConfigFileText("ctr-m", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 1))
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane(file, 0)(runner.ExecSpec{}) })
	run := f.addRun(t, "ctr-m", time.Minute, "", "/home/agent/drive")
	rec := &dedupAgentConfigAudit{seen: map[string]bool{}, next: f.h.audit}
	f.srv.cfg.Audit = rec
	f.st.markFail = 1
	f.sweep(t)
	if n := len(f.loads(run.ID)); n != 1 || f.st.rows[run.ID].audited {
		t.Fatalf("rows %d, audited %v; want the row written and the mark failed", n, f.st.rows[run.ID].audited)
	}
	f.sweep(t)
	if len(rec.writes) != 2 {
		t.Fatalf("writes %d, want 2: the first and the replay", len(rec.writes))
	}
	first, again, at := rec.writes[0], rec.writes[1], f.st.rows[run.ID].settledAt
	if first.ID != agentConfigLoadEventID(run.ID) || again.ID != first.ID || !first.Time.Equal(at) || !again.Time.Equal(at) {
		t.Errorf("writes %s@%s and %s@%s, want both the run's event id at the settle's time %s", first.ID, first.Time, again.ID, again.Time, at)
	}
	if n := len(f.loads(run.ID)); n != 1 || !f.st.rows[run.ID].audited {
		t.Errorf("rows %d, audited %v; want one row, marked", n, f.st.rows[run.ID].audited)
	}
	f.sweep(t)
	if len(rec.writes) != 2 {
		t.Errorf("writes %d after a third pass, want 2: a marked row is not written again", len(rec.writes))
	}
}

// An ended run this replica may not read (its runner's session is held elsewhere) stays requested for the replica
// that may; once it ended longer than agentConfigEndedSettle ago, any replica settles it not_reported.
func TestAgentConfigStatus_EndedRunReadElsewhere(t *testing.T) {
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane("", 1)(runner.ExecSpec{}) })
	f.srv.cfg.RunnerOnline = func(uuid.UUID) bool { return false }
	run := f.addRun(t, "ctr-x", time.Minute, "", "/home/agent/drive")
	rid := uuid.New()
	run.RunnerID = &rid
	f.st.runs[run.ID] = run
	f.st.ended[run.ID] = true
	f.sweep(t)
	if n := len(f.loads(run.ID)); n != 0 || f.st.state(run.ID) != store.AgentConfigStateRequested || len(f.rn.execs) != 0 {
		t.Fatalf("rows %d, state %q, reads %d; want none, still requested, none", n, f.st.state(run.ID), len(f.rn.execs))
	}
	f.st.longEnded[run.ID] = true
	f.sweep(t)
	if ev, d := f.onlyLoad(t, run.ID); ev.Outcome != "failure" || d.State != store.AgentConfigStateNotReported || d.Reason != agentConfigNotRead {
		t.Errorf("row %s %+v, want not_reported not_read", ev.Outcome, d)
	}
}

// An end read that gets no answer keeps the reason an earlier read found.
func TestAgentConfigStatus_UnreachableEndReadKeepsTheReason(t *testing.T) {
	var down atomic.Bool
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) {
		if down.Load() {
			return nil, errors.New("no answer")
		}
		return textPane("", 1)(runner.ExecSpec{})
	})
	run := f.addRun(t, "ctr-u", time.Minute, "", "/home/agent/drive")
	f.sweep(t)
	down.Store(true)
	f.st.ended[run.ID] = true
	f.sweep(t)
	if len(f.rn.execs) != 2 {
		t.Errorf("reads: %d, want 2: one while running, one at the end", len(f.rn.execs))
	}
	if _, d := f.onlyLoad(t, run.ID); d.State != store.AgentConfigStateNotReported || d.Reason != store.AgentConfigReadMissing {
		t.Errorf("row %+v, want not_reported missing", d)
	}
}

// Ended rows this replica may not read never crowd out one it may: past more of them than agentConfigEndReads, the
// run with no runner (the leader's to read) still gets its end read and settles, and the others stay requested.
func TestAgentConfigStatus_EndReadCapCountsReadableRuns(t *testing.T) {
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane("", 1)(runner.ExecSpec{}) })
	f.srv.cfg.RunnerOnline = func(uuid.UUID) bool { return false }
	rid := uuid.New()
	var elsewhere []uuid.UUID
	for i := range agentConfigEndReads + 4 {
		run := f.addRun(t, fmt.Sprintf("ctr-far-%d", i), time.Hour, "", "/home/agent/drive")
		run.RunnerID = &rid
		f.st.runs[run.ID] = run
		f.st.ended[run.ID] = true
		elsewhere = append(elsewhere, run.ID)
	}
	mine := f.addRun(t, "ctr-near", time.Minute, "", "/home/agent/drive")
	f.st.ended[mine.ID] = true
	f.sweep(t)
	if refs := f.rn.readRefs(); !slices.Equal(refs, []string{"ctr-near"}) {
		t.Errorf("reads %v, want the one run this replica may read", refs)
	}
	if _, d := f.onlyLoad(t, mine.ID); d.State != store.AgentConfigStateNotReported || d.Reason != store.AgentConfigReadMissing {
		t.Errorf("row %+v, want not_reported missing after its end read", d)
	}
	for _, id := range elsewhere {
		if f.st.state(id) != store.AgentConfigStateRequested || len(f.loads(id)) != 0 {
			t.Fatalf("run %s: state %q; want still requested, no row", id, f.st.state(id))
		}
	}
}

// A read the pass's budget or the lease cuts short is not a read: the run is not returned as read, so its end does not
// settle it, and nothing is noted.
func TestAgentConfigStatus_CutShortReadIsNotARead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) {
		cancel()
		return &runner.ExecSession{Stdout: pr, Close: func() error { return nil }}, nil
	})
	run := f.addRun(t, "ctr-c", time.Minute, "", "/home/agent/drive")
	runs, err := f.st.ListAgentConfigStatusRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.srv.readAgentConfigRuns(ctx, ctx, f.st, f.srv.agentConfigSweepMemory(), runs); len(got) != 0 {
		t.Errorf("read %v, want none: the read was cut short", got)
	}
	if len(f.rn.execs) != 1 || f.st.rows[run.ID].lastRead != "" {
		t.Errorf("reads %d, last read %q; want one started, nothing noted", len(f.rn.execs), f.st.rows[run.ID].lastRead)
	}
}

// GET /runs/{id} shows a drive a stored report lacks as not_reported, never pending.
func TestRunAgentConfigLoad_DriveMissingFromReport(t *testing.T) {
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane("", 1)(runner.ExecSpec{}) })
	run := f.addRun(t, "ctr-g", time.Minute, "", "/home/agent/drive,/home/agent/drives/team")
	ctx := context.Background()
	drives := mustJSON([]agentconfig.Drive{{Path: "/home/agent/drive", Outcome: agentconfig.OutcomeNone}})
	if _, _, ok, _ := f.st.SettleAgentConfigStatus(ctx, run.ID, store.AgentConfigStateReported, drives); !ok {
		t.Fatal("settle")
	}
	want := []client.RunAgentConfigLoad{{Path: "/home/agent/drive", State: "none"}, {Path: "/home/agent/drives/team", State: "not_reported"}}
	if got := f.srv.runAgentConfigLoad(ctx, run.ID); !slices.Equal(got, want) {
		t.Errorf("load %+v, want %+v", got, want)
	}
}

// An end read whose note cannot be stored is not finished: the run is not settled with an older reason, or none, and
// the next pass reads it again and settles it with what that read found.
func TestAgentConfigStatus_UnnotedEndReadIsNotSettled(t *testing.T) {
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane("", 1)(runner.ExecSpec{}) })
	run := f.addRun(t, "ctr-n", time.Minute, "", "/home/agent/drive")
	f.st.ended[run.ID] = true
	f.st.noteFail = 1
	f.sweep(t)
	if n := len(f.loads(run.ID)); n != 0 || f.st.state(run.ID) != store.AgentConfigStateRequested {
		t.Fatalf("rows %d, state %q; want none, still requested", n, f.st.state(run.ID))
	}
	f.sweep(t)
	if _, d := f.onlyLoad(t, run.ID); d.State != store.AgentConfigStateNotReported || d.Reason != store.AgentConfigReadMissing {
		t.Errorf("row %+v, want not_reported missing", d)
	}
}

// The read before a sandbox's stop reports a short run's file; a stuck runner holds the stop no longer than the
// bound, and the row is left for the sweep.
func TestAgentConfigStatus_ReadBeforeTeardown(t *testing.T) {
	file := agentConfigFileText("ctr-t", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 2))
	f := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) { return textPane(file, 0)(runner.ExecSpec{}) })
	run := f.addRun(t, "ctr-t", time.Minute, "", "/home/agent/drive")
	f.srv.readAgentConfigBeforeTeardown(context.Background(), run.ID, "ctr-t")
	if ev, d := f.onlyLoad(t, run.ID); ev.Outcome != "success" || d.State != store.AgentConfigStateReported || d.Drives[0].Installed != 2 {
		t.Errorf("row %s %+v, want the run's report", ev.Outcome, d)
	}
	f.srv.readAgentConfigBeforeTeardown(context.Background(), run.ID, "ctr-t")
	if len(f.rn.execs) != 1 {
		t.Errorf("reads %d, want 1: a settled row is not read again", len(f.rn.execs))
	}

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	stuck := newAgentConfigFixture(t, func(string) (*runner.ExecSession, error) {
		return &runner.ExecSession{Stdout: pr, Close: func() error { return nil }}, nil
	})
	held := stuck.addRun(t, "ctr-s", time.Minute, "", "/home/agent/drive")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	stuck.srv.readAgentConfigBeforeTeardown(ctx, held.ID, "ctr-s")
	if took := time.Since(start); took > 2*time.Second || stuck.st.state(held.ID) != store.AgentConfigStateRequested {
		t.Errorf("took %s, state %q; want back within the bound, still requested", took, stuck.st.state(held.ID))
	}
}

// failingAgentConfigRequestStore is dispatchTestStore whose agent config request cannot be stored.
type failingAgentConfigRequestStore struct{ *dispatchTestStore }

func (failingAgentConfigRequestStore) RequestAgentConfigStatus(context.Context, uuid.UUID, []string) error {
	return errors.New("store down")
}
func (failingAgentConfigRequestStore) ListAgentConfigStatusRuns(context.Context) ([]store.AgentConfigStatusRun, error) {
	return nil, nil
}
func (failingAgentConfigRequestStore) NoteAgentConfigRead(context.Context, uuid.UUID, string) error {
	return nil
}
func (failingAgentConfigRequestStore) GetAgentConfigStatus(context.Context, uuid.UUID) (store.AgentConfigStatus, error) {
	return store.AgentConfigStatus{}, store.ErrNotFound
}
func (failingAgentConfigRequestStore) SettleAgentConfigStatus(context.Context, uuid.UUID, string, json.RawMessage) ([]string, time.Time, bool, error) {
	return nil, time.Time{}, false, nil
}
func (failingAgentConfigRequestStore) SettleEndedAgentConfigStatus(context.Context, []uuid.UUID, time.Duration) ([]store.EndedAgentConfig, error) {
	return nil, nil
}
func (failingAgentConfigRequestStore) ListEndedAgentConfigStatusRuns(context.Context, time.Time, uuid.UUID, int) ([]store.AgentConfigStatusRun, error) {
	return nil, nil
}
func (failingAgentConfigRequestStore) MarkAgentConfigAudited(context.Context, uuid.UUID) error {
	return nil
}
func (failingAgentConfigRequestStore) ListUnauditedAgentConfigStatus(context.Context, time.Duration, int) ([]store.UnauditedAgentConfig, error) {
	return nil, nil
}

// A run that asked for agent config whose request row cannot be stored fails before its sandbox is created, as one
// whose proxy config cannot be stored does; a run that asked for none writes nothing and goes on.
func TestKeepAgentConfigRequest_FailsClosed(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	st := failingAgentConfigRequestStore{&dispatchTestStore{run: types.AgentRun{ID: runID, CreatedBy: "t@example.com"}, state: types.RunStarting}}
	audit := &syncAudit{}
	cfg := baseTestConfig(h, st)
	cfg.Approvals = newFakeApprovals()
	cfg.Audit = audit
	cfg.Broker = h.broker
	srv := New(cfg)
	ctx := context.Background()
	if !srv.keepAgentConfigRequest(ctx, st.run, "", func() { t.Error("a run that asked for none stopped its lease") }) {
		t.Fatal("a run that asked for none was refused")
	}
	stopped := false
	if srv.keepAgentConfigRequest(ctx, st.run, "/home/agent/drive", func() { stopped = true }) {
		t.Fatal("a run whose request could not be stored went on")
	}
	if st.State() != types.RunFailed || !stopped || !audit.has(runID, "run.create", "failure") {
		t.Errorf("state %q, lease stopped %v, run.create failure %v; want FAILED, true, true", st.State(), stopped, audit.has(runID, "run.create", "failure"))
	}
}

// A macOS VM run reads the guest's file, and its paths are the guest's: asked for, in the file and on the row.
func TestAgentConfigStatus_MacOSReadsGuestPath(t *testing.T) {
	file := agentConfigFileText("vm-1", agentConfigDriveText("/Users/agent/drive", agentconfig.OutcomeLoaded, "", 1))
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

// GET /runs/{id}'s agent_config_load, one entry per asked-for drive in the run's order: pending until the file is
// read; then the installer's outcome and counts for every drive (a report that leaves one out is invalid); and at a
// run's end with no report, not_reported with what the last read found.
func TestRunAgentConfigLoad_States(t *testing.T) {
	ans := &switchable{code: 1} // run_clone_status_test.go
	f := newAgentConfigFixture(t, ans.answer)
	run := f.addRun(t, "ctr-s", time.Minute, "", "/home/agent/drive,/home/agent/drives/team,/home/agent/drives/old")
	ctx := context.Background()
	if got := f.srv.runAgentConfigLoad(ctx, uuid.New()); got != nil {
		t.Errorf("a run that asked for none: %+v, want nil", got)
	}
	f.sweep(t)
	pending := []client.RunAgentConfigLoad{{Path: "/home/agent/drive", State: "pending"}, {Path: "/home/agent/drives/team", State: "pending"}, {Path: "/home/agent/drives/old", State: "pending"}}
	if got := f.srv.runAgentConfigLoad(ctx, run.ID); !slices.Equal(got, pending) {
		t.Errorf("before a report: %+v, want %+v", got, pending)
	}
	ans.set(agentConfigFileText("ctr-s", agentConfigDriveText("/home/agent/drive", agentconfig.OutcomeLoaded, "", 4),
		agentConfigDriveText("/home/agent/drives/team", agentconfig.OutcomeNone, "", 0),
		agentConfigDriveText("/home/agent/drives/old", agentconfig.OutcomeRefused, agentconfig.ReasonLink, 0)), 0)
	f.now = f.now.Add(agentConfigReadWait) // the wait after the missing read
	f.sweep(t)
	want := []client.RunAgentConfigLoad{
		{Path: "/home/agent/drive", State: "loaded", Installed: 4, Skipped: 1},
		{Path: "/home/agent/drives/team", State: "none"},
		{Path: "/home/agent/drives/old", State: "refused", Reason: "link"},
	}
	if got := f.srv.runAgentConfigLoad(ctx, run.ID); !slices.Equal(got, want) {
		t.Errorf("after the report: %+v, want %+v", got, want)
	}

	ended := f.addRun(t, "", time.Minute, types.MachineMacOSVM, "/home/agent/drive") // no sandbox, so no end read
	f.st.ended[ended.ID] = true
	f.sweep(t)
	if got := f.srv.runAgentConfigLoad(ctx, ended.ID); !slices.Equal(got, []client.RunAgentConfigLoad{{Path: "/Users/agent/drive", State: "not_reported", Reason: "not_read"}}) {
		t.Errorf("an ended macOS run with no read: %+v", got)
	}
}

// agentConfigRunStore is runTypeStore that also holds agent config status rows (agentConfigStatusStore).
type agentConfigRunStore struct {
	runTypeStore
	ac *agentConfigStatusStore
}

func (s agentConfigRunStore) RequestAgentConfigStatus(ctx context.Context, id uuid.UUID, req []string) error {
	return s.ac.RequestAgentConfigStatus(ctx, id, req)
}
func (s agentConfigRunStore) ListAgentConfigStatusRuns(ctx context.Context) ([]store.AgentConfigStatusRun, error) {
	return s.ac.ListAgentConfigStatusRuns(ctx)
}
func (s agentConfigRunStore) NoteAgentConfigRead(ctx context.Context, id uuid.UUID, r string) error {
	return s.ac.NoteAgentConfigRead(ctx, id, r)
}
func (s agentConfigRunStore) GetAgentConfigStatus(ctx context.Context, id uuid.UUID) (store.AgentConfigStatus, error) {
	return s.ac.GetAgentConfigStatus(ctx, id)
}
func (s agentConfigRunStore) SettleAgentConfigStatus(ctx context.Context, id uuid.UUID, state string, d json.RawMessage) ([]string, time.Time, bool, error) {
	return s.ac.SettleAgentConfigStatus(ctx, id, state, d)
}
func (s agentConfigRunStore) SettleEndedAgentConfigStatus(ctx context.Context, read []uuid.UUID, after time.Duration) ([]store.EndedAgentConfig, error) {
	return s.ac.SettleEndedAgentConfigStatus(ctx, read, after)
}
func (s agentConfigRunStore) ListEndedAgentConfigStatusRuns(ctx context.Context, after time.Time, afterID uuid.UUID, limit int) ([]store.AgentConfigStatusRun, error) {
	return s.ac.ListEndedAgentConfigStatusRuns(ctx, after, afterID, limit)
}
func (s agentConfigRunStore) MarkAgentConfigAudited(ctx context.Context, id uuid.UUID) error {
	return s.ac.MarkAgentConfigAudited(ctx, id)
}
func (s agentConfigRunStore) ListUnauditedAgentConfigStatus(ctx context.Context, after time.Duration, limit int) ([]store.UnauditedAgentConfig, error) {
	return s.ac.ListUnauditedAgentConfigStatus(ctx, after, limit)
}

// GET /runs/{id} serves agent_config_load to the run's owner for a run that asked, and has no such key otherwise.
func TestGetRunAgentConfigLoad(t *testing.T) {
	ac := &agentConfigStatusStore{runs: map[uuid.UUID]types.AgentRun{}, ended: map[uuid.UUID]bool{}, rows: map[uuid.UUID]*agentConfigRow{}}
	st := agentConfigRunStore{runTypeStore: runTypeStore{newUIMemStore()}, ac: ac}
	cfg := baseTestConfig(newHarness(t), st)
	cfg.OIDC = newAccessAuth(t, nil, "", nil, nil)
	srv := New(cfg)
	owner := accessSessionOfType(t, "sub-pm", "pat@corp.example", oidc.RoleUser, "portfolio-manager", []string{})
	asked := types.AgentRun{ID: uuid.New(), CreatedBy: "sub-pm", State: types.RunRunning}
	plain := types.AgentRun{ID: uuid.New(), CreatedBy: "sub-pm", State: types.RunRunning}
	st.putRun(asked)
	st.putRun(plain)
	if err := srv.requestAgentConfigStatus(context.Background(), asked, "/home/agent/drive"); err != nil {
		t.Fatal(err)
	}
	drives := mustJSON([]agentconfig.Drive{{Path: "/home/agent/drive", Outcome: agentconfig.OutcomePartial, Installed: 2, Failed: 1}})
	if _, _, ok, _ := ac.SettleAgentConfigStatus(context.Background(), asked.ID, store.AgentConfigStateReported, drives); !ok {
		t.Fatal("settle")
	}
	for _, tc := range []struct {
		run  types.AgentRun
		want string
	}{
		{asked, `[{"path":"/home/agent/drive","state":"partial","installed":2,"kept":0,"skipped":0,"failed":1}]`},
		{plain, ""},
	} {
		w := doSSO(t, srv, http.MethodGet, "/api/v1/runs/"+tc.run.ID.String(), owner, "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET run = %d; body=%s", w.Code, w.Body.String())
		}
		var one map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil {
			t.Fatal(err)
		}
		if got := string(one["agent_config_load"]); got != tc.want {
			t.Errorf("run %s: agent_config_load %s, want %q", tc.run.ID, got, tc.want)
		}
	}
}

// A run whose file stays missing is read less often, the wait doubling to agentConfigReadMaxWait, and still settles
// only at its end; an unreachable read does not lengthen the wait.
func TestAgentConfigStatus_MissingReadsBackOff(t *testing.T) {
	ans := &switchable{code: 1} // run_clone_status_test.go
	f := newAgentConfigFixture(t, ans.answer)
	run := f.addRun(t, "ctr-w", time.Minute, "", "/home/agent/drive")
	f.sweepsOver(t, 30*time.Minute)
	if n := len(f.rn.execs); n != 6 { // minutes 0, 1, 3, 7, 15 and 23
		t.Errorf("reads in 30 minutes: %d, want 6", n)
	}
	if n := len(f.loads(run.ID)); n != 0 || f.st.state(run.ID) != store.AgentConfigStateRequested {
		t.Fatalf("rows while running: %d, state %q; want none, still requested", n, f.st.state(run.ID))
	}
	f.st.ended[run.ID] = true
	f.sweep(t)
	if ev, d := f.onlyLoad(t, run.ID); ev.Outcome != "failure" || d.State != store.AgentConfigStateNotReported || d.Reason != store.AgentConfigReadMissing {
		t.Errorf("row %s %+v, want not_reported missing", ev.Outcome, d)
	}
	for _, c := range []struct {
		e    cloneSweepRun
		want time.Duration
	}{{cloneSweepRun{attempts: 1}, time.Minute}, {cloneSweepRun{attempts: 3}, 4 * time.Minute}, {cloneSweepRun{attempts: 60}, agentConfigReadMaxWait}} {
		if got := agentConfigReadDue(c.e).Sub(time.Time{}); got != c.want {
			t.Errorf("wait after %d reads: %s, want %s", c.e.attempts, got, c.want)
		}
	}
	if !agentConfigReadDue(cloneSweepRun{checked: f.now}).IsZero() {
		t.Error("a run with no missing or invalid read waits")
	}
}
