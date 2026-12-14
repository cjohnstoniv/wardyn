// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// completionServer serves a run that is already FAILED, with no exit_code of its own (one an older writer ended).
// audit answers each read of the run.complete rows; reads counts them. /healthz answers a current version, which
// nothing may rely on.
func completionServer(t *testing.T, audit func(n int32, w http.ResponseWriter, r *http.Request), shape ...func(getN int32, r *types.AgentRun)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	return completionServerWithFailures(t, audit, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }, shape...)
}

// completionServerWithFailures also answers the failure-outcome audit reads that look for a failed run's reason.
func completionServerWithFailures(t *testing.T, audit func(n int32, w http.ResponseWriter, r *http.Request), failures func(w http.ResponseWriter, r *http.Request), shape ...func(getN int32, r *types.AgentRun)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	runID := uuid.New()
	var reads, gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "0.11.1"})
		case r.URL.Path == "/api/v1/runs/"+runID.String():
			run := types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: "the image could not be pulled"}
			n := gets.Add(1)
			for _, f := range shape {
				f(n, &run)
			}
			_ = json.NewEncoder(w).Encode(run)
		case r.URL.Path == "/api/v1/audit" && strings.Contains(r.URL.RawQuery, "run.complete"):
			audit(reads.Add(1), w, r)
		case r.URL.Path == "/api/v1/audit":
			failures(w, r)
		default:
			w.WriteHeader(http.StatusNotFound) // no event feed: run --wait keeps its poll
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &reads
}

// thenHold answers the first three reads of the completion rows with h and holds every later one until the window cuts
// it, so a test that waits out the window never depends on how many polls fit in it.
func thenHold(h func(int32, http.ResponseWriter, *http.Request)) func(int32, http.ResponseWriter, *http.Request) {
	return func(n int32, w http.ResponseWriter, r *http.Request) {
		if n <= 3 {
			h(n, w, r)
			return
		}
		<-r.Context().Done()
	}
}

func completionRow(data string) func(int32, http.ResponseWriter, *http.Request) {
	return func(_ int32, w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]types.AuditEvent{{Action: "run.complete", Data: json.RawMessage(data)}})
	}
}

func waitOnFailed(t *testing.T, srv *httptest.Server) (stderr string, ee *exitError, err error) {
	t.Helper()
	stderr, err = runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	errors.As(err, &ee)
	return stderr, ee, err
}

// A FAILED run an older writer ended has no exit_code, so the run.complete row is read until it lands, and its code is
// the exit. The server's version changes nothing.
func TestRunCmd_WaitKeepsReadingForADelayedCompletionRow(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second // the row lands well inside it
	srv, _ := completionServer(t, func(n int32, w http.ResponseWriter, r *http.Request) {
		if n < 5 {
			_, _ = w.Write([]byte("[]"))
			return
		}
		completionRow(`{"exit_code":3,"state":"FAILED"}`)(n, w, r)
	})
	if _, ee, err := waitOnFailed(t, srv); ee == nil || ee.code != 3 {
		t.Fatalf("err = %v, want exit 3, the task's code from the row that landed on read 5", err)
	}
}

// A server that pages the run.complete read (or ignores the filter) can hold the row on page two: the wait follows the
// truncation and reads the code there. A server that keeps saying truncated while a page adds nothing is not followed
// for ever.
func TestRunCmd_WaitFollowsATruncatedCompletionRead(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second
	var empty atomic.Int32
	srv, _ := completionServer(t, func(n int32, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Wardyn-Truncated", "true")
		switch r.URL.Query().Get("offset") {
		case "":
			_ = json.NewEncoder(w).Encode([]types.AuditEvent{{ID: uuid.New(), Action: "run.start", Data: json.RawMessage(`{}`)}})
		case "1":
			w.Header().Set("X-Wardyn-Truncated", "false")
			completionRow(`{"exit_code":7,"state":"FAILED"}`)(n, w, r)
		default:
			empty.Add(1)
			_, _ = w.Write([]byte("[]"))
		}
	})
	if _, ee, err := waitOnFailed(t, srv); ee == nil || ee.code != 7 {
		t.Fatalf("err = %v, want exit 7, the row on page two", err)
	}
	if empty.Load() != 0 {
		t.Errorf("%d reads past the last page", empty.Load())
	}
}

