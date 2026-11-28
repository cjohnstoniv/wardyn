// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPauseFlush_BoundedAndRecorded: the flush is bounded, its outcome is recorded on the run.pause row, and a flush
// that fails or times out still pauses.
func TestPauseFlush_BoundedAndRecorded(t *testing.T) {
	if flushSyncBound != 5*time.Second || bringBackExecBound > 15*time.Second {
		t.Fatalf("bounds: sync %v stop %v, want 5s and inside the 15s exec bound", flushSyncBound, bringBackExecBound)
	}
	for _, tc := range []struct {
		name string
		set  func(*stopFixture)
		mode flushMode
		want string
	}{
		{"sync ok", func(*stopFixture) {}, flushSync, flushOK},
		{"stop ok", func(*stopFixture) {}, flushStop, flushOK},
		{"stop leaves processes", func(f *stopFixture) { f.sr.flushOut = "left: 42\n" }, flushStop, flushFailed},
		{"not the idle", func(f *stopFixture) { f.sr.pid1 = "node\x00agent.js\x00" }, flushSync, flushUnsupported},
	} {
		f := newStopFixture(t)
		tc.set(f)
		if got, _ := f.srv.flushAgent(context.Background(), f.run, tc.mode); got != tc.want {
			t.Errorf("%s: flush = %q, want %q", tc.name, got, tc.want)
		}
	}

	// A hung flush times out at its bound, and the pause still lands with the outcome on its row.
	f := newStopFixture(t)
	f.sr.execHang = true
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if got, _ := f.srv.flushAgent(ctx, f.run, flushSync); got != flushTimeout {
		t.Fatalf("hung flush = %q, want timeout", got)
	}
	f.sr.execHang = false
	f.sr.flushOut = "left: 7\n"
	f.stop(t)
	ev := f.audit.eventsFor(f.run.ID, "run.pause")
	if len(ev) != 1 || leaseAuditData(t, ev[0])["flush"] != flushFailed {
		t.Fatalf("run.pause rows %+v, want one recording the failed flush", ev)
	}
}

// TestPauseFlush_StopTailReportsSync: the stop script's last statement names a flush only when sync exited 0, and
// names the exit apart from the flush. It runs the tail alone, with sync replaced, so nothing is signalled.
func TestPauseFlush_StopTailReportsSync(t *testing.T) {
	for _, tc := range []struct{ name, pre, want string }{
		{"sync ok", `sync() { return 0; }; left=`, flushedMark},
		{"sync fails", `sync() { return 1; }; left=`, exitedMark},
		{"sync missing", `unset -f sync; PATH=/nonexistent; left=`, exitedMark},
		{"left, sync fails", `sync() { return 1; }; left=" 42"`, "left: 42"},
	} {
		out, err := exec.Command("sh", "-c", tc.pre+"\n"+flushStopTail).Output()
		if err != nil || strings.TrimSpace(string(out)) != tc.want {
			t.Errorf("%s: tail printed %q (err %v), want %q", tc.name, out, err, tc.want)
		}
	}
}

// TestPauseFlush_FailedSyncIsNotFlushed: a sync that fails is a failed flush, in the reply and on the run.pause row of
// a freeze and of a stop, while the agent's exit still counts apart from it and the pause still lands.
func TestPauseFlush_FailedSyncIsNotFlushed(t *testing.T) {
	f := newStopFixture(t)
	f.sr.syncCode = 1
	if got, exited := f.srv.flushAgent(context.Background(), f.run, flushSync); got != flushFailed || exited {
		t.Fatalf("freeze flush with a failing sync = %q exited %v, want failed", got, exited)
	}
	f.sr.flushOut = exitedMark + "\n"
	if got, exited := f.srv.flushAgent(context.Background(), f.run, flushStop); got != flushFailed || !exited {
		t.Fatalf("stop flush with a failing sync = %q exited %v, want failed with the exit seen", got, exited)
	}

	// A freeze: 200 with the flush failed, on the reply and the row.
	g := newStopFixture(t)
	g.sr.syncCode = 1
	if w := g.post(t, "pause", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"method":"freeze"`) ||
		!strings.Contains(w.Body.String(), `"flush":"failed"`) {
		t.Fatalf("freeze = %d %s, want 200 with flush failed", w.Code, w.Body.String())
	}
	if ev := g.audit.eventsFor(g.run.ID, "run.pause"); len(ev) != 1 || ev[0].Outcome != "success" || leaseAuditData(t, ev[0])["flush"] != flushFailed {
		t.Fatalf("freeze run.pause rows %+v, want one success recording the failed flush", ev)
	}

	// A stop: 200 with the flush failed, on the reply and the row, and the sandbox stopped.
	h := newStopFixture(t)
	h.sr.flushOut = exitedMark + "\n"
	if w := h.post(t, "pause", `{"stop":true}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"method":"stop"`) ||
		!strings.Contains(w.Body.String(), `"flush":"failed"`) {
		t.Fatalf("stop = %d %s, want 200 with flush failed", w.Code, w.Body.String())
	}
	if ev := h.audit.eventsFor(h.run.ID, "run.pause"); len(ev) != 1 || ev[0].Outcome != "success" || leaseAuditData(t, ev[0])["flush"] != flushFailed {
		t.Fatalf("stop run.pause rows %+v, want one success recording the failed flush", ev)
	}
	if !h.log.has("end") {
		t.Fatalf("calls %v, want the sandbox ended", h.log.snapshot())
	}

	// A runtime that cannot end the sandbox: the exit the flush saw still settles the pause, the failed sync apart.
	k := newStopFixture(t)
	k.sr.endErr = runner.ErrEndUnsupported
	k.sr.flushOut = exitedMark + "\n"
	if w := k.post(t, "pause", `{"stop":true}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "has stopped") {
		t.Fatalf("stop = %d %s, want 409 saying the agent stopped", w.Code, w.Body.String())
	}
	if ev := k.audit.eventsFor(k.run.ID, "run.pause"); len(ev) != 1 || leaseAuditData(t, ev[0])["error"] != "end_unsupported_after_flush" ||
		leaseAuditData(t, ev[0])["flush"] != flushFailed || k.ss.owing() {
		t.Fatalf("run.pause rows %+v owing %v, want end_unsupported_after_flush with flush failed and no record", ev, k.ss.owing())
	}
	if _, reason, owed := k.ss.row(); reason != types.PauseStopped || !owed {
		t.Fatalf("row %q owed %v, want stopped with its start owed", reason, owed)
	}
}
