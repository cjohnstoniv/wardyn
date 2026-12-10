// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestNewSessionRecorder_MasksAndPersists exercises the PIECE 3 recording
// pipeline end-to-end (without a live attach): PTY output teed through the
// recorder is (a) secret-masked, (b) serialized as asciicast v2, (c) persisted
// under a per-run+session key, and (d) emits a session.recording.write audit event.
func TestNewSessionRecorder_MasksAndPersists(t *testing.T) {
	store, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSStore: %v", err)
	}
	runID := uuid.New()
	const secret = "super-secret-token-value-1234"
	reg := secretmask.NewRegistry()
	reg.Add(runID, []byte(secret))

	audit := &recRecorder{}
	srv := New(Config{
		RecordingStore: store,
		MaskRegistry:   reg,
		Audit:          audit,
		AdminToken:     adminToken,
	})

	tee, finish := srv.newSessionRecorder(types.AgentRun{ID: runID}, "session-xyz", runner.AttachOptions{Cols: 100, Rows: 30})
	if tee == nil {
		t.Fatal("tee writer is nil with a RecordingStore configured")
	}

	// Simulate PTY output that contains a secret verbatim.
	_, _ = tee.Write([]byte("starting up\r\n"))
	_, _ = tee.Write([]byte("token is " + secret + "\r\n"))
	_, _ = tee.Write([]byte("done\r\n"))

	finish(context.Background(), types.ActorHuman, "alice@example.com")

	// The cast is keyed per run+session, NOT under the bare runID.
	key := recording.CastKey(runID.String(), "session-xyz")
	rc, err := store.OpenCast(context.Background(), key)
	if err != nil {
		t.Fatalf("OpenCast(%q): %v", key, err)
	}
	defer rc.Close()
	body, _ := io.ReadAll(rc)
	cast := string(body)

	// (a) secret must be masked out of the recording (invariant 1) — in the
	// framed bytes AND in the payload a player reassembles.
	assertCastHasNoSecret(t, cast, secret, "single-write secret")
	// The placeholder is JSON-encoded in the cast (< and > become </>).
	// Assert on the decoded output payloads, which is what the player renders.
	if !strings.Contains(decodeCastOutput(t, cast), "<secret-hidden>") {
		t.Errorf("expected the mask placeholder in the decoded cast output:\n%s", cast)
	}
	// (b) asciicast v2 header present on line 1.
	if !strings.HasPrefix(cast, `{"version":2`) {
		t.Errorf("cast missing asciicast v2 header:\n%s", cast)
	}
	// non-secret output is retained.
	if !strings.Contains(cast, "starting up") || !strings.Contains(cast, "done") {
		t.Errorf("non-secret output missing from cast:\n%s", cast)
	}

	// (d) a session.recording.write audit event was emitted, success, keyed.
	var found bool
	for _, ev := range audit.snapshot() {
		if ev.Action == "session.recording.write" {
			found = true
			if ev.Outcome != "success" {
				t.Errorf("session.recording.write outcome = %q, want success", ev.Outcome)
			}
			if ev.Target != key {
				t.Errorf("session.recording.write target = %q, want %q", ev.Target, key)
			}
			if ev.RunID == nil || *ev.RunID != runID {
				t.Errorf("session.recording.write run id = %v, want %s", ev.RunID, runID)
			}
		}
	}
	if !found {
		t.Error("no session.recording.write audit event emitted")
	}
}

// TestNewSessionRecorder_NoStoreIsNoop: with no RecordingStore configured, the
// recorder is a no-op (nil tee, no panic, no audit) so attach works unchanged in
// headless/no-store mode.
func TestNewSessionRecorder_NoStoreIsNoop(t *testing.T) {
	audit := &recRecorder{}
	srv := New(Config{Audit: audit, AdminToken: adminToken})
	tee, finish := srv.newSessionRecorder(types.AgentRun{ID: uuid.New()}, "s", runner.AttachOptions{})
	if tee != nil {
		t.Error("tee should be nil when no RecordingStore is configured")
	}
	finish(context.Background(), types.ActorHuman, "bob") // must not panic
	for _, ev := range audit.snapshot() {
		if ev.Action == "session.recording.write" {
			t.Error("no session.recording.write event should be emitted without a store")
		}
	}
}

