// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/retryafter"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// errCANotReady marks a CA file that is missing or empty: on Kubernetes wardynd
// patches the CA into the sensor's Secret after the sensor can already be
// running, so this is the state at first install, not a misconfiguration.
var errCANotReady = errors.New("control-plane CA not present yet")

const (
	// caWaitBound is how long the ingest waits for the CA before it gives up
	// and exits, so a Secret nothing ever fills stays a visible crash.
	caWaitBound = 10 * time.Minute
	caWaitFirst = time.Second
	caWaitMax   = 15 * time.Second
)

// waitPause waits d, or reports false when ctx ends first.
func waitPause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// waitForClient builds the control-plane client, retrying with a doubling pause
// (capped at caWaitMax) while the only fault is a CA that is not there yet. It
// logs once when it starts waiting and once when it stops, never per attempt,
// and fails on any other error at once or after bound of waiting. pause reports
// false when the process is stopping.
func waitForClient(ctx context.Context, build func() (*http.Client, error), bound time.Duration,
	pause func(context.Context, time.Duration) bool) (*http.Client, error) {
	var waited time.Duration
	delay := caWaitFirst
	logged := false
	for {
		c, err := build()
		if err == nil {
			if logged {
				slog.Info("wardyn-tetragon-ingest: control-plane CA present; continuing", slog.Duration("waited", waited))
			}
			return c, nil
		}
		if !errors.Is(err, errCANotReady) {
			return nil, err
		}
		if waited >= bound {
			return nil, fmt.Errorf("gave up after waiting %s: %w", waited, err)
		}
		if !logged {
			slog.Info("wardyn-tetragon-ingest: waiting for wardynd to publish the control-plane CA",
				slog.String("reason", err.Error()), slog.Duration("give_up_after", bound))
			logged = true
		}
		if !pause(ctx, delay) {
			return nil, ctx.Err()
		}
		waited += delay
		delay = min(delay*2, caWaitMax)
	}
}

// stoppedDuringWait reports whether err is the process being told to stop while waitForClient
// waited: a normal shutdown, not a refusal to start.
func stoppedDuringWait(ctx context.Context, err error) bool {
	return err != nil && errors.Is(err, context.Canceled) && ctx.Err() != nil
}

// controlPlaneClient is the ingest's end of wardynd's internal TLS hop
// (internal/hoptls), under the proxy's rule: http:// only to a loopback host,
// and https:// trusts wardynd's internal CA alone — never the system roots.
// The bearer is audit-write-only, so what a plaintext hop would expose is
// integrity: a captured token forges ground-truth events until it rotates.
// caFile is the CA certificate wardynd writes beside
// WARDYN_GROUNDTRUTH_TOKEN_FILE. ponytail: read once, once present; a CA rotation
// (replace-at-boot, years apart) needs an ingest restart.
func controlPlaneClient(controlURL, caFile string) (*http.Client, error) {
	if err := hoptls.CheckURL(controlURL); err != nil {
		return nil, err
	}
	var caPEM []byte
	if u, _ := url.Parse(strings.TrimSpace(controlURL)); strings.EqualFold(u.Scheme, "https") {
		if caFile == "" {
			return nil, errors.New("an https control-plane URL needs wardynd's internal CA: set -control-plane-ca-file / WARDYN_CONTROL_PLANE_CA_FILE " +
				"(wardynd writes control-plane-ca.pem beside WARDYN_GROUNDTRUTH_TOKEN_FILE)")
		}
		b, err := os.ReadFile(caFile)
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s does not exist", errCANotReady, caFile)
		}
		if err != nil {
			return nil, fmt.Errorf("read control-plane CA: %w", err)
		}
		if len(bytes.TrimSpace(b)) == 0 {
			return nil, fmt.Errorf("%w: %s is empty", errCANotReady, caFile)
		}
		caPEM = b
	}
	cfg, err := hoptls.ClientConfig(string(caPEM))
	if err != nil {
		return nil, err
	}
	// Proxy cleared: Clone keeps ProxyFromEnvironment, and the bearer has no
	// business on a forward proxy's wire.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig = cfg
	return &http.Client{Timeout: 10 * time.Second, Transport: tr}, nil
}

// tokenSource yields the current host-sensor bearer token. It is an injectable
// seam so the refresh-on-401 path is testable and so the token can be re-read or
// re-minted on demand instead of being frozen at boot.
//
// Process-environment tokens cannot refresh after exec. Use
// WARDYN_GROUNDTRUTH_TOKEN_FILE for a sensor that must survive the ~1h TTL;
// persistent 401s count as drops after one refresh attempt.
type tokenSource func() (string, error)

