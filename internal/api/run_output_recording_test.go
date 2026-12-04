// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

type outputRecordingStore struct {
	recording.Store
	opens atomic.Int64
	open  func(context.Context, string) (io.ReadCloser, error)
}

func (s *outputRecordingStore) OpenCast(ctx context.Context, key string) (io.ReadCloser, error) {
	s.opens.Add(1)
	if s.open != nil {
		return s.open(ctx, key)
	}
	return s.Store.OpenCast(ctx, key)
}

func newRecordingOutputFixture(t *testing.T, shape ...func(*Config)) (*outputFixture, *outputRecordingStore) {
	t.Helper()
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rs := &outputRecordingStore{Store: fs}
	f := newOutputFixture(t, append([]func(*Config){func(c *Config) {
		c.RecordingStore = rs
		c.Runner.(*outputRunner).execOutputUncaptured = true
	}}, shape...)...)
	f.st.mu.Lock()
	f.st.state = types.RunCompleted
	f.st.mu.Unlock()
	f.run.State = types.RunCompleted
	return f, rs
}

func saveOutputCast(t *testing.T, rs recording.Store, id uuid.UUID, body string) {
	t.Helper()
	if err := rs.SaveCast(t.Context(), id.String(), strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
}

func TestRecordingOutput_MasksDecodedStreamAcrossEventsAndParts(t *testing.T) {
	reg := secretmask.NewRegistry()
	f, rs := newRecordingOutputFixture(t, func(c *Config) { c.MaskRegistry = reg; c.RunOutputTailBytes = 65 })
	reg.Add(f.run.ID, []byte("event-split-secret"))
	reg.Add(f.run.ID, []byte("part-split-secret"))
	reg.Add(f.run.ID, []byte("line\nsecret-value"))
	saveOutputCast(t, rs, f.run.ID, partsHeader+`[0,"o","old old old old old old old old old old old old old\n"]`+"\n"+
		`[1,"o","event-split-"]`+"\n"+`[2,"o","secret "]`+"\n"+`[3,"o","part-split-"]`+"\n")
	if err := rs.SaveCastNamed(t.Context(), f.run.ID.String(), recording.PartSuffix(2), strings.NewReader(partsHeader+
		`[4,"o","secret line\nsecret-value end\n"]`+"\n")); err != nil {
		t.Fatal(err)
	}
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	r := f.finalRow(t)
	want := "<secret-hidden> <secret-hidden> <secret-hidden> end\n"
	if !strings.HasSuffix(string(r.Output), want) || len(r.Output) != 65 || !r.Truncated || !r.Incomplete || r.CaptureGap || r.Source != recordingOutputSource {
		t.Fatalf("recovered row = %+v output=%q", r, r.Output)
	}
	for _, secret := range []string{"event-split", "part-split", "secret-value"} {
		if strings.Contains(string(r.Output), secret) {
			t.Fatalf("secret in stored bytes %q", r.Output)
		}
	}
	if f.srv.tailFor(f.run.ID) != nil {
		t.Fatal("recording recovery exposed a live stdout tail")
	}
}

func TestRecordingOutput_GapThenLateCommittedUpload(t *testing.T) {
	f, rs := newRecordingOutputFixture(t)
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	gap := f.finalRow(t)
	if !gap.CaptureGap || gap.Source != recordingOutputSource || !gap.Incomplete || len(gap.Output) != 0 {
		t.Fatalf("missing cast: %+v", gap)
	}
	reads := rs.opens.Load()
	if code, got := f.get(t); code != http.StatusOK || !got.CaptureGap || rs.opens.Load() != reads {
		t.Fatal("gap read ignored repair cooldown")
	}
	saveOutputCast(t, rs, f.run.ID, partsHeader+`[0,"o","late marker\n"]`+"\n")
	if err := f.srv.uploadedRecordingOutput(t.Context(), f.run.ID); err != nil {
		t.Fatal(err)
	}
	if code, got := f.get(t); code != http.StatusOK || got.Output != "late marker\n" || got.CaptureGap || !got.Incomplete || !got.Complete {
		t.Fatalf("late upload = %d %+v", code, got)
	}
	// A malformed later source never destroys a better previously kept result.
	saveOutputCast(t, rs, f.run.ID, "plaintext fallback log\n")
	if err := f.srv.uploadedRecordingOutput(t.Context(), f.run.ID); err != nil {
		t.Fatal(err)
	}
	if _, got := f.get(t); got.Output != "late marker\n" {
		t.Fatalf("invalid replacement lost %q", got.Output)
	}
}

// A later part that cannot be read fails the recovery as part 1's read error does: the source is unavailable, so
// no shorter cast is stored as the run's output and the work stays pending for the sweep to read again.
func TestRecordingOutput_ALaterPartReadErrorStaysPending(t *testing.T) {
	f, rs := newRecordingOutputFixture(t)
	saveOutputCast(t, rs, f.run.ID, partsHeader+`[0,"o","part one marker\n"]`+"\n")
	var part2 atomic.Bool
	rs.open = func(ctx context.Context, key string) (io.ReadCloser, error) {
		if strings.HasSuffix(key, recording.PartSuffix(2)) {
			part2.Store(true)
			return io.NopCloser(iotest.ErrReader(errors.New("part 2: input/output error"))), nil
		}
		return rs.Store.OpenCast(ctx, key)
	}
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	if !part2.Load() {
		t.Fatal("the recovery never reached part 2")
	}
	if r, found := f.mem.row(f.run.ID); found {
		t.Fatalf("row = %+v, want none: a recovery that failed on a later part stores nothing", r)
	}
	f.mem.mu.Lock()
	p := f.mem.recording[f.run.ID]
	f.mem.mu.Unlock()
	if p.requested <= p.completed {
		t.Fatalf("recording work %+v, want it still pending", p)
	}
}

func TestRecordingOutput_LostReceiptReadRepairAndDurableRetry(t *testing.T) {
	f, rs := newRecordingOutputFixture(t)
	saveOutputCast(t, rs, f.run.ID, partsHeader+`[0,"o","committed without receipt\n"]`+"\n")
	// Source commit succeeded, but the process died before Queue and the receipt.
	if code, got := f.get(t); code != http.StatusOK || got.Output != "committed without receipt\n" {
		t.Fatalf("repair = %d %+v", code, got)
	}
	f2, rs2 := newRecordingOutputFixture(t)
	saveOutputCast(t, rs2, f2.run.ID, partsHeader+`[0,"o","retry marker\n"]`+"\n")
	rs2.open = func(context.Context, string) (io.ReadCloser, error) {
		return nil, errors.New("temporary storage outage")
	}
	f2.srv.FinishRunOutput(t.Context(), f2.run.ID)
	f2.mem.mu.Lock()
	p := f2.mem.recording[f2.run.ID]
	if p.completed == p.requested {
		t.Error("transient source failure consumed durable work")
	}
	p.claimedAt = time.Now().Add(-2 * runOutputPendingStale)
	f2.mem.recording[f2.run.ID] = p
	f2.mem.mu.Unlock()
	rs2.open = nil
	if err := f2.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r := f2.finalRow(t); string(r.Output) != "retry marker\n" {
		t.Fatalf("retry row = %+v", r)
	}
}

func TestRecordingOutput_InvalidAndEmptyRemainDistinct(t *testing.T) {
	for _, tc := range []struct {
		name, cast string
		gap        bool
	}{
		{"plain log", "unstructured log\n", true},
		{"malformed event", partsHeader + `[0,"o",17]` + "\n", true},
		{"header only", partsHeader, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, rs := newRecordingOutputFixture(t)
			saveOutputCast(t, rs, f.run.ID, tc.cast)
			f.srv.FinishRunOutput(t.Context(), f.run.ID)
			r := f.finalRow(t)
			if r.CaptureGap != tc.gap || len(r.Output) != 0 || !r.Incomplete {
				t.Fatalf("row = %+v", r)
			}
		})
	}
}