// TestNewSessionRecorder_EmptySessionNotPersisted: an attach that produced no
// output yields no cast artifact (and no audit event).
func TestNewSessionRecorder_EmptySessionNotPersisted(t *testing.T) {
	store, _ := recording.NewFSStore(t.TempDir())
	audit := &recRecorder{}
	srv := New(Config{RecordingStore: store, Audit: audit, AdminToken: adminToken})
	runID := uuid.New()

	_, finish := srv.newSessionRecorder(types.AgentRun{ID: runID}, "empty", runner.AttachOptions{})
	finish(context.Background(), types.ActorHuman, "carol")

	if _, err := store.OpenCast(context.Background(), recording.CastKey(runID.String(), "empty")); err == nil {
		t.Error("an output-less session should not persist a cast")
	}
	for _, ev := range audit.snapshot() {
		if ev.Action == "session.recording.write" {
			t.Error("no session.recording.write event for an empty session")
		}
	}
}

// TestNewSessionRecorder_MasksSecretSplitAcrossWrites is the FIX #12 check: a
// secret whose verbatim bytes are split across two consecutive Write calls to the
// recording tee must still be masked in the persisted cast — the boundary-straddle
// case the old per-chunk fresh-Masker (no retained tail) leaked verbatim.
func TestNewSessionRecorder_MasksSecretSplitAcrossWrites(t *testing.T) {
	store, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSStore: %v", err)
	}
	runID := uuid.New()
	const secret = "super-secret-token-value-1234"
	reg := secretmask.NewRegistry()
	reg.Add(runID, []byte(secret))

	audit := &recRecorder{}
	srv := New(Config{RecordingStore: store, MaskRegistry: reg, Audit: audit, AdminToken: adminToken})

	tee, finish := srv.newSessionRecorder(types.AgentRun{ID: runID}, "split", runner.AttachOptions{Cols: 80, Rows: 24})
	if tee == nil {
		t.Fatal("tee writer is nil with a RecordingStore configured")
	}

	half := len(secret) / 2
	_, _ = tee.Write([]byte("prefix " + secret[:half])) // first half of the secret
	_, _ = tee.Write([]byte(secret[half:]))             // second half completes it across the boundary

	finish(context.Background(), types.ActorHuman, "alice@example.com")

	key := recording.CastKey(runID.String(), "split")
	rc, err := store.OpenCast(context.Background(), key)
	if err != nil {
		t.Fatalf("OpenCast(%q): %v", key, err)
	}
	defer rc.Close()
	body, _ := io.ReadAll(rc)
	cast := string(body)

	// THE headline assertion of this test, and the one that could not fire
	// against the raw framed bytes: the secret is split across two writes, so it lands in two
	// different "o" events and never appears contiguously in the framed bytes.
	// It has to be looked for in the reassembled output.
	assertCastHasNoSecret(t, cast, secret, "boundary-split secret")
	// The tail-resident placeholder is only present if finish flushed the tail;
	// this proves both the split reassembly and the flush (not-dropped) path.
	if !strings.Contains(decodeCastOutput(t, cast), "<secret-hidden>") {
		t.Errorf("expected the mask placeholder in the decoded cast output:\n%s", cast)
	}
	if !strings.Contains(decodeCastOutput(t, cast), "prefix ") {
		t.Errorf("non-secret prefix missing from cast (over-masked or dropped):\n%s", cast)
	}
}

// TestNewSessionRecorder_FlushesRetainedTail exercises the FIX #12 flush path:
// when a session ends while its final write left a dangling in-progress secret
// prefix withheld in the masker tail, finish must FLUSH that tail so the bytes
// are not silently dropped from (truncated out of) the persisted cast.
func TestNewSessionRecorder_FlushesRetainedTail(t *testing.T) {
	store, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSStore: %v", err)
	}
	runID := uuid.New()
	const secret = "super-secret-token-value-1234"
	reg := secretmask.NewRegistry()
	reg.Add(runID, []byte(secret))

	srv := New(Config{RecordingStore: store, MaskRegistry: reg, Audit: &recRecorder{}, AdminToken: adminToken})
	tee, finish := srv.newSessionRecorder(types.AgentRun{ID: runID}, "tail", runner.AttachOptions{Cols: 80, Rows: 24})

	// The write ends with the first half of the secret: a strict prefix, so it is
	// withheld in the tail (it might complete into the full secret next write).
	half := len(secret) / 2
	trailing := secret[:half]
	_, _ = tee.Write([]byte("log: " + trailing))

	finish(context.Background(), types.ActorHuman, "erin@example.com")

	rc, err := store.OpenCast(context.Background(), recording.CastKey(runID.String(), "tail"))
	if err != nil {
		t.Fatalf("OpenCast: %v", err)
	}
	defer rc.Close()
	body, _ := io.ReadAll(rc)
	out := decodeCastOutput(t, string(body))
	// The withheld prefix must survive to the cast (flush did not drop it). It is a
	// strict prefix, not the whole secret, so emitting it verbatim is not a leak.
	if !strings.Contains(out, "log: "+trailing) {
		t.Errorf("finish dropped the withheld tail; cast output = %q", out)
	}
}