// A page that adds nothing ends the paging even when the server still says truncated: an empty page is one read per
// poll, and the poll ends as an absent row, not as an unreadable trail cut by the window.
func TestRunCmd_WaitStopsPagingWhenAPageAddsNothing(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 200 * time.Millisecond
	var first, later atomic.Int32
	srv, _ := completionServer(t, thenHold(func(_ int32, w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "" {
			first.Add(1)
		} else {
			later.Add(1)
		}
		w.Header().Set("X-Wardyn-Truncated", "true")
		_, _ = w.Write([]byte("[]"))
	}))
	_, ee, err := waitOnFailed(t, srv)
	if ee == nil || ee.code != 1 || !strings.Contains(err.Error(), "no terminal run.complete record arrived") {
		t.Fatalf("err = %v, want exit 1 with no terminal record once the window ends", err)
	}
	if first.Load() < 1 || later.Load() != 0 {
		t.Errorf("%d first-page and %d later-page reads, want the first page only (no paging on an empty page)", first.Load(), later.Load())
	}
}

// The same populated page served again is no progress: each poll reads the first page and one more, and the wait ends
// as an absent row, however long the server keeps saying truncated.
func TestRunCmd_WaitStopsPagingOnARepeatedPage(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 200 * time.Millisecond
	same := []types.AuditEvent{{ID: uuid.New(), Action: "run.complete", Data: json.RawMessage(`{"error":"probe failed"}`)}}
	var first, later atomic.Int32
	srv, _ := completionServer(t, func(n int32, w http.ResponseWriter, r *http.Request) {
		if n > 6 {
			<-r.Context().Done()
			return
		}
		if r.URL.Query().Get("offset") == "" {
			first.Add(1)
		} else {
			later.Add(1)
		}
		w.Header().Set("X-Wardyn-Truncated", "true")
		_ = json.NewEncoder(w).Encode(same)
	})
	_, ee, err := waitOnFailed(t, srv)
	if ee == nil || ee.code != 1 || !strings.Contains(err.Error(), "no terminal run.complete record arrived") {
		t.Fatalf("err = %v, want exit 1 with no terminal record once the window ends", err)
	}
	// Each poll reads the page and the repeat of it once; the poll the window cuts may have read only the first.
	if f, l := first.Load(), later.Load(); f < 1 || l > f || f-l > 1 {
		t.Errorf("%d first-page and %d later-page reads, want one repeated page per poll", f, l)
	}
}

// An exit read on an earlier page stands when a later page fails: the wait ends with that code.
func TestRunCmd_WaitKeepsAnExitWhenALaterPageFails(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second
	row := types.AuditEvent{ID: uuid.New(), Action: "run.complete", Data: json.RawMessage(`{"exit_code":7,"state":"FAILED"}`)}
	srv, reads := completionServer(t, func(_ int32, w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") != "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-Wardyn-Truncated", "true")
		_ = json.NewEncoder(w).Encode([]types.AuditEvent{row})
	})
	if _, ee, err := waitOnFailed(t, srv); ee == nil || ee.code != 7 {
		t.Fatalf("err = %v, want exit 7, the code read on page one", err)
	}
	if reads.Load() != 2 {
		t.Errorf("%d reads, want 2 (the wait ends on the first poll)", reads.Load())
	}
}

// A row with no exit on page one and a page two that fails is a read that is not complete: the wait reads again, and a
// genuine exit on page two of the retry is the task's code, not the weaker row's exit 1.
func TestRunCmd_WaitRetriesAfterAPageFailsBehindAWeakerRow(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second
	weak := types.AuditEvent{ID: uuid.New(), Action: "run.complete", Data: json.RawMessage(`{"state":"FAILED"}`)}
	real := types.AuditEvent{ID: uuid.New(), Action: "run.complete", Data: json.RawMessage(`{"exit_code":6,"state":"FAILED"}`)}
	var failed atomic.Bool
	srv, _ := completionServer(t, func(_ int32, w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "" {
			w.Header().Set("X-Wardyn-Truncated", "true")
			_ = json.NewEncoder(w).Encode([]types.AuditEvent{weak})
			return
		}
		if failed.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode([]types.AuditEvent{real})
	})
	if _, ee, err := waitOnFailed(t, srv); ee == nil || ee.code != 6 {
		t.Fatalf("err = %v, want exit 6, the code on page two of the retry", err)
	}
}