func TestRecordingOutput_SourceReadCancellationLeavesWorkPending(t *testing.T) {
	f, rs := newRecordingOutputFixture(t)
	f.srv.runOutputRecoverWaitOverride = 20 * time.Millisecond
	ended := make(chan struct{})
	rs.open = func(ctx context.Context, _ string) (io.ReadCloser, error) {
		<-ctx.Done()
		close(ended)
		return nil, ctx.Err()
	}
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	awaitRecordingSignal(t, ended)
	if _, found := f.mem.row(f.run.ID); found {
		t.Fatal("canceled read finalized a clean result")
	}
	f.mem.mu.Lock()
	defer f.mem.mu.Unlock()
	p := f.mem.recording[f.run.ID]
	if p.requested == p.completed {
		t.Fatal("canceled read lost restart work")
	}
}

func TestRecordingOutput_PreservesIndependentFinalRowsAndOptOuts(t *testing.T) {
	for _, source := range []string{"stdout", paneSnapshotSource} {
		t.Run(source, func(t *testing.T) {
			f, rs := newRecordingOutputFixture(t)
			if _, err := f.mem.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: f.run.ID, Source: source, Output: []byte("independent")}); err != nil {
				t.Fatal(err)
			}
			f.srv.FinishRunOutput(t.Context(), f.run.ID)
			if r := f.finalRow(t); string(r.Output) != "independent" || r.Source != source || rs.opens.Load() != 0 {
				t.Fatalf("changed independent row %+v", r)
			}
		})
	}
	for _, mode := range []string{"output off", "persistence off", "recording off", "interactive", "sign in", "expired"} {
		t.Run(mode, func(t *testing.T) {
			f, rs := newRecordingOutputFixture(t)
			switch mode {
			case "output off":
				f.srv.cfg.ExecOutputTailOff = true
			case "persistence off":
				f.srv.cfg.RunOutputPersistOff = true
			case "recording off":
				f.srv.cfg.RecordingStore = nil
			case "interactive":
				f.st.run.Interactive = true
			case "sign in":
				f.st.run.Task = harnessLoginTask
			case "expired":
				ago := time.Now().Add(-2 * time.Hour)
				f.st.run.EndedAt = &ago
				f.srv.cfg.RunOutputRetention = time.Hour
			}
			f.srv.FinishRunOutput(t.Context(), f.run.ID)
			if _, found := f.mem.row(f.run.ID); found || rs.opens.Load() != 0 {
				t.Fatal("excluded run read a recording or wrote output")
			}
		})
	}
}

