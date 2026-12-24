// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestEventSink_RefreshesTokenOn401: the host sensor's bearer token has a fixed
// ~1h ceiling, so a token minted once at boot and reused forever would make
// every POST to /api/v1/internal/groundtruth 401 after expiry, and the second
// audit stream would silently die with no recovery.
//
// Red-first contract: the sink must, on a 401, re-fetch the token from its
// configured token source and retry the POST once. We stand up an httptest
// server that 401s any request bearing the stale boot token and 200s once the
// refreshed token arrives, then assert the batch is ultimately accepted (posted)
// and not counted as a drop.
func TestEventSink_RefreshesTokenOn401(t *testing.T) {
	const staleToken = "stale-boot-token"
	const freshToken = "fresh-rotated-token"

	var (
		mu         sync.Mutex
		got401     int
		got200     int
		refreshCnt atomic.Int64
		seenTokens []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seenTokens = append(seenTokens, auth)
		mu.Unlock()
		// The stale boot token is no longer valid: reject like an expired aud token.
		if auth != "Bearer "+freshToken {
			mu.Lock()
			got401++
			mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// Drain the body so the batch is "accepted".
		var b groundtruthBatch
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		got200++
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	// tokenSource hands back the stale token first; a refresh re-mints to fresh.
	current := staleToken
	var srcMu sync.Mutex
	tokenSource := func() (string, error) {
		srcMu.Lock()
		defer srcMu.Unlock()
		refreshCnt.Add(1)
		// On the 2nd+ call (the refresh after a 401), return the rotated token.
		if refreshCnt.Load() >= 2 {
			current = freshToken
		}
		return current, nil
	}

	sink := newEventSinkWithSource(srv.URL+hostIngestPath, tokenSource, 16, 8, 50*time.Millisecond, srv.Client())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sink.close(ctx)
	})

	sink.emit(types.AuditEvent{Action: "kernel.process.exec", Outcome: "success"})

	// Wait for the batch to be accepted after a refresh+retry.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sink.postedCount() >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if sink.postedCount() < 1 {
		t.Fatalf("batch was never accepted: posted=%d dropped=%d (sink did not refresh token on 401)", sink.postedCount(), sink.droppedCount())
	}
	mu.Lock()
	saw401 := got401
	saw200 := got200
	mu.Unlock()
	if saw401 == 0 {
		t.Errorf("expected at least one 401 with the stale token, got none")
	}
	if saw200 == 0 {
		t.Errorf("expected the retried POST to succeed with the refreshed token, got none")
	}
	if refreshCnt.Load() < 2 {
		t.Errorf("token source should have been re-invoked to refresh after 401; calls=%d", refreshCnt.Load())
	}
}

// TestEventSink_RetriesTransientStatusKeepsBatch pins that a status that asks for
// a retry (a transient 502, a 408, a 429) does not permanently drop the batch — that would silently
// lose kernel events on a stream billed as tamper-proof. A 502 means "retry
// the batch": assert the batch is kept and delivered once the transient
// failure clears, not dropped after the first bad status.
func TestEventSink_RetriesTransientStatusKeepsBatch(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusRequestTimeout, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) { testRetriesTransientStatus(t, status) })
	}
}

func testRetriesTransientStatus(t *testing.T, status int) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(status)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	sink := newEventSink(srv.URL, "tok", 16, 8, 50*time.Millisecond, srv.Client())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sink.close(ctx)
	})

	sink.emit(types.AuditEvent{Action: "kernel.process.exec", Outcome: "success"})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sink.postedCount() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sink.postedCount() < 1 {
		t.Fatalf("batch dropped on a transient refusal instead of retried: posted=%d dropped=%d calls=%d", sink.postedCount(), sink.droppedCount(), calls.Load())
	}
	if sink.droppedCount() != 0 {
		t.Errorf("batch should not be counted as dropped after a successful retry: dropped=%d", sink.droppedCount())
	}
	if calls.Load() < 2 {
		t.Errorf("expected at least 2 attempts (the refusal, then 202), got %d", calls.Load())
	}
}

// TestEventSink_StaticTokenStillWorks ensures the default (no-rotation) path is
// preserved: a sink built from a constant token still posts successfully and a
// genuine, persistent 401 is counted as a drop rather than retried forever.
func TestEventSink_StaticTokenStillWorks(t *testing.T) {
	const tok = "good-token"
	var got200 atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		got200.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	sink := newEventSink(srv.URL, tok, 16, 8, 50*time.Millisecond, srv.Client())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sink.close(ctx)
	})

	sink.emit(types.AuditEvent{Action: "kernel.process.exec", Outcome: "success"})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sink.postedCount() >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if sink.postedCount() < 1 {
		t.Fatalf("static-token sink failed to post: posted=%d dropped=%d", sink.postedCount(), sink.droppedCount())
	}
	if got200.Load() == 0 {
		t.Errorf("expected server to accept the static-token POST")
	}
}