// The weaker row stays the answer when the window ends before a page two can be read.
func TestRunCmd_WaitKeepsAWeakerRowWhenTheWindowEnds(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 200 * time.Millisecond
	weak := types.AuditEvent{ID: uuid.New(), Action: "run.complete", Data: json.RawMessage(`{"state":"FAILED"}`)}
	srv, _ := completionServer(t, func(_ int32, w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "" {
			w.Header().Set("X-Wardyn-Truncated", "true")
			_ = json.NewEncoder(w).Encode([]types.AuditEvent{weak})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, ee, err := waitOnFailed(t, srv)
	if ee == nil || ee.code != 1 || !strings.Contains(err.Error(), "no agent exit code recorded") || strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("err = %v, want exit 1 for a row with no exit, not an unreadable trail", err)
	}
}

// advancingPages serves one-row pages by offset: row i is a run.start, the row at offset last is the completion row
// (with data), and every page but the last says truncated.
func advancingPages(last int, data string) func(int32, http.ResponseWriter, *http.Request) {
	return func(_ int32, w http.ResponseWriter, r *http.Request) {
		idx, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		id := uuid.UUID{1, byte(idx), byte(idx >> 8), byte(idx >> 16)}
		ev := types.AuditEvent{ID: id, Action: "run.start", Data: json.RawMessage(`{}`)}
		if idx == last {
			ev.Action, ev.Data = "run.complete", json.RawMessage(data)
		} else {
			w.Header().Set("X-Wardyn-Truncated", "true")
		}
		_ = json.NewEncoder(w).Encode([]types.AuditEvent{ev})
	}
}

// Pages that keep advancing are read until the exit turns up, however many there are.
func TestRunCmd_WaitReadsAdvancingPagesPastOneHundred(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 20 * time.Second
	srv, _ := completionServer(t, advancingPages(150, `{"exit_code":8,"state":"FAILED"}`))
	if _, ee, err := waitOnFailed(t, srv); ee == nil || ee.code != 8 {
		t.Fatalf("err = %v, want exit 8, the row on page 151", err)
	}
}

// A window that ends while the pages still advance leaves the trail unread, not "no terminal record arrived".
func TestRunCmd_WaitReportsAnUnfinishedPagingAsUnreadable(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 200 * time.Millisecond
	srv, _ := completionServer(t, advancingPages(1<<30, `{}`))
	_, ee, err := waitOnFailed(t, srv)
	if ee == nil || ee.code != 1 || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("err = %v, want exit 1 with the trail unread", err)
	}
}

// Each kind of run.complete evidence ends the wait as it should: a row that says the agent never started, or has no
// exit of its own, ends it at once; an absent row is read until the window ends; an unreadable trail is not reported as
// an absent row; and a genuine recorded code, 99 included, is the task's own.
func TestRunCmd_WaitClassifiesTheCompletionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		audit    func(int32, http.ResponseWriter, *http.Request)
		wantExit int
		wantIn   string // in the error
		atOnce   bool   // ends at the first read, however long the window
	}{
		{"the agent never started", completionRow(`{"exec_started":false,"error":"the exec never started"}`), 1, "the agent never started", true},
		{"a launch failure's own row", completionRow(`{"exec_started":false,"state":"FAILED"}`), 1, "the agent never started", true},
		{"a row with no exit", completionRow(`{"state":"FAILED"}`), 1, "no agent exit code recorded;", true},
		{"a driver's negative stand-in", completionRow(`{"exit_code":-1,"state":"FAILED"}`), 1, "no agent exit code recorded;", true},
		{"a lost kernel policy", completionRow(`{"exit_code":99,"state":"FAILED","reason":"kernel_enforce_lost"}`), 1, "no agent exit code recorded;", true},
		{"a kernel policy that could not be confirmed", completionRow(`{"exit_code":99,"state":"FAILED","reason":"kernel_enforce_unknown"}`), 1, "no agent exit code recorded;", true},
		{"an untagged 99 the server did not confirm", completionRow(`{"exit_code":99,"state":"FAILED"}`), 99, "exit code 99 (the server did not confirm it as the agent's own)", true},
		{"a diagnostic row and nothing else", thenHold(completionRow(`{"error":"Wait agent exec: probe failed"}`)), 1, "no terminal run.complete record arrived", false},
		{"a watcher panic row and nothing else", thenHold(completionRow(`{"panic":"driver bug"}`)), 1, "no terminal run.complete record arrived", false},
		{"a payload that does not decode", completionRow(`{"exit_code":"3"}`), 1, "could not be read", false},
		{"no row", thenHold(func(_ int32, w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }), 1, "no terminal run.complete record arrived", false},
		{"an unreadable trail", func(_ int32, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, 1, "could not be read", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setWaitPollInterval(t, time.Millisecond)
			completionWait = 300 * time.Millisecond
			srv, reads := completionServer(t, tc.audit)
			stderr, ee, err := waitOnFailed(t, srv)
			if ee == nil || ee.code != tc.wantExit || !strings.Contains(err.Error(), tc.wantIn) {
				t.Fatalf("err = %v, want exit %d containing %q", err, tc.wantExit, tc.wantIn)
			}
			if tc.wantExit == 1 && strings.Contains(stderr+err.Error(), "agent exit code -1") {
				t.Errorf("a stand-in was reported as the agent's code: %s %v", stderr, err)
			}
			if tc.atOnce != (reads.Load() == 1) {
				t.Errorf("%d reads of the completion rows; ends at the first read = %v, want %v", reads.Load(), reads.Load() == 1, tc.atOnce)
			}
		})
	}
}