// TestNewSessionRecorder_ConcurrentWriteAndFinishRaceFree (run under `go test
// -race`): the recording tee (fed by the attach Read pump) is written concurrently
// with a detach that flushes + reads + persists the same buffer. finish reads
// bytes.Buffer.Bytes()/Len() (and the masker tail) while the pump goroutine may
// still be writing them — a data race the -race detector flags unless the single
// mutex in liveMaskWriter serialises the two.
func TestNewSessionRecorder_ConcurrentWriteAndFinishRaceFree(t *testing.T) {
	store, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSStore: %v", err)
	}
	runID := uuid.New()
	reg := secretmask.NewRegistry()
	reg.Add(runID, []byte("super-secret-token-value-1234")) // non-empty registry: exercises the tail path

	audit := &recRecorder{}
	srv := New(Config{RecordingStore: store, MaskRegistry: reg, Audit: audit, AdminToken: adminToken})

	tee, finish := srv.newSessionRecorder(types.AgentRun{ID: runID}, "race", runner.AttachOptions{Cols: 80, Rows: 24})

	// Pump goroutine hammers the recording buffer, mirroring the attach Read pump
	// that keeps writing until sess.Close.
	started := make(chan struct{})
	stop := make(chan struct{})
	done := make(chan struct{})
	// wrote signals that at least one chunk has landed in the recorder. finish()
	// intentionally skips persisting a header-only (no-output) cast
	// (see newSessionRecorder), so without this the pump could lose the race to
	// finish's snapshot and produce nothing to open — a flake, not the torn-JSON
	// case this test exists to catch. Gating on one buffered write keeps the pump
	// writing concurrently with finish (the real property) while guaranteeing the
	// cast is non-empty.
	wrote := make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		first := true
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = tee.Write([]byte("interactive terminal output chunk\r\n"))
				if first {
					first = false
					close(wrote)
				}
			}
		}
	}()

	<-started
	<-wrote
	// Detach + persist concurrently with the still-running pump.
	finish(context.Background(), types.ActorHuman, "dave@example.com")
	close(stop)
	<-done

	// The persisted cast must be well-formed asciicast v2 (no torn/partial JSON),
	// proving the concurrent read produced a consistent snapshot.
	rc, err := store.OpenCast(context.Background(), recording.CastKey(runID.String(), "race"))
	if err != nil {
		t.Fatalf("OpenCast: %v", err)
	}
	defer rc.Close()
	body, _ := io.ReadAll(rc)
	if !strings.HasPrefix(string(body), `{"version":2`) {
		t.Errorf("cast missing/torn asciicast v2 header:\n%s", string(body))
	}
	for i, ln := range strings.Split(strings.TrimRight(string(body), "\n"), "\n") {
		if i == 0 || ln == "" {
			continue
		}
		var ev []json.RawMessage
		if err := json.Unmarshal([]byte(ln), &ev); err != nil || len(ev) != 3 {
			t.Fatalf("torn cast event on line %d: %q (err=%v)", i, ln, err)
		}
	}
}

// assertCastHasNoSecret is THE leak check for a persisted asciicast, and it
// searches BOTH forms of the recording: the framed bytes as stored, and the
// REASSEMBLED output payload decodeCastOutput rebuilds from the "o" events.
//
// The reassembled half is the load-bearing one and it was missing. A
// secret that straddles two PTY writes — the exact scenario the split test
// constructs — lands in two different "o" events separated by `"]\n[t,"o","`,
// so the contiguous secret NEVER appears in the framed bytes whether masking
// works or not: with the tail-retention fix disabled the cast plainly read
// `[...,"o","prefix super-secret-t"] / [...,"o","oken-value-1234"]` and the
// framed search stayed silent. Only the placeholder assertion beside it
// reported — and that one asserts merely that SOME placeholder exists, so a
// session leaking one occurrence while masking another passed both.
//
// Kept as one helper rather than two lines per call site so every recording
// test asks the same question, and a new one cannot re-introduce the framed-only
// search by copying its neighbour.
func assertCastHasNoSecret(t *testing.T, cast, secret, what string) {
	t.Helper()
	if strings.Contains(cast, secret) {
		t.Errorf("%s: secret leaked verbatim into the persisted cast bytes:\n%s", what, cast)
	}
	if decoded := decodeCastOutput(t, cast); strings.Contains(decoded, secret) {
		t.Errorf("%s: secret leaked into the REASSEMBLED cast output — the bytes a player renders "+
			"and a `cat` of the replay shows. The framed search alone cannot see this: asciicast event "+
			"framing breaks the byte run wherever the secret straddles two writes.\ndecoded: %q\ncast:\n%s",
			what, decoded, cast)
	}
}