// A recordings erasure fences the derived copy only: direct stdout this process
// still holds, with no stored row beside it, stays readable.
func TestRecordingOutput_ErasedSourceLeavesIndependentLiveTailReadable(t *testing.T) {
	f := newOutputFixture(t, func(c *Config) { c.RunOutputPersistOff = true })
	writeExecOutput(t, f.open(t), "direct stdout\n")
	if _, err := f.mem.EraseRecordingRunOutputs(t.Context(), []uuid.UUID{f.run.ID}); err != nil {
		t.Fatal(err)
	}
	if code, got := f.get(t); code != http.StatusOK || got.Output != "direct stdout\n" || got.Source != "stdout" {
		t.Fatalf("independent tail after a recordings erasure = %d %+v", code, got)
	}
}

func TestRecordingOutput_PrivacyIncludesGapsErasureAndDisabledBackend(t *testing.T) {
	var mem *memRunOutputs
	rr := newRecoveringRunner()
	rr.execOutputUncaptured = true
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spy := &outputRecordingStore{Store: fs}
	srv, _, seed := runOutputServer(t, func(c *Config) { mem = newMemRunOutputs(c.Store); c.Store = mem; c.Runner = rr; c.RecordingStore = spy })
	id := seed(types.AgentRun{})
	sec := ssoSession(t, secAdminSub, secAdminMail, oidc.RoleSecurityAdmin)
	wantCode, _, want := getRunOutput(t, srv, id, "", sec)
	if spy.opens.Load() != 0 {
		t.Fatal("foreign security admin triggered missing-row repair")
	}
	for _, gap := range []bool{false, true} {
		now := time.Now()
		mem.rows[id] = store.RunOutput{RunID: id, Source: recordingOutputSource, Output: []byte("private marker"), CaptureGap: gap, Incomplete: true, CapturedAt: &now}
		for _, configured := range []recording.Store{spy, nil} {
			srv.cfg.RecordingStore = configured
			reads := spy.opens.Load()
			code, _, refusal := getRunOutput(t, srv, id, "", sec)
			if code != wantCode || refusal != want || reads != spy.opens.Load() {
				t.Fatalf("foreign security admin learned recording presence: %d %+v vs %d %+v", code, refusal, wantCode, want)
			}
		}
		if code, got, _ := getRunOutput(t, srv, id, "", outputOwnerCookie(t)); code != http.StatusOK || got.Output != "private marker" {
			t.Fatalf("owner = %d %+v", code, got)
		}
	}
	operator := ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)
	if code, got, _ := getRunOutput(t, srv, id, "", operator); code != http.StatusOK || got.Output != "private marker" {
		t.Fatalf("operator = %d %+v", code, got)
	}
	other := ssoSession(t, "other-member", "other@example.com", oidc.RoleUser)
	if code, _, _ := getRunOutput(t, srv, id, "", other); code != http.StatusNotFound {
		t.Fatalf("foreign member = %d", code)
	}
	owned := seed(types.AgentRun{CreatedBy: secAdminSub})
	ownedRow := mem.rows[id]
	ownedRow.RunID = owned
	mem.rows[owned] = ownedRow
	if code, got, _ := getRunOutput(t, srv, owned, "", sec); code != http.StatusOK || got.Output != "private marker" {
		t.Fatalf("security admin's own run = %d %+v", code, got)
	}
	if _, err := mem.EraseRecordingRunOutputs(t.Context(), []uuid.UUID{id}); err != nil {
		t.Fatal(err)
	}
	if code, _, refusal := getRunOutput(t, srv, id, "", sec); code != wantCode || refusal != want {
		t.Fatal("foreign security admin learned source erasure")
	}
	if code, _, refusal := getRunOutput(t, srv, id, "", outputOwnerCookie(t)); code != http.StatusGone || refusal.Reason != reasonRecordingErased {
		t.Fatalf("owner erase = %d %+v", code, refusal)
	}
}