// eventSink batches kernel AuditEvents and POSTs them to the control plane's
// POST /api/v1/internal/groundtruth endpoint with the host-sensor bearer token.
// It mirrors internal/egress/proxy.decisionSink: posting is asynchronous and
// buffered; on backpressure (full buffer) events are DROPPED and a counter is
// incremented rather than blocking the tail loop. A dropped ground-truth event
// is a known, counted gap — never a silent one.
type eventSink struct {
	endpoint string
	// token is the cached current bearer; it is refreshed via tokenSrc on 401.
	token  atomic.Value // string
	tokSrc tokenSource
	client *http.Client

	ch       chan types.AuditEvent
	dropped  atomic.Uint64
	posted   atomic.Uint64
	observed atomic.Uint64
	// skipped counts the export bytes the tail did not read: what the file already held at the first open,
	// and what a rotation or an unreadable spot left behind.
	skipped atomic.Uint64
	// Per-kind counts expose a missing event class; kindMu guards the map.
	kindMu         sync.Mutex
	observedByKind map[string]uint64
	batchSize      int
	flushIval      time.Duration
	// onAccepted, when set, sees each batch the control plane answered with a 202 (guest mode's ready file).
	onAccepted func(batch []types.AuditEvent)
	// onDropped, when set, sees each batch the sink gave up on (main's blind rows, written again).
	onDropped func(batch []types.AuditEvent)

	// postCtx covers every post and the wait before a retry. close ends it through stopPosts when its budget is
	// spent; the worker then counts what it still holds in unconfirmed: no answer said it arrived or was refused.
	postCtx     context.Context
	stopPosts   context.CancelFunc
	unconfirmed atomic.Uint64

	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

// newEventSink builds a sink from a STATIC boot token. If
// WARDYN_GROUNDTRUTH_TOKEN_FILE is set, the source re-reads that file from
// disk on every call (boot seed AND every 401 refresh), so an operator or the
// control plane can rotate the live token by rewriting the file — this is the
// only path that actually survives the ~1h token TTL. Without the file, the
// source just re-reads WARDYN_GROUNDTRUTH_TOKEN, falling back to the boot
// value; since a process's env can't change after exec, that path never
// yields a new token, so a genuine persistent 401 is counted as a drop rather
// than retried forever (it does NOT "recover").
func newEventSink(controlPlaneURL, token string, bufferSize, batchSize int, flushIval time.Duration, client *http.Client) *eventSink {
	src := func() (string, error) { return tokenFromEnv(token) }
	return newEventSinkWithSource(strings.TrimRight(controlPlaneURL, "/")+hostIngestPath, src, bufferSize, batchSize, flushIval, client)
}

// tokenFromEnv resolves the host-sensor bearer token from its configured source,
// file first. It is the SINGLE definition of "where the token comes from": both
// the sink's refreshable source and run()'s boot guard resolve through it, so the
// guard can never reject a wiring the sink would happily use. fallback is
// the static boot/flag token, used only when neither source yields one.
func tokenFromEnv(fallback string) (string, error) {
	if path := strings.TrimSpace(os.Getenv("WARDYN_GROUNDTRUTH_TOKEN_FILE")); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", path, err)
		}
		if v := strings.TrimSpace(string(b)); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("%s is empty", path)
	}
	if v := strings.TrimSpace(os.Getenv("WARDYN_GROUNDTRUTH_TOKEN")); v != "" {
		return v, nil
	}
	if strings.TrimSpace(fallback) != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("no token from WARDYN_GROUNDTRUTH_TOKEN_FILE or WARDYN_GROUNDTRUTH_TOKEN")
}

// hostIngestPath is the control plane's host ground-truth door, appended to its base URL by the host path.
const hostIngestPath = "/api/v1/internal/groundtruth"

// newEventSinkWithSource builds a sink that posts to endpoint, a full URL, with a bearer token fetched from src.
// src is invoked once at construction to seed the cached token, and again on a
// 401 to obtain a refreshed/re-minted token before retrying the POST once.
func newEventSinkWithSource(endpoint string, src tokenSource, bufferSize, batchSize int, flushIval time.Duration, client *http.Client) *eventSink {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	if batchSize <= 0 {
		batchSize = 64
	}
	if flushIval <= 0 {
		flushIval = 2 * time.Second
	}
	if src == nil {
		src = func() (string, error) { return "", nil }
	}
	s := &eventSink{
		endpoint:       endpoint,
		tokSrc:         src,
		client:         client,
		ch:             make(chan types.AuditEvent, bufferSize),
		batchSize:      batchSize,
		flushIval:      flushIval,
		observedByKind: map[string]uint64{},
	}
	s.postCtx, s.stopPosts = context.WithCancel(context.Background())
	// Seed the cached token. A failure here is non-fatal: the first POST will
	// attempt a refresh anyway, and the 401 path will surface a persistent gap.
	if tok, err := src(); err == nil {
		s.token.Store(tok)
	} else {
		s.token.Store("")
	}
	s.wg.Add(1)
	go s.run()
	return s
}

