// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// uploadSealPart PUTs body as part (1: the bare route) of run's cast, with the final-part header set to final when
// it is not "".
func (l *maskLab) uploadSealPart(rp replica, run types.AgentRun, part int, body, final string) *httptest.ResponseRecorder {
	l.t.Helper()
	path := "/api/v1/internal/recordings/" + run.ID.String()
	if part > 1 {
		path += "/parts/" + strconv.Itoa(part)
	}
	r := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+mintRunTokenAs(l.t, l.h, run.ID, maskOwner))
	if final != "" {
		r.Header.Set(recording.FinalHeader, final)
	}
	r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
	w := httptest.NewRecorder()
	panicFails(l.t, rp.srv.Handler()).ServeHTTP(deadlineRecorder{w}, r)
	return w
}

// The recorder's mark seals the cast: a later part, and the sealed part again without its mark, are refused 409; the
// marked part again stores nothing, is answered 204 and reads the recording again. Output read from the recording is
// flushed only once it was read under the seal, every part up to the sealed one joined. A row not read under it is not,
// a part stored above the seal is left out of the next read, and a row that filled stdout is not flushed until a
// complete stdout capture replaces it.
func TestRecordingSealPG_FlushedOnlyOnceReadFromTheSealedPart(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "seal-pg-secret-value")
	part1 := partsHeader + `[0,"o","one seal-pg-secret-value\n"]` + "\n"
	part2 := partsHeader + `[1,"o","two\n"]` + "\n"
	if w := l.uploadSealPart(a, run, 1, part1, ""); w.Code != http.StatusNoContent {
		t.Fatalf("part 1: %d %s", w.Code, w.Body)
	}
	if w := l.uploadSealPart(a, run, 2, part2, "2"); w.Code != http.StatusNoContent {
		t.Fatalf("marked part 2: %d %s", w.Code, w.Body)
	}
	if n := l.count(`SELECT count(*) FROM run_recording_seals WHERE run_id=$1 AND final_part=2`, run.ID); n != 1 {
		t.Fatalf("seals at part 2: %d, want 1", n)
	}
	w := l.uploadSealPart(a, run, 3, partsHeader+`[2,"o","late\n"]`+"\n", "")
	var body errorBody
	if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Reason != reasonRecordingSealed {
		t.Fatalf("part above the seal: %d %s, want 409 %s", w.Code, w.Body, reasonRecordingSealed)
	}
	if w := l.uploadSealPart(a, run, 2, part2, ""); w.Code != http.StatusConflict {
		t.Fatalf("the sealed part again without its mark: %d %s, want 409", w.Code, w.Body)
	}
	// The recorder's retry after a lost reply: nothing of it is stored, so other bytes never reach the output.
	if w := l.uploadSealPart(a, run, 2, partsHeader+`[1,"o","retried bytes\n"]`+"\n", "2"); w.Code != http.StatusNoContent {
		t.Fatalf("the marked part again: %d %s, want 204", w.Code, w.Body)
	}

	run = l.recordingRunEnded(run)
	b := l.recordingReplica()
	if err := b.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	code, got, raw := l.readOutput(b, run.ID)
	if code != http.StatusOK || got.Source != recordingOutputSource || got.Output != "one <secret-hidden>\ntwo\n" ||
		!got.Complete || !got.Incomplete || !got.Flushed {
		t.Fatalf("sealed recording read: %d %s", code, raw)
	}

	if _, err := l.pool.Exec(t.Context(), `UPDATE run_outputs SET recording_seal=NULL WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if code, got, raw := l.readOutput(b, run.ID); code != http.StatusOK || got.Flushed {
		t.Fatalf("row not read under the seal: %d %s", code, raw)
	}
	// A retry of the marked part after the run ended reads the recording again, as the lost first reply's read would
	// have: nothing else queues a terminal run's row.
	if w := l.uploadSealPart(b, run, 2, part2, "2"); w.Code != http.StatusNoContent {
		t.Fatalf("the marked part again after the end: %d %s, want 204", w.Code, w.Body)
	}
	if code, got, raw := l.readOutput(b, run.ID); code != http.StatusOK || !got.Flushed || got.Output != "one <secret-hidden>\ntwo\n" {
		t.Fatalf("after the retry's read: %d %s", code, raw)
	}
	if _, err := l.pool.Exec(t.Context(), `UPDATE run_outputs SET recording_seal=NULL WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	reread := func() {
		t.Helper()
		st := b.srv.runOutputStore()
		if err := b.srv.queueRecordingOutput(t.Context(), st, run, true); err != nil {
			t.Fatal(err)
		}
		if err := b.srv.recoverRecordingOutput(t.Context(), st, run); err != nil {
			t.Fatal(err)
		}
	}
	// A part stored above the seal by a save that asks no guard: the next read stops at the sealed part.
	if err := b.srv.cfg.RecordingStore.SaveCastNamed(t.Context(), run.ID.String(), recording.PartSuffix(3),
		strings.NewReader(partsHeader+`[2,"o","slipped in\n"]`+"\n")); err != nil {
		t.Fatal(err)
	}
	reread()
	if code, got, raw := l.readOutput(b, run.ID); code != http.StatusOK || !got.Flushed || got.Output != "one <secret-hidden>\ntwo\n" {
		t.Fatalf("after the re-read: %d %s", code, raw)
	}
	if n := l.count(`SELECT count(*) FROM run_outputs o JOIN run_recording_seals s ON s.run_id=o.run_id
		WHERE o.run_id=$1 AND o.recording_seal=s.epoch AND s.final_part=2`, run.ID); n != 1 {
		t.Fatalf("rows read under the seal at part 2: %d, want 1", n)
	}

	// A row that filled incomplete stdout may still give way to a complete stdout capture.
	if _, err := l.pool.Exec(t.Context(), `UPDATE run_outputs SET fills_stdout=true WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if code, got, raw := l.readOutput(b, run.ID); code != http.StatusOK || got.Flushed {
		t.Fatalf("a recording row that filled stdout: %d %s", code, raw)
	}
	stored, err := store.NewPG(l.pool).SaveFinalRunOutput(t.Context(), store.RunOutput{
		RunID: run.ID, Output: []byte("complete stdout\n"), Source: "stdout", MaskScope: "run"})
	if err != nil || !stored {
		t.Fatalf("complete stdout over the fill: %v %v", stored, err)
	}
	if code, got, raw := l.readOutput(b, run.ID); code != http.StatusOK || got.Source != "stdout" || !got.Flushed {
		t.Fatalf("the complete stdout that replaced it: %d %s", code, raw)
	}
}

// A recording with no mark (a recorder or proxy from before the seal) is never flushed; the same cast sent again with
// its mark seals it.
func TestRecordingSealPG_UnmarkedRecordingIsNotFlushed(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "unmarked-pg-secret-value")
	cast := partsHeader + `[0,"o","only\n"]` + "\n"
	if w := l.uploadSealPart(a, run, 1, cast, ""); w.Code != http.StatusNoContent {
		t.Fatalf("part 1: %d %s", w.Code, w.Body)
	}
	run = l.recordingRunEnded(run)
	if err := a.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code, got, raw := l.readOutput(a, run.ID); code != http.StatusOK || got.Source != recordingOutputSource || got.Flushed {
		t.Fatalf("unmarked recording: %d %s", code, raw)
	}
	if w := l.uploadSealPart(a, run, 1, cast, "1"); w.Code != http.StatusNoContent {
		t.Fatalf("marked part 1: %d %s", w.Code, w.Body)
	}
	if code, got, raw := l.readOutput(a, run.ID); code != http.StatusOK || !got.Flushed {
		t.Fatalf("marked recording: %d %s", code, raw)
	}
}

// A marked part 2 can seal a cast whose part 1 was never stored. A part 1 sent then opens it as a new cast, a late
// write, but replaces no bytes, so its recording.upload row carries late_write and no replaced.
func TestRecordingSealPG_LateWriteOverAMissingPartReplacesNothing(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "missing-part-pg-secret-value")
	if w := l.uploadSealPart(a, run, 2, partsHeader+`[1,"o","two\n"]`+"\n", "2"); w.Code != http.StatusNoContent {
		t.Fatalf("marked part 2: %d %s", w.Code, w.Body)
	}
	if w := l.uploadSealPart(a, run, 1, partsHeader+`[0,"o","one\n"]`+"\n", "1"); w.Code != http.StatusNoContent {
		t.Fatalf("part 1 after the mark: %d %s", w.Code, w.Body)
	}
	rows := l.uploadRows(run.ID)
	if len(rows) != 2 {
		t.Fatalf("recording.upload rows: %v, want 2", rows)
	}
	if last := rows[1]; last["late_write"] != true || last["replaced"] != nil || last["replaced_bytes"] != nil {
		t.Fatalf("part 1's row: %v, want late_write and no replaced", last)
	}
}