// TestRunOutput_NotCapturedNamesARecordingOnlyWhenOneCanHoldIt: with persistence off an ended run on
// a runner that does not capture output gets no recording-derived row, so its read reaches the 409.
// The owner (a recordingReader) is pointed at the recording only when the store holds one; with none
// received the run kept no output, and the read answers so. A caller who may see the run but not its
// recording gets the same answer either way: it never learns whether a recording was kept.
func TestRunOutput_NotCapturedNamesARecordingOnlyWhenOneCanHoldIt(t *testing.T) {
	rr := newRecoveringRunner()
	rr.execOutputUncaptured = true
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv, clock, seed := runOutputServer(t, func(c *Config) { c.Runner = rr; c.RecordingStore = fs; c.RunOutputPersistOff = true })
	id := seed(types.AgentRun{})
	sec := ssoSession(t, secAdminSub, secAdminMail, oidc.RoleSecurityAdmin)
	const notCaptured = "No command output is available here. You can open the run's recording."
	read := func(who string, cookie *http.Cookie, reason, msg string) {
		t.Helper()
		if code, _, refusal := getRunOutput(t, srv, id, "", cookie); code != http.StatusConflict || refusal.Reason != reason || refusal.Error != msg {
			t.Fatalf("%s: %d %+v, want 409 %s %q", who, code, refusal, reason, msg)
		}
	}
	read("owner, no recording", outputOwnerCookie(t), reasonRunOutputNotKept, "no output is kept for this run")
	read("security admin, no recording", sec, reasonRunOutputNotCaptured, runOutputUnavailableMsg)
	// Past the retention window too: what was never kept did not expire.
	ended := clock.Now().Add(-48 * time.Hour)
	srv.cfg.RunOutputRetention = time.Hour
	old := seed(types.AgentRun{EndedAt: &ended})
	if code, _, refusal := getRunOutput(t, srv, old, "", outputOwnerCookie(t)); code != http.StatusConflict || refusal.Reason != reasonRunOutputNotKept {
		t.Fatalf("owner, no recording, past retention: %d %+v, want 409 %s", code, refusal, reasonRunOutputNotKept)
	}
	saveOutputCast(t, fs, id, "{\"version\": 2}\n[0.1, \"o\", \"hi\\r\\n\"]\n")
	read("owner, recording kept", outputOwnerCookie(t), reasonRunOutputNotCaptured, notCaptured)
	read("security admin, recording kept", sec, reasonRunOutputNotCaptured, runOutputUnavailableMsg)
}