// currentToken returns the cached bearer token.
func (s *eventSink) currentToken() string {
	v, _ := s.token.Load().(string)
	return v
}

// refreshToken re-fetches the token from the source and caches it. It returns
// the new token (or the old cached one on error, so callers always have a value
// to try). Used on a 401 to pick up a rotated/re-minted credential.
func (s *eventSink) refreshToken() string {
	if s.tokSrc == nil {
		return s.currentToken()
	}
	tok, err := s.tokSrc()
	if err != nil || strings.TrimSpace(tok) == "" {
		// Keep the existing token; a persistent 401 will be counted as a drop.
		slog.Error("wardyn-tetragon-ingest: ground-truth token refresh failed", slog.Any("err", err))
		return s.currentToken()
	}
	s.token.Store(tok)
	return tok
}

// emit queues an event without blocking and reports whether it was queued. On a full buffer the event is dropped
// and the drop counter is incremented (mirrors decisionSink.emit); a closed sink queues nothing. A caller whose
// row must not be lost (a coverage row) keeps its state unchanged on false and writes the row again later.
func (s *eventSink) emit(ev types.AuditEvent) bool { return s.queue(ev, true) }

// emitCoverage is emit for a coverage row the caller writes again when refused: the refusal is a retry, not a lost
// event, so the heartbeat's dropped count does not rise.
func (s *eventSink) emitCoverage(ev types.AuditEvent) bool { return s.queue(ev, false) }

func (s *eventSink) queue(ev types.AuditEvent, countDrop bool) bool {
	// Hold the lock ACROSS the send. close() takes the same lock to set closed +
	// close(s.ch), so emit either fully precedes close (sends to an open channel)
	// or observes closed and returns — it can never send on a closed channel (which
	// panics even inside a select). The select's default keeps the send
	// non-blocking, so holding the lock here cannot deadlock against run()'s drain.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.ch <- ev:
		return true
	default:
		if countDrop {
			s.dropped.Add(1)
		}
		return false
	}
}

// run drains the channel into batches and flushes on size or interval.
func (s *eventSink) run() {
	defer s.wg.Done()
	t := time.NewTicker(s.flushIval)
	defer t.Stop()
	batch := make([]types.AuditEvent, 0, s.batchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		s.post(batch)
		batch = batch[:0]
	}
	for {
		select {
		case ev, ok := <-s.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, ev)
			if len(batch) >= s.batchSize {
				flush()
			}
		case <-t.C:
			flush()
		}
	}
}

// groundtruthBatch is the POST body shape the control plane accepts.
type groundtruthBatch struct {
	Events []types.AuditEvent `json:"events"`
}

// maxPostAttempts bounds the retry loop for transport errors / 408, 429 and 5xx responses
// (e.g. the control plane's 502 means "retry the batch") so a downed control
// plane cannot retry forever; mirrors the shape of the 401-refresh-retry below
// — a small, bounded number of attempts, never unlimited.
const maxPostAttempts = 3

// maxRetryAfter caps the wait a Retry-After can ask for: the queue, heartbeats included, stands still behind it.
const maxRetryAfter = 30 * time.Second