// One completion window bounds every read, the first included: an audit response held past it does not run the wait
// to its own, much later, deadline.
func TestRunCmd_WaitCutsAHeldAuditReadAtTheCompletionWindow(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 100 * time.Millisecond
	srv, _ := completionServer(t, func(_ int32, _ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	})
	start := time.Now()
	_, ee, err := waitOnFailed(t, srv) // --timeout is 30 minutes
	if ee == nil || ee.code != 1 || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("err = %v, want exit 1 saying the trail could not be read", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s, want the held read cut near the %s window", d, completionWait)
	}
}

// A run's own exit_code is the exit, with no audit read at all.
func TestRunCmd_WaitReadsTheRunsOwnExitCode(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second
	runID, three := uuid.New(), 3
	var audits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
		case r.URL.Path == "/api/v1/runs/"+runID.String():
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunFailed, ExitCode: &three})
		case strings.HasPrefix(r.URL.Path, "/api/v1/audit"):
			if strings.Contains(r.URL.RawQuery, "run.complete") {
				audits.Add(1)
			}
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	_, ee, err := waitOnFailed(t, srv)
	if ee == nil || ee.code != 3 || audits.Load() != 0 {
		t.Fatalf("err = %v, completion-row reads %d; want exit 3 from the run's exit_code with no read", err, audits.Load())
	}
}

// A create or dispatch failure from a server that predates the exec_started:false row writes no run.complete row and
// nothing on the run proves its agent never started, so it waits the bounded window whatever its record shows, then
// exits 1 naming the missing row; it never says the agent never started. A legacy-shaped run, with an empty exec id and a real exit that lands later, reports that code.
func TestRunCmd_WaitDoesNotJudgeTheAgentFromTheRunRecord(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 300 * time.Millisecond
	task := func(_ int32, r *types.AgentRun) { r.Task = "fix the build" } // no agent exec id
	t.Run("a dispatch failure waits the window", func(t *testing.T) {
		srv, reads := completionServer(t, thenHold(func(_ int32, w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }), task)
		_, ee, err := waitOnFailed(t, srv)
		if ee == nil || ee.code != 1 || !strings.Contains(err.Error(), "no terminal run.complete record arrived") || strings.Contains(err.Error(), "never started") {
			t.Fatalf("err = %v, want exit 1 saying no completion record arrived, and not that the agent never started", err)
		}
		if reads.Load() < 3 {
			t.Errorf("%d reads of the completion rows, want it to read through the window", reads.Load())
		}
	})
	t.Run("an empty exec id and a real delayed exit", func(t *testing.T) {
		completionWait = 10 * time.Second
		srv, _ := completionServer(t, func(n int32, w http.ResponseWriter, r *http.Request) {
			if n < 3 {
				_, _ = w.Write([]byte("[]"))
				return
			}
			completionRow(`{"exit_code":4,"state":"FAILED"}`)(n, w, r)
		}, task)
		if _, ee, err := waitOnFailed(t, srv); ee == nil || ee.code != 4 {
			t.Fatalf("err = %v, want exit 4, the code the late row carried", err)
		}
	})
}