// TestEventSink_Persistent401Drops verifies we do not retry indefinitely: if a
// refresh still yields an unauthorized token, the batch is counted as dropped
// exactly once (visible gap), not silently lost or infinitely retried.
func TestEventSink_Persistent401Drops(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized) // always reject
	}))
	defer srv.Close()

	refreshes := 0
	src := func() (string, error) {
		refreshes++
		return "never-valid", nil
	}
	sink := newEventSinkWithSource(srv.URL+hostIngestPath, src, 16, 8, 50*time.Millisecond, srv.Client())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sink.close(ctx)
	})

	sink.emit(types.AuditEvent{Action: "kernel.process.exec", Outcome: "success"})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sink.droppedCount() >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if sink.droppedCount() < 1 {
		t.Fatalf("persistent 401 should be counted as a drop; dropped=%d posted=%d", sink.droppedCount(), sink.postedCount())
	}
	if sink.postedCount() != 0 {
		t.Errorf("nothing should have posted against an always-401 server; posted=%d", sink.postedCount())
	}
}

// Only the control plane's 202 is a delivery: any other 2xx is retried, then counted as dropped.
func TestEventSink_OtherSuccessCodesAreNotDeliveries(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNoContent} {
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(status)
		}))
		sink := newEventSink(srv.URL, "tok", 1, 1, time.Hour, srv.Client())
		sink.post([]types.AuditEvent{{Action: "kernel.process.exec"}})
		if sink.postedCount() != 0 || sink.droppedCount() != 1 || calls.Load() != maxPostAttempts {
			t.Errorf("%d: posted=%d dropped=%d calls=%d, want 0, 1 and %d", status, sink.postedCount(), sink.droppedCount(), calls.Load(), maxPostAttempts)
		}
		sink.close(context.Background())
		srv.Close()
	}
}

// A control plane that is down until the time its Retry-After gave gets the batch then: the attempts are not used up
// before it.
func TestEventSink_WaitsForRetryAfter(t *testing.T) {
	var mu sync.Mutex
	var up time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if up.IsZero() {
			up = time.Now().Add(time.Second)
		}
		if time.Now().Before(up) {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	sink := newEventSink(srv.URL, "tok", 1, 1, time.Hour, srv.Client())
	defer sink.close(context.Background())
	sink.post([]types.AuditEvent{{Action: "kernel.process.exec"}})
	if sink.postedCount() != 1 || sink.droppedCount() != 0 {
		t.Errorf("posted=%d dropped=%d, want 1 and 0", sink.postedCount(), sink.droppedCount())
	}
}

// When the shutdown budget ends, the post or wait in progress stops with it, and the last line counts every event as
// posted, dropped (refused) or unconfirmed.
func TestEventSink_CloseCountsWhatWasNotConfirmed(t *testing.T) {
	for name, third := range map[string]func(http.ResponseWriter, *http.Request){
		"post in progress": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"waiting to retry": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusServiceUnavailable)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int64
			reached := make(chan struct{}, 16)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch calls.Add(1) {
				case 1:
					w.WriteHeader(http.StatusAccepted)
				case 2:
					w.WriteHeader(http.StatusBadRequest)
				default:
					reached <- struct{}{}
					third(w, r)
				}
			}))
			defer func() { srv.CloseClientConnections(); srv.Close() }()
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(prev)
			sink := newEventSink(srv.URL, "tok", 8, 1, time.Hour, srv.Client())
			for range 5 {
				sink.emit(types.AuditEvent{Action: "kernel.process.exec"})
			}
			<-reached
			spent, cancel := context.WithCancel(context.Background())
			cancel()
			sink.close(spent)
			if out := buf.String(); !strings.Contains(out, "shutdown\" posted=1 dropped=1 unconfirmed=3") {
				t.Errorf("the last line does not count 1 posted, 1 dropped and 3 unconfirmed:\n%s", out)
			}
		})
	}
}

// TestEventSink_ConcurrentEmitDuringCloseNoPanic pins the groundtruth latch: if
// emit() read `closed` and then sent on s.ch as two separate steps, close()
// closing the channel in that gap would make emit send on a closed channel ->
// panic, crashing wardyn-tetragon-ingest on shutdown. emit holds the lock across
// the send. Run under -race; reaching the end without a panic is the assertion.
func TestEventSink_ConcurrentEmitDuringCloseNoPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)
	src := func() (string, error) { return "tok", nil }
	sink := newEventSinkWithSource(srv.URL+hostIngestPath, src, 4, 2, time.Millisecond, srv.Client())

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				sink.emit(types.AuditEvent{Action: "kernel.process.exec"})
			}
		}()
	}
	// Close CONCURRENTLY with the in-flight emits — the send-on-closed race window.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sink.close(ctx)
	wg.Wait()
}