func (s *eventSink) post(batch []types.AuditEvent) {
	body, err := json.Marshal(groundtruthBatch{Events: batch})
	if err != nil {
		return
	}

	backoff := 250 * time.Millisecond
	for attempt := 1; attempt <= maxPostAttempts; attempt++ {
		status, retryAfter, postErr := s.doPost(body, s.currentToken())

		// On a 401 (expired/rotated aud token — the embedded identity mints with a
		// fixed ~1h ceiling) refresh the token from the source and retry ONCE. If
		// the refresh yields the same/invalid token the second attempt's 401 falls
		// into the non-retryable 4xx case below and is counted as a drop, so we
		// never loop forever and a genuine credential gap stays visible in the
		// periodic stats line.
		if status == http.StatusUnauthorized {
			refreshed := s.refreshToken()
			slog.Warn("wardyn-tetragon-ingest: ground-truth token rejected (401); refreshed and retrying batch",
				slog.Int("events", len(batch)),
			)
			status, retryAfter, postErr = s.doPost(body, refreshed)
		}

		switch {
		case status == http.StatusAccepted:
			s.posted.Add(uint64(len(batch)))
			if s.onAccepted != nil {
				s.onAccepted(batch)
			}
			return
		case status < 300 || status >= 500 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests:
			// Transport error (0), server error, a 408 or 429 (which ask for a retry), or a 2xx other than the 202 that is the control plane's
			// commit: a 200 or 204 from anything on the way does not prove delivery. KEEP the batch and
			// retry with bounded exponential backoff — this stream is billed as
			// tamper-proof, so a transient outage must not silently lose events.
			if s.postCtx.Err() != nil {
				s.unconfirmed.Add(uint64(len(batch)))
				return
			}
			if attempt == maxPostAttempts {
				s.dropped.Add(uint64(len(batch)))
				if s.onDropped != nil {
					s.onDropped(batch)
				}
				slog.Error("wardyn-tetragon-ingest: control plane batch failed; events dropped",
					slog.Int("attempts", attempt),
					slog.Int("events", len(batch)),
					slog.Int("status", status),
					slog.Any("err", postErr),
				)
				return
			}
			slog.Warn("wardyn-tetragon-ingest: control plane batch retry",
				slog.Int("attempt", attempt),
				slog.Int("max_attempts", maxPostAttempts),
				slog.Int("events", len(batch)),
				slog.Int("status", status),
				slog.Any("err", postErr),
			)
			// Cut short at shutdown: the next post then fails at once and is counted.
			sleepCtx(s.postCtx, max(backoff, min(retryAfter, maxRetryAfter)))
			backoff *= 2
		default:
			// Redirect or any other client error (3xx, 4xx): non-retryable, the batch itself is rejected.
			s.dropped.Add(uint64(len(batch)))
			if s.onDropped != nil {
				s.onDropped(batch)
			}
			slog.Error("wardyn-tetragon-ingest: control plane rejected batch",
				slog.Int("events", len(batch)),
				slog.Int("status", status),
			)
			return
		}
	}
}

// doPost performs a single POST with the given bearer token. It returns the HTTP
// status code and the wait its Retry-After asks for, or 0 and the transport
// error (so the caller can distinguish a network failure from an HTTP reject,
// and its log names the cause, such as a certificate the pinned internal CA did
// not sign).
func (s *eventSink) doPost(body []byte, token string) (int, time.Duration, error) {
	ctx, cancel := context.WithTimeout(s.postCtx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.client.Do(req)
	if err != nil {
		// Best-effort: a failed post must not block the tail.
		return 0, 0, err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return resp.StatusCode, retryafter.Parse(resp.Header.Get("Retry-After"), time.Now()), nil
}

func (s *eventSink) droppedCount() uint64 { return s.dropped.Load() }
func (s *eventSink) postedCount() uint64  { return s.posted.Load() }

// observedCount is the cumulative number of real kernel ground-truth events
// mapped off the tail (exec/connect/sensitive-write) — NOT heartbeats or blind
// events. It is the honest "are we actually seeing kernel events" signal
// /healthz keys off (carried on the heartbeat): a sensor whose heartbeat is
// alive but observed==0 is blind (Tetragon dead / wrong export path / no
// TracingPolicy) or the run is idle — either way NOT "healthy".
func (s *eventSink) observedCount() uint64 { return s.observed.Load() }

// markObserved records that one real kernel event of the given kind (Action —
// types.ActionProcessExec / ActionNetworkConnect / ActionFileWrite) was
// mapped off the tail, both in the aggregate total and per-kind.
func (s *eventSink) markObserved(kind string) {
	s.observed.Add(1)
	s.kindMu.Lock()
	s.observedByKind[kind]++
	s.kindMu.Unlock()
}

// observedByKindSnapshot returns a copy of the per-kind observed counts, for
// stamping onto the heartbeat.
func (s *eventSink) observedByKindSnapshot() map[string]uint64 {
	s.kindMu.Lock()
	defer s.kindMu.Unlock()
	out := make(map[string]uint64, len(s.observedByKind))
	for k, v := range s.observedByKind {
		out[k] = v
	}
	return out
}

// shutdownBudget is how long the sink has to deliver what it holds at shutdown. It leaves room to log the final
// counts before docker stop's default 10s ends in a SIGKILL.
const shutdownBudget = 8 * time.Second

// close drains and stops the sink. When ctx ends first, the post or wait in progress is cut off and the rest is
// counted, not sent. The last line has the final counts.
func (s *eventSink) close(ctx context.Context) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.ch)
	s.mu.Unlock()

	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	s.stopPosts()
	<-done
	slog.Info("wardyn-tetragon-ingest: shutdown",
		slog.Uint64("posted", s.postedCount()),
		slog.Uint64("dropped", s.droppedCount()),
		slog.Uint64("unconfirmed", s.unconfirmed.Load()),
	)
}