// A live recorded run on a deployment that keeps recordings, read by its recording's reader before any of
// the recording was uploaded, is not captured with no recording named: only a recording the store finds is
// pointed at. Once its first part is kept, the same read names it.
func TestRunOutput_LiveRunNamesARecordingOnlyOnceOneIsKept(t *testing.T) {
	rr := newRecoveringRunner()
	rr.execOutputUncaptured = true
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := newOutputFixture(t, func(c *Config) { c.Runner = rr; c.RecordingStore = fs })
	read := func(when, msg string) {
		t.Helper()
		w := do(t, f.srv, http.MethodGet, "/api/v1/runs/"+f.run.ID.String()+"/output", adminToken, "")
		var refusal errorBody
		_ = json.Unmarshal(w.Body.Bytes(), &refusal)
		if w.Code != http.StatusConflict || refusal.Reason != reasonRunOutputNotCaptured || refusal.Error != msg {
			t.Fatalf("%s: %d %s, want 409 %s %q", when, w.Code, w.Body, reasonRunOutputNotCaptured, msg)
		}
	}
	read("live, nothing uploaded", runOutputUnavailableMsg)
	saveOutputCast(t, fs, f.run.ID, partsHeader+`[0,"o","first part\n"]`+"\n")
	read("live, first part kept", "No command output is available here. You can open the run's recording.")
}

// TestRunOutput_UnrecordedRunPromisesNoRecording: a run that is not recorded (its level off, or no
// recording store in the organisation) has no recording to point at, so on a runner that captures
// output only under the recorder, an ended run with nothing kept answers that no output is kept,
// to its owner and to anyone else who may see it, never naming a recording.
func TestRunOutput_UnrecordedRunPromisesNoRecording(t *testing.T) {
	rr := newRecoveringRunner()
	rr.execOutputUncaptured = true
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sec := ssoSession(t, secAdminSub, secAdminMail, oidc.RoleSecurityAdmin)
	for _, tc := range []struct {
		name  string
		store recording.Store
		mark  types.RunNotRecorded
	}{
		{"recording level off", fs, types.NotRecordedPolicyOff},
		{"organisation keeps no recordings", nil, types.NotRecordedOrgOff},
	} {
		srv, _, seed := runOutputServer(t, func(c *Config) { c.Runner = rr; c.RecordingStore = tc.store; c.RunOutputPersistOff = true })
		id := seed(types.AgentRun{NotRecorded: tc.mark})
		for who, cookie := range map[string]*http.Cookie{"owner": outputOwnerCookie(t), "security admin": sec} {
			if code, _, refusal := getRunOutput(t, srv, id, "", cookie); code != http.StatusConflict ||
				refusal.Reason != reasonRunOutputNotKept || refusal.Error != "no output is kept for this run" {
				t.Fatalf("%s, %s: %d %+v, want 409 %s with no recording named", tc.name, who, code, refusal, reasonRunOutputNotKept)
			}
		}
	}
}

// A recovered row is audited as a success that says it is incomplete; only a
// gap is the failed capture. The gap row adds the failing step (#3236) beside
// its fields, every one of them unchanged; the success row has no step.
func TestRecordingOutput_AuditsRecoveryAsSuccessAndGapAsFailure(t *testing.T) {
	f, rs := newRecordingOutputFixture(t)
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	saveOutputCast(t, rs, f.run.ID, partsHeader+`[0,"o","marker\n"]`+"\n")
	if err := f.srv.uploadedRecordingOutput(t.Context(), f.run.ID); err != nil {
		t.Fatal(err)
	}
	want := [][2]string{
		{"failure", `{"capture_gap":true,"incomplete":true,"reason":"recording_missing","source":"recording","step":"capture"}`},
		{"success", `{"capture_gap":false,"incomplete":true,"reason":"","source":"recording"}`},
	}
	evs := f.audit.eventsFor(f.run.ID, "run.output.finalize")
	if len(evs) != len(want) {
		t.Fatalf("finalize rows = %+v, want a gap then a recovery", evs)
	}
	for i, ev := range evs {
		if got := [2]string{ev.Outcome, string(ev.Data)}; got != want[i] {
			t.Errorf("finalize row %d = %v, want %v", i, got, want[i])
		}
	}
}

