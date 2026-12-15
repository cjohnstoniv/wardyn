// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// TestDecisionSinkEmitCloseRace: emit() must never send on a closed channel. If
// emit() checked closed, released the lock, then sent, a concurrent close()
// could close the channel between the check and the send and panic. The
// non-blocking send runs under s.mu, mutually exclusive with close()'s
// close(ch). Run under `go test -race`; a racy emit panics, crashing the test
// binary.
func TestDecisionSinkEmitCloseRace(t *testing.T) {
	log := decisionLog(egress.Request{Host: "x.test"}, egress.Allow, "policy:allowed")
	for iter := 0; iter < 50; iter++ {
		// out=nil: mirror is a no-op. The client is for close's last summary, which fails fast here.
		s := &decisionSink{ch: make(chan queuedDecision, 4), endpoint: "http://127.0.0.1:0", client: &http.Client{Timeout: time.Second}}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for range s.ch { // drain so close() can complete
			}
		}()

		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 50; j++ {
					s.emit(log) // must never panic on send-to-closed
				}
			}()
		}
		_ = s.close(context.Background()) // races the in-flight emits
		wg.Wait()
	}
}

func TestDecisionSinkPostsAndMirrors(t *testing.T) {
	var got atomic.Int32
	var lastAuth atomic.Value
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/internal/decisions") {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		lastAuth.Store(r.Header.Get("Authorization"))
		var d egress.DecisionLog
		_ = json.NewDecoder(r.Body).Decode(&d)
		got.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer cp.Close()

	buf := &bytes.Buffer{}
	s := newDecisionSink(cp.URL, newTokenSource("run-tok"), 16, cp.Client(), buf)

	log := decisionLog(egress.Request{RunID: uuid.New(), Host: "x.test", Method: "GET"}, egress.Allow, "policy:allowed")
	s.emit(log)

	// Stdout mirror is synchronous.
	if !strings.Contains(buf.String(), `"decision":"allow"`) {
		t.Fatalf("decision not mirrored to stdout: %q", buf.String())
	}

	// Drain async post.
	if err := s.close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got.Load() != 1 {
		t.Fatalf("posted %d decisions, want 1", got.Load())
	}
	if a, _ := lastAuth.Load().(string); a != "Bearer run-tok" {
		t.Fatalf("auth header = %q", a)
	}
}

func TestDecisionSinkDropsOnBackpressure(t *testing.T) {
	// A server that blocks forever fills the worker; emits beyond buffer drop.
	block := make(chan struct{})
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	defer cp.Close()
	defer close(block)

	buf := &bytes.Buffer{}
	s := newDecisionSink(cp.URL, newTokenSource("tok"), 2, cp.Client(), buf)

	// Emit far more than the buffer; the worker is stuck on the blocking POST.
	for i := 0; i < 100; i++ {
		s.emit(decisionLog(egress.Request{Host: "x.test"}, egress.Deny, "policy:denied"))
	}
	// Give the worker a moment to pull one item.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && s.droppedCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if s.droppedCount() == 0 {
		t.Fatalf("expected drops under backpressure, got 0")
	}
	// All 100 should be mirrored to stdout regardless of drops.
	if n := strings.Count(buf.String(), "\n"); n != 100 {
		t.Fatalf("mirrored lines = %d, want 100", n)
	}
}