// A run whose hint says the agent started and its exec id could not be persisted was stopped with no watcher, so no
// row will come: the evidence is read once, and the run ends with no exit, neither waiting nor saying the agent never
// started. A row that does exist still wins.
func TestRunCmd_WaitEndsForARunWhoseTrackingWasLost(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second
	lost := func(_ int32, r *types.AgentRun) {
		r.Task = "fix the build"
		r.FailureHint = "the agent started but its exec id could not be persisted, so the run could not be tracked"
	}
	srv, reads := completionServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }, lost)
	_, ee, err := waitOnFailed(t, srv)
	if ee == nil || ee.code != 1 || strings.Contains(err.Error(), "never started") || strings.Contains(err.Error(), "no terminal run.complete record arrived") {
		t.Fatalf("err = %v, want exit 1 with no agent exit code, neither never started nor a missing record", err)
	}
	if reads.Load() != 1 {
		t.Errorf("%d reads of the completion rows, want one", reads.Load())
	}
	srv, _ = completionServer(t, completionRow(`{"exit_code":7,"state":"FAILED"}`), lost)
	if _, ee, err := waitOnFailed(t, srv); ee == nil || ee.code != 7 {
		t.Fatalf("err = %v, want exit 7 from the row that exists", err)
	}
}

// A diagnostic run.complete row (a probe failure, a watcher panic) is written without ending the run, so it is not an
// answer: the wait reads on, and the real exit that follows inside the window is the code.
func TestRunCmd_WaitReadsPastADiagnosticRow(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second
	srv, _ := completionServer(t, func(n int32, w http.ResponseWriter, r *http.Request) {
		if n < 4 {
			completionRow(`{"error":"Wait agent exec: probe failed"}`)(n, w, r)
			return
		}
		completionRow(`{"exit_code":5,"state":"FAILED"}`)(n, w, r)
	})
	if _, ee, err := waitOnFailed(t, srv); ee == nil || ee.code != 5 {
		t.Fatalf("err = %v, want exit 5, the real exit that followed the diagnostic row", err)
	}
}

// The server commits FAILED before it stamps the hint, so the first snapshot of the run has none. The run is read again
// while the wait runs: a hint stamped late is the reason printed after a wait that used the whole window, and a
// tracking-lost hint stamped late ends the wait as soon as it is seen.
func TestRunCmd_WaitSeesAHintStampedAfterTheFailedState(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	late := func(n int32, r *types.AgentRun) {
		if n < 2 {
			r.FailureHint = ""
		}
	}
	t.Run("the reason is printed after the window is used up", func(t *testing.T) {
		completionWait = 200 * time.Millisecond
		srv, _ := completionServer(t, thenHold(func(_ int32, w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }), late)
		stderr, ee, err := waitOnFailed(t, srv)
		if ee == nil || ee.code != 1 || !strings.Contains(stderr, "reason: the image could not be pulled") {
			t.Fatalf("err = %v, stderr:\n%s\nwant the late hint printed as the reason", err, stderr)
		}
	})
	t.Run("a tracking-lost hint ends the wait early", func(t *testing.T) {
		completionWait = 20 * time.Second
		lostLate := func(n int32, r *types.AgentRun) {
			r.FailureHint = ""
			if n >= 2 {
				r.FailureHint = "the agent started but its exec id could not be persisted, so the run could not be tracked"
			}
		}
		srv, _ := completionServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }, lostLate)
		start := time.Now()
		_, ee, err := waitOnFailed(t, srv)
		if ee == nil || ee.code != 1 || strings.Contains(err.Error(), "never started") || strings.Contains(err.Error(), "arrived") {
			t.Fatalf("err = %v, want exit 1 with no agent exit code, neither never started nor a missing record", err)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("took %s, want the late hint to end the wait long before the window", d)
		}
	})
}