// decodeCastOutput concatenates the decoded "o" event payloads from an
// asciicast v2 document (skipping the header line), so a test can assert on the
// rendered terminal output rather than the JSON-escaped wire form.
func decodeCastOutput(t *testing.T, cast string) string {
	t.Helper()
	var out strings.Builder
	for i, ln := range strings.Split(strings.TrimRight(cast, "\n"), "\n") {
		if i == 0 || ln == "" {
			continue // header / blank
		}
		var ev []json.RawMessage
		if err := json.Unmarshal([]byte(ln), &ev); err != nil || len(ev) != 3 {
			continue
		}
		var data string
		_ = json.Unmarshal(ev[2], &data)
		out.WriteString(data)
	}
	return out.String()
}

// TestNewSessionRecorder_HarnessLoginRunIsNeverRecorded is the counterfactual
// for the crown's confirmed managed-harness leak: `claude setup-token` PRINTS a
// ~1y Anthropic OAuth token to the login run's PTY, so recording that session
// persisted the live credential verbatim into a replayable asciicast. Masking
// cannot cover it — wardynd does not know the token until the operator pastes it
// back, which is after those bytes would already be in the cast (modelled here
// by an EMPTY registry, which is what the login run really has: it mints
// nothing). The run must therefore not be recorded at all.
func TestNewSessionRecorder_HarnessLoginRunIsNeverRecorded(t *testing.T) {
	store, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSStore: %v", err)
	}
	audit := &recRecorder{}
	srv := New(Config{
		RecordingStore: store,
		MaskRegistry:   secretmask.NewRegistry(), // empty, as the login run's really is
		Audit:          audit,
		AdminToken:     adminToken,
	})

	const token = "sk-ant-oat01-LIVE-SETUP-TOKEN-VALUE-abcdef123456"
	login := types.AgentRun{ID: uuid.New(), Task: harnessLoginTask}

	tee, finish := srv.newSessionRecorder(login, "sess", runner.AttachOptions{Cols: 80, Rows: 24})
	if tee != nil {
		// The attach pump would feed PTY output here; anything non-nil means the
		// token is being captured.
		_, _ = io.WriteString(tee, "Paste this token: "+token+"\r\n")
	}
	finish(context.Background(), types.ActorHuman, "operator@example.com")

	if tee != nil {
		t.Error("harness-login run got a live cast tee — its terminal prints a live OAuth token and must never be recorded")
	}
	// Nothing may be persisted under the session key the recorder would have used.
	if rc, err := store.OpenCast(context.Background(), recording.CastKey(login.ID.String(), "sess")); err == nil {
		body, _ := io.ReadAll(rc)
		rc.Close()
		if strings.Contains(string(body), token) {
			t.Errorf("the live setup-token was persisted verbatim into the login run's cast:\n%s", body)
		}
		t.Errorf("a cast was persisted for the harness-login run (%d bytes); it must never be recorded", len(body))
	}
	for _, ev := range audit.snapshot() {
		if ev.Action == "session.recording.write" && ev.Outcome == "success" {
			t.Error("session.recording.write/success emitted for the harness-login run — nothing should have been recorded")
		}
	}

	// Control: a NORMAL interactive run on the same server still records, so the
	// gate is scoped to the credential-printing run and did not disable recording.
	normal := types.AgentRun{ID: uuid.New(), Task: "build the thing"}
	if tee2, _ := srv.newSessionRecorder(normal, "sess", runner.AttachOptions{Cols: 80, Rows: 24}); tee2 == nil {
		t.Error("a normal run must still be recorded — the gate over-reached")
	}
}