// TestDecisionSinkReportsDroppedSummary locks down FIX #18: when decisions are
// dropped on backpressure, a synthetic egress.deny (rule_source egress:dropped-decisions-<n>) must
// reach the control plane BEFORE shutdown (piggybacked on the next flush) — not
// only surface as a shutdown-time counter.
func TestDecisionSinkReportsDroppedSummary(t *testing.T) {
	var summaries atomic.Int32
	var lastSource atomic.Value
	var released atomic.Bool
	block := make(chan struct{})
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d egress.DecisionLog
		_ = json.NewDecoder(r.Body).Decode(&d)
		if strings.HasPrefix(d.RuleSource, "egress:dropped-decisions-") {
			summaries.Add(1)
			lastSource.Store(d.RuleSource)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		// Real decision posts block until released so the buffer overflows.
		if !released.Load() {
			<-block
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer cp.Close()

	buf := &bytes.Buffer{}
	s := newDecisionSink(cp.URL, newTokenSource("tok"), 2, cp.Client(), buf)

	for i := 0; i < 200; i++ {
		s.emit(decisionLog(egress.Request{Host: "x.test"}, egress.Deny, "policy:denied"))
	}
	// Wait for drops to accrue while the worker is wedged on the blocking POST.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && s.droppedCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if s.droppedCount() == 0 {
		t.Fatal("expected drops under backpressure, got 0")
	}

	// Release the worker; it should piggyback a dropped-summary on the next flush.
	released.Store(true)
	close(block)

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && summaries.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if summaries.Load() == 0 {
		t.Fatal("no egress:dropped-decisions-<n> summary posted before shutdown")
	}
	if src, _ := lastSource.Load().(string); !strings.HasPrefix(src, "egress:dropped-decisions-") {
		t.Fatalf("summary rule_source = %q, want egress:dropped-decisions-<n>", src)
	}
	_ = s.close(context.Background())
}

func TestDecisionSinkEmitAfterCloseDoesNotPanic(t *testing.T) {
	buf := &bytes.Buffer{}
	s := newDecisionSink("http://127.0.0.1:0", newTokenSource("tok"), 4, &http.Client{Timeout: time.Second}, buf)
	if err := s.close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	// Must not panic on send-to-closed-channel; mirror still works.
	s.emit(decisionLog(egress.Request{Host: "x.test"}, egress.Deny, "policy:denied"))
	if !strings.Contains(buf.String(), "x.test") {
		t.Fatalf("post-close emit did not mirror")
	}
}

// TestDroppedSummary_FailedPostDoesNotBurnDelta proves the M4 fix: reportDropped
// advances *reported ONLY when the summary actually lands. A wedged control plane is
// the very cause of the drops, so a failed summary post must leave the delta pending
// (retried next tick/flush) instead of silently discarding the drop count.
func TestDroppedSummary_FailedPostDoesNotBurnDelta(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "cp wedged", http.StatusInternalServerError)
	}))
	defer down.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer up.Close()

	// post() itself must report delivery success/failure.
	sDown := newDecisionSink(down.URL, newTokenSource("tok"), 2, down.Client(), &bytes.Buffer{})
	defer func() { _ = sDown.close(context.Background()) }()
	if err := sDown.post(droppedSummaryLog(3)); err == nil {
		t.Fatal("post to a 500 control plane must return an error")
	}
	// Failed summary => delta NOT burned.
	sDown.dropped.Store(3)
	var reported uint64
	sDown.reportDropped(&reported)
	if reported != 0 {
		t.Fatalf("failed summary must not advance reported, got %d", reported)
	}

	sUp := newDecisionSink(up.URL, newTokenSource("tok"), 2, up.Client(), &bytes.Buffer{})
	defer func() { _ = sUp.close(context.Background()) }()
	if err := sUp.post(droppedSummaryLog(3)); err != nil {
		t.Fatalf("post to a healthy control plane must succeed, got %v", err)
	}
	// Delivered summary => delta advances.
	sUp.dropped.Store(3)
	var reported2 uint64
	sUp.reportDropped(&reported2)
	if reported2 != 3 {
		t.Fatalf("delivered summary must advance reported to 3, got %d", reported2)
	}
}

// both decision-log call sites hand maskDecisionBytes JSON, so the mask
// must know the JSON-escaped rendering of a secret, not just its raw bytes.
//
// json.Marshal escapes \n, \" and \\ inside any string and HTML-escapes & < >
// to \u0026 \u003c \u003e by default, so an ordinary special-character secret
// stops being byte-identical inside the marshalled body and a raw-value masker
// slides straight past it — into the proxy's stdout decision line (mirror) and
// the body of the /internal/decisions POST (post). The two sibling JSON sinks
// (recording upload, audit maskingRecorder) were fixed for exactly this with
// secretmask.JSONEscapedVariants; this lane's sink was not. A plain-ASCII
// secret masks correctly either way, which is why the gap survived.
func TestMaskDecisionBytesMasksJSONEscapedSecrets(t *testing.T) {
	for _, secret := range []string{
		"f125-amp&secret&value-01",   // & -> \u0026
		"f125-lt<gt>secret-value-2",  // < > -> \u003c \u003e
		"f125-nl\nsecret-value-0003", // newline -> \n
		"f125-plain-ascii-value-04",  // control: masked before this fix too
	} {
		procMask([]byte(secret))
		body, err := json.Marshal(decisionLog(
			egress.Request{Host: "x.test", Method: http.MethodGet, Path: "/x?k=" + secret},
			egress.Allow, "policy:allowed"))
		if err != nil {
			t.Fatalf("marshal decision log: %v", err)
		}
		// The secret AS IT APPEARS inside a JSON string — json.Marshal of the
		// value itself, minus the surrounding quotes.
		q, err := json.Marshal(secret)
		if err != nil {
			t.Fatalf("marshal secret: %v", err)
		}
		escaped := string(q[1 : len(q)-1])
		if !strings.Contains(string(body), escaped) {
			t.Fatalf("the marshalled decision log does not carry %q at all — the probe is asserting nothing", escaped)
		}
		masked := string(maskDecisionBytes(body))
		if strings.Contains(masked, escaped) {
			t.Errorf("secret %q survives maskDecisionBytes in its JSON-escaped form %q:\n%s", secret, escaped, masked)
		}
		if !strings.Contains(masked, "<secret-hidden>") {
			t.Errorf("secret %q left no redaction placeholder behind:\n%s", secret, masked)
		}
	}
}