// One recording that outlives its read budget is that run's outcome, not the
// pass's: it stays pending and the pass still succeeds. A source that fails is
// still the pass's error.
func TestRecordingOutput_SweepKeepsAnOverBudgetReadPendingWithoutFailingThePass(t *testing.T) {
	f, rs := newRecordingOutputFixture(t)
	f.srv.runOutputRecoverWaitOverride = 20 * time.Millisecond
	saveOutputCast(t, rs, f.run.ID, partsHeader+`[0,"o","marker\n"]`+"\n")
	if err := f.mem.QueueRecordingRunOutput(t.Context(), f.run.ID, 0, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	pending := func() bool {
		f.mem.mu.Lock()
		defer f.mem.mu.Unlock()
		p := f.mem.recording[f.run.ID]
		return p.requested > p.completed
	}
	// One open func for the whole test: an over-budget read is abandoned, not
	// joined, so its goroutine may still be inside open when the pass returns.
	var outage atomic.Bool
	rs.open = func(ctx context.Context, _ string) (io.ReadCloser, error) {
		if outage.Load() {
			return nil, errors.New("storage outage")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := f.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatalf("an over-budget read failed the whole pass: %v", err)
	}
	if _, found := f.mem.row(f.run.ID); found || !pending() {
		t.Fatal("an over-budget read was finalized or lost its work")
	}
	f.mem.mu.Lock()
	p := f.mem.recording[f.run.ID]
	p.claimedAt = time.Now().Add(-2 * runOutputPendingStale)
	f.mem.recording[f.run.ID] = p
	f.mem.mu.Unlock()
	outage.Store(true)
	if err := f.srv.SweepRunOutputs(t.Context()); err == nil || !pending() {
		t.Fatalf("a failing source must stay the pass's error with its work pending: %v", err)
	}
}

// A recording that gave no bytes over a run that holds ordinary live chunks stores the chunks, as stdout, and the
// finalize row says so: a capture gap from the chunks, with the recording's outcome as its reason. That holds for a
// missing recording, a header alone, and one whose masking was lost before the commit.
func TestRecordingOutput_EmptyRecordingOverChunksIsAuditedFromChunks(t *testing.T) {
	for _, tc := range []struct {
		reason, cast string
		uncovered    bool
	}{
		{"recording_missing", "", false},
		{"recording_empty", partsHeader, false},
		{"mask_uncovered", partsHeader + `[0,"o","recorded\n"]` + "\n", true},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f, rs := newRecordingOutputFixture(t)
			if tc.cast != "" {
				saveOutputCast(t, rs, f.run.ID, tc.cast)
			}
			f.mem.recordingGapChunks, f.mem.recordingUncovered = []byte("live stdout\n"), tc.uncovered
			f.srv.FinishRunOutput(t.Context(), f.run.ID)
			if r := f.finalRow(t); r.Source != "stdout" || string(r.Output) != "live stdout\n" || !r.CaptureGap || !r.Incomplete {
				t.Fatalf("row = %+v output=%q, want the chunks as a stdout gap", r, r.Output)
			}
			want := `{"capture_gap":true,"from_chunks":true,"incomplete":true,"reason":"` + tc.reason + `","step":"capture"}`
			evs := f.audit.eventsFor(f.run.ID, "run.output.finalize")
			if len(evs) != 1 || evs[0].Outcome != "failure" || string(evs[0].Data) != want {
				t.Fatalf("finalize rows = %+v, want one failure %s", evs, want)
			}
		})
	}
}