// A hint on the snapshot the wait was given ends it at once, whatever the next read of the run does: that read can stall
// to the end of the window.
func TestRunCmd_WaitHonoursTheHintItWasGivenBeforeReadingTheRunAgain(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 20 * time.Second
	release := make(chan struct{})
	var auditSeen atomic.Bool
	hint := func(_ int32, r *types.AgentRun) {
		r.FailureHint = "the agent started but its exec id could not be persisted, so the run could not be tracked"
		if auditSeen.Load() {
			<-release // the read of the run made after the first audit read stalls
		}
	}
	srv, _ := completionServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		auditSeen.Store(true)
		_, _ = w.Write([]byte("[]"))
	}, hint)
	t.Cleanup(func() { close(release) }) // runs before the server closes
	start := time.Now()
	_, ee, err := waitOnFailed(t, srv)
	if ee == nil || ee.code != 1 || strings.Contains(err.Error(), "never started") || strings.Contains(err.Error(), "arrived") {
		t.Fatalf("err = %v, want exit 1 with no agent exit code, neither never started nor a missing record", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s, want the hint already seen to end the wait without waiting on the next read of the run", d)
	}
}

// With no hint on the run, its reason is only reachable in the audit trail, after the completion window is used up: the
// lookup has a budget of its own, and the user's --timeout still bounds it.
func TestRunCmd_WaitReasonLookupHasItsOwnBudgetBoundedByTimeout(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	noHint := func(_ int32, r *types.AgentRun) { r.FailureHint = "" }
	noRow := thenHold(func(_ int32, w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) })
	t.Run("found after the window", func(t *testing.T) {
		completionWait = 200 * time.Millisecond
		failure := func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode([]types.AuditEvent{{Action: "Create sandbox", Outcome: "failure", Data: json.RawMessage(`{"error":"pull failed"}`)}})
		}
		srv, _ := completionServerWithFailures(t, noRow, failure, noHint)
		stderr, ee, err := waitOnFailed(t, srv)
		if ee == nil || ee.code != 1 || !strings.Contains(stderr, "reason: Create sandbox: pull failed") {
			t.Fatalf("err = %v, stderr:\n%s\nwant the reason read after the window", err, stderr)
		}
	})
	t.Run("a held read ends at --timeout", func(t *testing.T) {
		completionWait = 100 * time.Millisecond
		old := reasonBudget
		reasonBudget = 30 * time.Second
		t.Cleanup(func() { reasonBudget = old })
		held := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
		srv, _ := completionServerWithFailures(t, noRow, held, noHint)
		start := time.Now()
		stderr, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait", "--timeout", "1s")
		var ee *exitError
		if !errors.As(err, &ee) || ee.code != 1 || strings.Contains(stderr, "reason:") {
			t.Fatalf("err = %v, stderr:\n%s\nwant exit 1 and no reason", err, stderr)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("took %s, want the held reason read cut at --timeout (1s), not the reason budget", d)
		}
	})
}

// exitOf reads the run again while the completion row is absent. A read that carries a hint and no exit code is taken
// as the run (the server stamps the hint after it commits FAILED), and a read that carries neither never replaces a
// hint the wait already holds. The completion listing is empty until a read of the run has been answered, then carries a
// terminal row, so the wait ends only after the re-read it is checking; the deadline is a guard against a hang.
func TestExitOf_ARereadWithAHintAndNoExitIsKeptAndOneWithNeitherIsNot(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	runID := uuid.New()
	const hint = "the image could not be pulled"
	for _, tc := range []struct {
		name     string
		snapshot string // the hint on the run exitOf is given
		reread   string // the hint on every later read of the run
		want     string
	}{
		{"a hint stamped after the snapshot is adopted", "", hint, hint},
		{"a read with no hint leaves the hint held", hint, "", hint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var runReads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/audit" {
					if runReads.Load() == 0 {
						_, _ = w.Write([]byte("[]"))
						return
					}
					completionRow(`{"exit_code":3,"state":"FAILED"}`)(0, w, r)
					return
				}
				runReads.Add(1) // counted before the answer leaves, so the next completion read cannot beat it
				_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: tc.reread})
			}))
			t.Cleanup(srv.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			snapshot := types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: tc.snapshot}
			code, kind, run := exitOf(ctx, &sdk.Client{BaseURL: srv.URL}, runID, snapshot)
			if runReads.Load() == 0 {
				t.Fatal("the run was never read again")
			}
			if code != 3 || kind != completionCode || run.ExitCode != nil || run.FailureHint != tc.want {
				t.Errorf("exitOf = code %d, kind %v, exit %v, hint %q; want 3, the row's code, no exit on the run, hint %q", code, kind, run.ExitCode, run.FailureHint, tc.want)
			}
		})
	}
}