// TestDecisionSinkCountsARefusedPostAsDropped pins the fix-up's fifth
// item: `_ = s.post(log)` discarded the error, so a decision the control plane
// REFUSED simply vanished — s.dropped never advanced and reportDropped never
// summarized it.
//
// That is not hypothetical: the control plane's MaxBytesReader 413s a decision
// body over maxJSONBody (internal/api/helpers.go), and an inspected request can
// produce one. The audit trail must say "N decisions were not individually
// recorded", not lose them silently.
func TestDecisionSinkCountsARefusedPostAsDropped(t *testing.T) {
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every post refused, exactly as an over-large decision body is.
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	defer cp.Close()

	s := newDecisionSink(cp.URL, newTokenSource("tok"), 8, cp.Client(), &bytes.Buffer{})
	s.emit(decisionLog(egress.Request{Host: "refused.test"}, egress.Allow, "policy:allowed"))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && s.droppedCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if s.droppedCount() == 0 {
		t.Fatal("a decision the control plane REFUSED was not counted as dropped: the audit trail loses " +
			"it entirely — no individual record, and nothing in the dropped summary either")
	}
	_ = s.close(context.Background())
}

// A decision emitted once the sink has closed is counted as dropped, and one counted while the worker posts
// its final summary is in none of the worker's summaries: close posts one more for those, so every drop is
// summarized.
func TestDecisionSinkSummarizesDropsCountedAfterItsLastReport(t *testing.T) {
	for _, giveUp := range []bool{false, true} {
		t.Run(fmt.Sprintf("close gives up waiting %v", giveUp), func(t *testing.T) {
			var summarized atomic.Int64
			inFirst, inSummary := make(chan struct{}), make(chan struct{})
			releaseFirst, releaseSummary := make(chan struct{}), make(chan struct{})
			var summaries atomic.Int32
			cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var d egress.DecisionLog
				_ = json.NewDecoder(r.Body).Decode(&d)
				if n, ok := strings.CutPrefix(d.RuleSource, "egress:dropped-decisions-"); ok {
					var k int64
					_, _ = fmt.Sscan(n, &k)
					if summaries.Add(1) == 1 {
						close(inSummary)
						<-releaseSummary
					}
					summarized.Add(k)
				} else {
					close(inFirst)
					<-releaseFirst
				}
				w.WriteHeader(http.StatusAccepted)
			}))
			defer cp.Close()
			s := newDecisionSink(cp.URL, newTokenSource("tok"), 4, cp.Client(), nil)
			s.emit(decisionLog(egress.Request{Host: "x.test"}, egress.Allow, "policy:allowed"))
			<-inFirst // the worker is posting the one queued decision
			ctx, cancel := context.WithCancel(context.Background())
			if giveUp {
				cancel() // close stops waiting at once; the worker goes on posting
			}
			defer cancel()
			closed := make(chan error, 1)
			go func() { closed <- s.close(ctx) }()
			for {
				s.mu.Lock()
				c := s.closed
				s.mu.Unlock()
				if c {
					break
				}
				time.Sleep(time.Millisecond)
			}
			s.emit(decisionLog(egress.Request{Host: "x.test"}, egress.Deny, "policy:denied")) // counted: the sink is closed
			close(releaseFirst)
			<-inSummary // the worker's final summary, of that one drop, is in flight
			// Counted after the worker's final summary read the count.
			s.emit(decisionLog(egress.Request{Host: "x.test"}, egress.Deny, "policy:denied"))
			close(releaseSummary)
			<-closed
			for deadline := time.Now().Add(5 * time.Second); summarized.Load() < 2 && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			if got := summarized.Load(); got != 2 {
				t.Fatalf("summarized %d dropped decisions, want 2: a drop counted after the worker's last summary went unreported", got)
			}
		})
	}
}

// blockedWriter is an output that takes nothing until release is closed.
type blockedWriter struct {
	release chan struct{}
	mu      sync.Mutex
	lines   int
}

func (w *blockedWriter) Write(p []byte) (int, error) {
	<-w.release
	w.mu.Lock()
	w.lines++
	w.mu.Unlock()
	return len(p), nil
}

func (w *blockedWriter) written() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lines
}

// An output that blocks does not hold up the sink: every decision is still queued for the control plane, the
// lines past the output's buffer are counted, and the rest are written once it takes them.
func TestDecisionSink_BlockedMirrorDoesNotStallEmit(t *testing.T) {
	prev := mirrorWait
	mirrorWait = 10 * time.Millisecond
	t.Cleanup(func() { mirrorWait = prev })
	const n = mirrorQueueLines + 40
	out := &blockedWriter{release: make(chan struct{})}
	s := &decisionSink{out: out, ch: make(chan queuedDecision, 2*n)}
	emitted := make(chan struct{})
	go func() {
		defer close(emitted)
		for i := range n {
			s.emit(hostLog(i))
		}
	}()
	select {
	case <-emitted:
	case <-time.After(10 * time.Second):
		t.Fatal("emit stayed behind the blocked output")
	}
	if len(s.ch) != n {
		t.Fatalf("%d decisions queued, want %d", len(s.ch), n)
	}
	dropped := int(s.mirrorDropped.Load())
	if dropped < 1 || dropped > 40 {
		t.Fatalf("%d mirrored lines dropped, want the few that found the buffer full", dropped)
	}
	close(out.release)
	for deadline := time.Now().Add(5 * time.Second); out.written() != n-dropped; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d lines written, want the %d that were not dropped", out.written(), n-dropped)
		}
	}
}