// A recorded run whose captured stdout came out incomplete is filled from its recording, uploaded before the run's
// output is finalised or after, or at an authorised read, when the recording begins with every byte the stdout holds
// and goes on. The row is then the
// recording's: GET serves the answer, final and incomplete (never vouched whole), and the recovery is audited, with no
// content. A recording that holds less, other bytes or none, or does not decode, leaves the stdout as it was, and a
// complete stdout is never replaced.
func TestRecordingOutput_FillsIncompleteStdout(t *testing.T) {
	const before = "before the agent\n"
	answered := partsHeader + `[0,"o","before the agent\n"]` + "\n" + `[880.3,"o","the answer\n"]` + "\n"
	finish := func(t *testing.T, cut bool) (*outputFixture, *outputRecordingStore) {
		t.Helper()
		fs, err := recording.NewFSStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		rs := &outputRecordingStore{Store: fs}
		f := newOutputFixture(t, func(c *Config) { c.RecordingStore = rs })
		w := f.open(t)
		w.BeginDrain()
		writeExecOutput(t, w, before)
		var end error
		if cut {
			end = errors.New("the agent's log follow ended early")
		}
		w.EndDrain(end)
		f.st.mu.Lock()
		f.st.state = types.RunCompleted
		f.st.mu.Unlock()
		f.run.State = types.RunCompleted
		return f, rs
	}
	wantRead := func(t *testing.T, f *outputFixture, output, source string, incomplete bool) {
		t.Helper()
		if code, got := f.get(t); code != http.StatusOK || got.Output != output || got.Source != source || got.Incomplete != incomplete || !got.Complete || got.CaptureGap {
			t.Fatalf("read = %d %+v, want %q from %s, incomplete=%v", code, got, output, source, incomplete)
		}
	}
	t.Run("recording first", func(t *testing.T) {
		f, rs := finish(t, true)
		saveOutputCast(t, rs, f.run.ID, answered)
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		wantRead(t, f, before+"the answer\n", recordingOutputSource, true)
		want := [][2]string{
			{"failure", `{"copy_error":true,"incomplete":true,"reason":"a driver's output copy ended in an error before the output's end","step":"copy"}`},
			{"success", `{"capture_gap":false,"incomplete":true,"reason":"","source":"recording"}`},
		}
		evs := f.audit.eventsFor(f.run.ID, "run.output.finalize")
		if len(evs) != len(want) {
			t.Fatalf("finalize rows = %+v, want the cut copy then the recovery", evs)
		}
		for i, ev := range evs {
			if got := [2]string{ev.Outcome, string(ev.Data)}; got != want[i] {
				t.Errorf("finalize row %d = %v, want %v", i, got, want[i])
			}
		}
	})
	t.Run("finalised first", func(t *testing.T) {
		f, rs := finish(t, true)
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		wantRead(t, f, before, "stdout", true)
		saveOutputCast(t, rs, f.run.ID, answered)
		if err := f.srv.uploadedRecordingOutput(t.Context(), f.run.ID); err != nil {
			t.Fatal(err)
		}
		wantRead(t, f, before+"the answer\n", recordingOutputSource, true)
	})
	for _, tc := range []struct{ name, cast string }{
		{"a shorter recording", partsHeader + `[0,"o","before"]` + "\n"},
		{"a recording of other bytes", partsHeader + `[0,"o","other bytes, and more of them than the stdout holds\n"]` + "\n"},
		{"a recording that does not decode", "not a cast\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, rs := finish(t, true)
			saveOutputCast(t, rs, f.run.ID, tc.cast)
			f.srv.FinishRunOutput(t.Context(), f.run.ID)
			wantRead(t, f, before, "stdout", true)
		})
	}
	t.Run("no recording", func(t *testing.T) {
		f, _ := finish(t, true)
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		wantRead(t, f, before, "stdout", true)
	})
	t.Run("the read door fills a row no upload did", func(t *testing.T) {
		fs, err := recording.NewFSStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		rs := &outputRecordingStore{Store: fs}
		f := newOutputFixture(t, func(c *Config) { c.RecordingStore = rs })
		f.st.mu.Lock()
		f.st.state = types.RunCompleted
		f.st.mu.Unlock()
		f.run.State = types.RunCompleted
		now := time.Now()
		f.mem.mu.Lock()
		f.mem.rows[f.run.ID] = store.RunOutput{RunID: f.run.ID, Source: "stdout", Output: []byte(before), Incomplete: true,
			MaskScope: f.srv.liveMaskScope(false), CapturedAt: &now, ClaimedAt: now}
		f.mem.mu.Unlock()
		saveOutputCast(t, rs, f.run.ID, answered)
		wantRead(t, f, before+"the answer\n", recordingOutputSource, true)
	})
	t.Run("complete stdout", func(t *testing.T) {
		f, rs := finish(t, false)
		saveOutputCast(t, rs, f.run.ID, answered)
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		if err := f.srv.uploadedRecordingOutput(t.Context(), f.run.ID); err != nil {
			t.Fatal(err)
		}
		wantRead(t, f, before, "stdout", false)
		if n := rs.opens.Load(); n != 0 {
			t.Errorf("recording opened %d times for a complete stdout, want none", n)
		}
	})
}