// A heartbeat-only batch the control plane refuses raises dropped_total and neither kernel event
// count: /healthz reads a rise in observed_total plus dropped_unmapped as kernel events still
// arriving, so a lost heartbeat must not move those two. The beat is built as main's heartbeat loop
// builds it.
func TestEventSink_LostHeartbeatRaisesOnlyDroppedTotal(t *testing.T) {
	var (
		calls atomic.Int64
		mu    sync.Mutex
		beats []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest) // the first heartbeat-only batch is refused
			return
		}
		var b struct {
			Events []struct {
				Data map[string]any `json:"data"`
			} `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		for _, ev := range b.Events {
			beats = append(beats, ev.Data)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	sink := newEventSink(srv.URL, "tok", 16, 1, 10*time.Millisecond, srv.Client())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sink.close(ctx)
	})
	mapper := &gatedMapper{inner: groundtruth.NewMapper(nil)}
	beat := func() {
		sink.emit(heartbeatFor("node-a", sink, mapper.droppedUnmappedCount()))
	}

	beat()
	for deadline := time.Now().Add(2 * time.Second); sink.droppedCount() < 1 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if sink.droppedCount() != 1 {
		t.Fatalf("dropped = %d after the refused heartbeat batch, want 1", sink.droppedCount())
	}
	beat()
	for deadline := time.Now().Add(2 * time.Second); sink.postedCount() < 1 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(beats) != 1 {
		t.Fatalf("accepted heartbeats = %d, want 1", len(beats))
	}
	num := func(k string) float64 { v, _ := beats[0][k].(float64); return v } // dropped_unmapped is omitted at 0
	if num("dropped_total") != 1 || num("observed_total") != 0 || num("dropped_unmapped") != 0 {
		t.Fatalf("the next heartbeat carries dropped_total %v, observed_total %v, dropped_unmapped %v; want 1, 0, 0",
			num("dropped_total"), num("observed_total"), num("dropped_unmapped"))
	}
}

// emit says whether it queued the row: a full buffer and a closed sink both refuse, and the full one counts the drop.
func TestEventSinkEmitReportsWhetherQueued(t *testing.T) {
	s := &eventSink{ch: make(chan types.AuditEvent, 1)}
	if !s.emit(types.AuditEvent{}) {
		t.Fatal("an empty buffer refused a row")
	}
	if s.emit(types.AuditEvent{}) || s.droppedCount() != 1 {
		t.Fatalf("a full buffer: queued or dropped %d, want a refusal and one drop", s.droppedCount())
	}
	s.closed = true
	if s.emit(types.AuditEvent{}) {
		t.Fatal("a closed sink queued a row")
	}
}

// A coverage row the sink refuses is written again by its caller, so it is not counted as a dropped event.
func TestEventSinkEmitCoverageDoesNotCountADrop(t *testing.T) {
	s := &eventSink{ch: make(chan types.AuditEvent, 1)}
	if !s.emitCoverage(types.AuditEvent{}) {
		t.Fatal("an empty buffer refused a coverage row")
	}
	if s.emitCoverage(types.AuditEvent{}) || s.droppedCount() != 0 {
		t.Fatalf("a full buffer: queued or dropped %d, want a refusal and no drop", s.droppedCount())
	}
	if s.emit(types.AuditEvent{}) || s.droppedCount() != 1 {
		t.Fatalf("an event on the same full buffer: dropped %d, want 1", s.droppedCount())
	}
}

// A blind run's bypass row whose batch the control plane refused is written again by the next resend, and
// reaches the control plane once it answers.
func TestBlindRowsResentAfterADroppedBatch(t *testing.T) {
	var up atomic.Bool
	var got atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			Events []types.AuditEvent `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, ev := range body.Events {
			if ev.Action == groundtruth.ActionSensorBlind {
				got.Add(1)
			}
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	sink := newEventSinkWithSource(srv.URL+hostIngestPath, func() (string, error) { return "tok", nil }, 16, 8, 20*time.Millisecond, srv.Client())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sink.close(ctx)
	})
	blind := &blindRows{}
	sink.onDropped = blind.batchDropped
	sink.emit(groundtruth.BlindEvent(uuid.New(), ""))
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	waitFor("the refused batch's drop", func() bool { blind.mu.Lock(); defer blind.mu.Unlock(); return len(blind.dropped) == 1 })
	up.Store(true)
	blind.resend(sink.emit)
	waitFor("the bypass row to reach the control plane", func() bool { return got.Load() == 1 })
}