// TestNewSessionRecorder_OversizeCastTruncatedNotLost pins the bound on the
// live-attach cast. Unbounded, it would grow in the daemon's heap for the whole
// session and then be rejected whole by the store's own 64 MiB cap at close,
// destroying a long interactive session's evidence at exactly the moment it is
// supposed to be persisted. The buffer stops at maxSessionCastBytes and what was
// recorded up to that point is kept — still a well-formed asciicast (whole event
// lines only), and flagged truncated in the audit trail.
func TestNewSessionRecorder_OversizeCastTruncatedNotLost(t *testing.T) {
	store, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSStore: %v", err)
	}
	audit := &recRecorder{}
	srv := New(Config{RecordingStore: store, Audit: audit, AdminToken: adminToken})
	runID := uuid.New()

	tee, finish := srv.newSessionRecorder(types.AgentRun{ID: runID}, "long", runner.AttachOptions{Cols: 80, Rows: 24})
	chunk := bytes.Repeat([]byte("a"), 64<<10)
	for written := 0; written < maxSessionCastBytes+(1<<20); written += len(chunk) {
		if _, werr := tee.Write(chunk); werr != nil {
			t.Fatalf("tee write: %v", werr)
		}
	}
	finish(context.Background(), types.ActorHuman, "dave")

	key := recording.CastKey(runID.String(), "long")
	rc, err := store.OpenCast(context.Background(), key)
	if err != nil {
		t.Fatalf("the oversize session was not persisted at all: %v", err)
	}
	defer rc.Close()
	body, _ := io.ReadAll(rc)

	if len(body) > maxSessionCastBytes {
		t.Errorf("persisted cast is %d bytes, past the %d cap", len(body), maxSessionCastBytes)
	}
	if len(body) < maxSessionCastBytes/2 {
		t.Errorf("persisted cast is only %d bytes; the recording was dropped, not truncated", len(body))
	}
	// Well-formed: header line first, every line complete JSON, no half event.
	if !bytes.HasSuffix(body, []byte("\n")) {
		t.Error("cast was cut mid-line; a truncated recording must still end on an event boundary")
	}
	lines := bytes.Split(bytes.TrimSuffix(body, []byte("\n")), []byte("\n"))
	for i, ln := range lines {
		if !json.Valid(ln) {
			t.Fatalf("cast line %d is not valid JSON (truncation split an event): %.80q", i, ln)
		}
	}

	var rec *types.AuditEvent
	rows := audit.snapshot()
	for i := range rows {
		if rows[i].Action == "session.recording.write" {
			rec = &rows[i]
		}
	}
	if rec == nil {
		t.Fatal("no session.recording.write audit event for the truncated session")
	}
	if rec.Outcome != "success" {
		t.Errorf("session.recording.write outcome = %q, want success", rec.Outcome)
	}
	if !bytes.Contains(rec.Data, []byte(`"truncated":true`)) {
		t.Errorf("session.recording.write data = %s, want truncated:true — a short cast must not pass for a whole one", rec.Data)
	}
}

// TestNewSessionRecorder_RecordsANotRecordedRun: the organisation records a console or SSH session it
// opens on a run its runner did not record (or that started while it kept none): not_recorded is the
// runner's terminal session only, as the run page and hybrid-laptops.md say.
func TestNewSessionRecorder_RecordsANotRecordedRun(t *testing.T) {
	for _, mark := range []types.RunNotRecorded{types.NotRecordedRunnerDeclined, types.NotRecordedOrgOff} {
		store, err := recording.NewFSStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		srv := New(Config{RecordingStore: store, Audit: &recRecorder{}, AdminToken: adminToken})
		run := types.AgentRun{ID: uuid.New(), NotRecorded: mark}
		tee, finish := srv.newSessionRecorder(run, "attach", runner.AttachOptions{Cols: 80, Rows: 24})
		if tee == nil {
			t.Fatalf("%s: no recorder for an attach on a not-recorded run", mark)
		}
		_, _ = tee.Write([]byte("hello\r\n"))
		finish(context.Background(), types.ActorHuman, "alice@example.com")
		rc, err := store.OpenCast(context.Background(), recording.CastKey(run.ID.String(), "attach"))
		if err != nil {
			t.Fatalf("%s: the attach session was not stored: %v", mark, err)
		}
		_ = rc.Close()
	}
}

// TestCapBuffer_TakeDropsLaterWrites: finish hands the cast buffer to the save without a copy, so a
// write that lands after it (the pump or a resize still running) must not reach the bytes being saved.
func TestCapBuffer_TakeDropsLaterWrites(t *testing.T) {
	var b capBuffer
	_, _ = b.Write([]byte("line one\n"))
	got := b.take()
	if n, err := b.Write([]byte("after\n")); n != len("after\n") || err != nil {
		t.Fatalf("a write after take = (%d, %v), want it reported accepted", n, err)
	}
	if string(got) != "line one\n" {
		t.Fatalf("taken cast = %q, want %q", got, "line one\n")
	}
	if b.buf.Len() != 0 || b.truncated {
		t.Fatalf("a write after take was kept (len %d, truncated %v)", b.buf.Len(), b.truncated)
	}
}
