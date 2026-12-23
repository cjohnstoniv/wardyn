// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
)

// decisionSink streams egress.DecisionLog records to the control plane's
// POST /api/v1/internal/decisions endpoint. Posting is asynchronous and
// buffered: on backpressure (full buffer) records are dropped and a counter
// is incremented rather than blocking the request path. Every record is also
// mirrored to stdout as a JSON line for local observability.
type decisionSink struct {
	writerLock   *os.File
	local        *runnerspool.Spool
	spoolRunID   uuid.UUID   // the local spool's run, which the summary closeLocal writes names
	remote       *remoteSink // k8s runners: runnerd's sink, the only spool writer
	spoolCalls   bool        // Config.Trace.SpoolCalls: the run's runner may take call records (takesTrace)
	reservations map[uuid.UUID]spoolReservation
	heldBytes    int64 // the sum of the reservations' bytes
	heldRecords  int   // the sum of the reservations' record slots
	activityDir  string
	localErr     error
	endpoint     string
	token        *tokenSource
	client       *http.Client
	out          io.Writer

	ch      chan queuedDecision
	dropped atomic.Uint64
	// batchMax is how many records one post may carry: 0 (single posts) until an answer of the control plane
	// says it takes batches (DecisionBatchHeader), and again 0 after an answer that does not. Never persisted.
	batchMax atomic.Int64
	// lastOK is when a post last landed (unix nanoseconds; the sink's start before any), and failing says a
	// post has failed since: emit labels a decision made while the control plane could not be reached.
	lastOK  atomic.Int64
	failing atomic.Bool
	// reported is the drop count already summarized. The worker owns it; close reads and advances it only
	// once the worker has exited (wg), for the drops counted after the worker's last summary.
	reported uint64
	// pending is the summary of the drops after reported that has been built and not yet acknowledged: it keeps
	// its id, queue time and count through every retry, so a control plane that stored it and lost the answer
	// holds it again instead of counting it twice. Owned like reported.
	pending *droppedSummary

	// layer and layerName are the policy layer a Wardyn refusal names (Proxy attribution);
	// set once before the proxy serves.
	layer, layerName string
	// policyVersion is the engine and bundle of a proxy running an evaluator that has one (opaEvaluator), "" for
	// the builtin (stampPolicyVersion).
	policyVersion string
	// candidateRev is the revision of the run's candidate allowlist, "" when it has none (candidate.go).
	candidateRev string

	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
	// appending counts admitted records whose append runs without mu (emitLocal); close waits for them.
	appending sync.WaitGroup

	// spool keeps batches the control plane could not take (decisions_spool.go); nil when it is off, which is
	// also how a runner-hosted proxy and the tests run. drainStop, drainKick and drainWG are the drain's.
	spool     *decisionSpool
	drainStop chan struct{}
	drainKick chan struct{}
	drainWG   sync.WaitGroup

	// outMu serialises writes to out: a single Write over PIPE_BUF is not
	// atomic at the OS level, so concurrent mirror() calls could interleave
	// into a corrupted record without it.
	outMu sync.Mutex

	// mirrorQ holds the lines waiting for out, which the one writer goroutine (mirrorLoop, running only while
	// there are any) takes in order; mirrorDropped counts the lines that found it full, and mirrorStalled says
	// a line waited longer than mirrorWait for its write.
	mirrorMu      sync.Mutex
	mirrorQ       []mirrorLine
	mirrorBytes   int
	mirrorRunning bool
	mirrorStalled atomic.Bool
	mirrorDropped atomic.Uint64

	// activityIgnore is Config.ActivityIgnoreHosts: an allowed request to one of these does not move the marker.
	activityIgnore []string

	// reserveAt is set by configuredDecisionSink on the control-plane sink only, when Config.ReserveMustRecord is on;
	// the proxy takes it (newProxy). It is never set beside a remote or a local sink.
	reserveAt *reserver
}

func newDecisionSink(controlPlaneURL string, token *tokenSource, bufferSize int, client *http.Client, out io.Writer) *decisionSink {
	return newRunDecisionSink(uuid.Nil, controlPlaneURL, token, bufferSize, client, out)
}

// newRunDecisionSink is newDecisionSink for the sidecar of run runID, whose spool file is named for the run.
func newRunDecisionSink(runID uuid.UUID, controlPlaneURL string, token *tokenSource, bufferSize int, client *http.Client, out io.Writer) *decisionSink {
	s := &decisionSink{
		endpoint: controlPlaneEndpoint(controlPlaneURL, "/api/v1/internal/decisions"),
		token:    token,
		client:   client,
		out:      out,
		ch:       make(chan queuedDecision, bufferSize),
	}
	s.lastOK.Store(time.Now().UnixNano())
	s.openSpool(runID)
	s.startSpoolDrain()
	s.wg.Add(1)
	go s.run()
	return s
}

// takesTrace reports whether the sink's reader takes call-end records and span ids. The control plane's own endpoint
// always does. A runner's sink does only once the chain agreed end to end: the organisation set spool_calls for this
// run, and the connected runner's accept says it keeps version-2 records and that its organisation stores them. A
// spool record is strict-decoded, so an older organisation would refuse it for good, and an older runner would drop
// its fields. The local spool never does: only a runner from before spool versions has its proxy write it.
func (s *decisionSink) takesTrace() bool {
	switch {
	case s == nil || s.local != nil:
		return false
	case s.remote != nil:
		return s.spoolCalls && s.remote.trace.Load() && s.remote.readerV.Load() >= 2
	}
	return true
}

// takesV3 reports whether the sink's reader keeps a version-3 record, the one that carries policy_version and the TLS
// groups. The control plane's own endpoint always does. A runner's sink does once the connected runner's accept says
// both that it keeps version 3 and that its organisation stores it: the organisation's replay holds a record it cannot
// store, and every record behind it. A runner that names no organisation version (an older one) never does. Below
// that the fields go unwritten, as a span id does, because a spool record is strict-decoded and an older organisation
// would refuse it for good. The local spool never does, as for takesTrace.
func (s *decisionSink) takesV3() bool {
	switch {
	case s == nil || s.local != nil:
		return false
	case s.remote != nil:
		return s.remote.readerV.Load() >= 3 && s.remote.orgV.Load() >= 3
	}
	return true
}

// takesV4 reports whether the sink's reader keeps a version-4 record, the one that carries a git transfer's byte
// counts. It answers as takesV3 does, one version up: a runner's reader must keep version 4 and its organisation
// must store it, and the local spool never does.
func (s *decisionSink) takesV4() bool {
	switch {
	case s == nil || s.local != nil:
		return false
	case s.remote != nil:
		return s.remote.readerV.Load() >= 4 && s.remote.orgV.Load() >= 4
	}
	return true
}

// stampTLS gives a row the control plane reads its TLS groups, and one a runner spools when the reader takes
// version 3. Below that, and on the local spool, they come off the record: it would need a version the reader does
// not keep.
func (s *decisionSink) stampTLS(log *egress.DecisionLog) {
	if !s.takesV3() {
		log.AgentTLSGroup, log.OriginTLSGroup = "", ""
		return
	}
	log.Request.TLS.Stamp(log)
}

// emit queues a decision log without blocking. If the buffer is full the
// record is dropped and the drop counter is incremented. The record is
// always mirrored to stdout synchronously (cheap, non-blocking enough).
func (s *decisionSink) emit(log egress.DecisionLog) {
	log.Request.Call.NoteRow(&log)
	if !s.takesTrace() {
		// The reader stopped taking them since the call began (a reconnect): the call record goes, and its
		// reservation is freed by the request's release; any other row goes without its span id, as version 1.
		if log.Decision == egress.CallEnded {
			return
		}
		log.SpanID = ""
	}
	if log.GitTransfer != nil && !s.takesV4() {
		return // the reader cannot keep its byte counts: the row goes, and its reservation is freed by the request's release
	}
	s.stampTLS(&log)
	if id := log.Request.Reserved.ID(); id != uuid.Nil && s.remote == nil && s.local == nil { // only the control-plane sink: a runner's spool record never carries it
		log.Reservation = &id
	}
	s.stampRefusal(&log)
	s.stampCandidate(&log)
	s.stampPolicyVersion(&log)
	s.mirror(log)
	if s.remote != nil {
		s.remote.emit(log)
		return
	}
	if s.local != nil {
		s.emitLocal(log)
		return
	}
	// Runs UNDER s.mu, mutually exclusive with close() (which also holds s.mu
	// while closing the channel) — otherwise a send past the closed-check
	// could race close() and panic on a closed channel. Never blocks (buffered
	// + default), so no latency added to the request path.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		// Counted, not silently returned: MITM tunnels run on hijacked
		// http.Servers that Shutdown never stops, so a run's last
		// credential-injecting requests are exactly the ones still emitting
		// while the sink drains; close() reads this counter to report the gap.
		s.dropped.Add(1)
		return
	}
	select {
	case s.ch <- s.queued(log):
	default:
		s.dropped.Add(1)
	}
}

// mirrorQueueLines and mirrorQueueBytes bound the lines waiting for the output. A line past either is dropped
// and counted (mirrorDropped): the output is for observability, and audit delivery never waits on it.
const (
	mirrorQueueLines = 256
	mirrorQueueBytes = 4 << 20
)

// mirrorWait is how long emit waits for its own line to be written before it goes on with the decision. A
// writer that takes longer is stalled (mirrorStalled), and emit stops waiting on it until it writes again.
var mirrorWait = 250 * time.Millisecond

type mirrorLine struct {
	b    []byte
	done chan struct{}
}

// mirror writes the decision as one JSON line to stdout, masking any secret
// values registered in the process-global registry (verbatim byte-identical
// occurrences only). The mask snapshot is taken fresh per call. The write is
// made by mirrorLoop, so an output that blocks holds up the lines queued for
// it and not the decisions that made them.
func (s *decisionSink) mirror(log egress.DecisionLog) {
	if s.out == nil {
		return
	}
	b, err := json.Marshal(log)
	if err != nil {
		return
	}
	done, queued := s.mirrorEnqueue(maskDecisionBytes(append(b, '\n')))
	if !queued {
		s.mirrorDropped.Add(1)
		return
	}
	if s.mirrorStalled.Load() {
		return
	}
	t := time.NewTimer(mirrorWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		if s.mirrorStalled.CompareAndSwap(false, true) {
			slog.Warn("egress proxy: the decision output is not draining; lines past its buffer are dropped")
		}
	}
}

// mirrorEnqueue queues line for mirrorLoop and answers the channel closed once it is written, or false when
// the queue has no room for it.
func (s *decisionSink) mirrorEnqueue(line []byte) (chan struct{}, bool) {
	s.mirrorMu.Lock()
	defer s.mirrorMu.Unlock()
	if len(s.mirrorQ) >= mirrorQueueLines || s.mirrorBytes+len(line) > mirrorQueueBytes {
		return nil, false
	}
	done := make(chan struct{})
	s.mirrorQ = append(s.mirrorQ, mirrorLine{b: line, done: done})
	s.mirrorBytes += len(line)
	if !s.mirrorRunning {
		s.mirrorRunning = true
		go s.mirrorLoop()
	}
	return done, true
}

// mirrorLoop writes the queued lines to out, one at a time and in order, until none are left.
func (s *decisionSink) mirrorLoop() {
	for {
		s.mirrorMu.Lock()
		if len(s.mirrorQ) == 0 {
			s.mirrorRunning = false
			s.mirrorMu.Unlock()
			return
		}
		l := s.mirrorQ[0]
		s.mirrorQ[0] = mirrorLine{}
		s.mirrorQ = s.mirrorQ[1:]
		s.mirrorBytes -= len(l.b)
		s.mirrorMu.Unlock()
		// outMu serialises the writes, whatever else holds out.
		s.outMu.Lock()
		_, _ = s.out.Write(l.b)
		s.outMu.Unlock()
		if s.mirrorStalled.Swap(false) {
			slog.Warn("egress proxy: the decision output is draining again", slog.Uint64("lines_dropped", s.mirrorDropped.Load()))
		}
		close(l.done)
	}
}

// dropReportInterval bounds how often the worker flushes a synthetic
// egress:dropped-decisions-<n> summary when IDLE; under active traffic drops
// surface at the next flush instead.
const dropReportInterval = 30 * time.Second

func (s *decisionSink) run() {
	defer s.wg.Done()
	// s.reported tracks the drop count already summarized, so each summary carries only the delta since the
	// last report.
	ticker := time.NewTicker(dropReportInterval)
	defer ticker.Stop()
	for {
		select {
		case q, ok := <-s.ch:
			if !ok {
				s.reportDropped(&s.reported) // drained + closed: final tail summary
				return
			}
			if s.batchMax.Load() > 1 {
				s.postBatches(q) // the control plane said it takes batches (decisions_batch.go)
				continue
			}
			s.reportDropped(&s.reported) // piggyback on the next successful flush
			// A decision the control plane REFUSED (e.g. 413 over maxJSONBody)
			// counts as dropped too, so it isn't silently lost from the audit trail.
			if err := s.postQueued(q); err != nil {
				s.dropped.Add(1)
			}
		case <-ticker.C:
			s.reportDropped(&s.reported) // idle: drops accrued, no traffic to piggyback on
		}
	}
}

// droppedSummary is the one summary of dropped decisions the sink is delivering: the decisions dropped from
// the count already summarized up to upto, as one row with a fixed id and queue time.
type droppedSummary struct {
	id   uuid.UUID
	at   time.Time
	upto uint64
	log  egress.DecisionLog
}

// pendingSummary is the summary of the drops after reported, built once and kept until it is acknowledged
// (summaryAcked). Drops counted after it was built go into the summary built after it.
func (s *decisionSink) pendingSummary(reported uint64) *droppedSummary {
	if p := s.pending; p != nil && p.upto > reported {
		return p
	}
	s.pending = nil
	cur := s.dropped.Load()
	if cur <= reported {
		return nil
	}
	at := time.Now()
	log := droppedSummaryLog(cur - reported)
	log.Request.Time = at
	s.pending = &droppedSummary{id: uuid.New(), at: at, upto: cur, log: log}
	return s.pending
}

// summaryAcked records that the control plane acknowledged the summary of the drops up to upto.
func (s *decisionSink) summaryAcked(upto uint64) {
	s.reported = upto
	if s.pending != nil && s.pending.upto <= upto {
		s.pending = nil
	}
}

// reportDropped posts a synthetic egress.deny summary when the drop counter
// has advanced since *reported, so drops surface as they happen rather than
// only at shutdown. Runs on the worker goroutine, reusing postRecord(), so it adds
// no request-path latency. *reported only advances once the post lands, so a
// CP outage retries rather than losing the count. The summary goes with the id and
// time it was first built with, so a retry of one the control plane already stored
// is held there, never counted again.
func (s *decisionSink) reportDropped(reported *uint64) {
	// At most two summaries a pass: the pending one, and one catch-up for the drops counted after it. Under a
	// sustained overload the counter grows while a summary is in flight, so a loop that ran until it caught up
	// would never return to the decision the worker holds; the drops past the catch-up are in the next pass's,
	// which the next decision, the idle tick and close each run.
	for range 2 {
		p := s.pendingSummary(*reported)
		if p == nil {
			return
		}
		// postRecord only, never mirror(): mirroring here would race emit()'s stdout
		// writes and break the "one mirrored line per real decision" invariant.
		if err := s.postRecord(p.log, &recordIdentity{id: p.id, at: p.at}); err != nil {
			return
		}
		*reported = p.upto
		s.pending = nil
	}
}

// droppedSummaryLog builds the synthetic DecisionLog summarizing dropped
// decisions. DecisionLog has no dedicated count field, so the count rides in
// RuleSource under the "egress:dropped-decisions-<n>" marker. Decision is
// Deny: an unrecorded decision is surfaced as a fail-closed alert.
func droppedSummaryLog(n uint64) egress.DecisionLog {
	return egress.DecisionLog{
		Request:    egress.Request{Time: time.Now()},
		Decision:   egress.Deny,
		RuleSource: fmt.Sprintf("egress:dropped-decisions-%d", n),
	}
}

// post delivers one decision log to the control-plane audit. It returns an
// error when delivery did NOT land, so callers that must not lose the record
// (reportDropped) can retry; individual per-decision posts ignore the error
// (best-effort — must never block egress).
func (s *decisionSink) post(log egress.DecisionLog) error {
	return s.postRecord(log, nil)
}

// postQueued posts a decision from the queue alone, carrying the id, queue time and outage marker it was stamped
// with (queued), so the control plane stores it once and with its marker whichever way it was delivered. A usage
// record goes as it always has, with no identity: the door ingests it as a count before it reads one.
func (s *decisionSink) postQueued(q queuedDecision) error {
	if q.log.Usage != nil {
		return s.post(q.log)
	}
	return s.postRecord(q.log, &recordIdentity{id: q.id, at: q.at, lost: q.lost, ageS: q.ageS})
}

// recordIdentity is a batch record's id and decided time, which its single post carries in headers, and,
// for a record decided while the control plane could not be reached (lost), for how many seconds it had not been.
type recordIdentity struct {
	id   uuid.UUID
	at   time.Time
	lost bool
	ageS int64
}

// postRecord is post that, given the identity of a record that was queued for a batch, sends it in
// DecisionIDHeader and DecisionTimeHeader, and DecisionContactHeader and DecisionContactAgeHeader when the
// record was decided with the control plane out of reach. The body is the flat decision either way.
func (s *decisionSink) postRecord(log egress.DecisionLog, ident *recordIdentity) error {
	body, err := json.Marshal(log)
	if err != nil {
		return err
	}
	body = maskDecisionBytes(body)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.token.Get())
	if log.Request.Relayed {
		req.Header.Set(DecisionRelayedHeader, "1")
	}
	if ident != nil {
		req.Header.Set(DecisionIDHeader, ident.id.String())
		req.Header.Set(DecisionTimeHeader, ident.at.UTC().Format(time.RFC3339Nano))
		if ident.lost {
			req.Header.Set(DecisionContactHeader, DecisionContactLost)
			req.Header.Set(DecisionContactAgeHeader, strconv.FormatInt(ident.ageS, 10))
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.failing.Store(true)
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	s.noteAnswer(resp)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("decision post: status %d", resp.StatusCode)
	}
	return nil
}

// maskDecisionBytes applies the process-global secret mask to the serialised
// decision log bytes. Package-level, not a method, so tests can exercise it
// standalone.
func maskDecisionBytes(b []byte) []byte {
	m := decisionMasker()
	if len(m.Secrets()) == 0 {
		return b
	}
	return m.Mask(b)
}

// decisionMasks is the masker every decision shares, kept until a corpus it was built from moves: gens is, for
// each key the registry held, the generation of the corpus the masker covers. epoch counts the removals the
// registry has told it of; a masker is kept only if none came while it was being built.
var decisionMasks struct {
	mu    sync.Mutex
	gens  map[uuid.UUID]uint64
	m     secretmask.Masker
	epoch uint64
}

func init() {
	// A run's secrets must not outlive their removal in a copy kept here: the merged masker goes at once, while the
	// process sits idle, and a masker being built from the registry as it stood before is not kept.
	procRegistry.OnDrop(func(uuid.UUID) { resetDecisionMasker() })
}

// resetDecisionMasker drops the shared masker and the epoch it was built in.
func resetDecisionMasker() {
	decisionMasks.mu.Lock()
	decisionMasks.epoch++
	decisionMasks.gens, decisionMasks.m = nil, secretmask.Masker{}
	decisionMasks.mu.Unlock()
}

// decisionMasker is the masker over every secret the registry holds, JSON-escaped variants included, built when a
// corpus changes (a secret registered or dropped, a key added or evicted) and shared by every decision until it
// does again, so a decision pays for one read of each key's generation, not for building a masker.
//
// Every key: uuid.Nil is a sidecar's (the whole process), and each ViaOrgEngine embedded in wardynd files its own
// until it closes. Masking with all of them only ever masks more. The keys and their maskers are read from the
// registry at one moment (JSONVariantMaskers), so a key that has left is never read back in.
//
// SECURITY: the callers hand the masker JSON, not plain text — json.Marshal escapes \n, \", \\ and HTML-escapes
// & < >, so a raw-value masker would miss a registered secret carrying those bytes. The registry's JSON variant
// masker covers that expansion (secretmask.JSONEscapedVariants, shared with internal/api/recording.go and
// cmd/wardynd's audit maskingRecorder).
func decisionMasker() secretmask.Masker {
	decisionMasks.mu.Lock()
	epoch := decisionMasks.epoch
	decisionMasks.mu.Unlock()
	keyed := procRegistry.JSONVariantMaskers()
	decisionMasks.mu.Lock()
	defer decisionMasks.mu.Unlock()
	if decisionMasks.gens != nil && len(decisionMasks.gens) == len(keyed) {
		same := true
		for _, k := range keyed {
			if g, ok := decisionMasks.gens[k.ID]; !ok || g != k.Gen {
				same = false
				break
			}
		}
		if same {
			return decisionMasks.m
		}
	}
	seen := map[string]struct{}{}
	var all [][]byte
	for _, k := range keyed {
		for _, v := range k.Secrets() {
			if _, dup := seen[string(v)]; !dup {
				seen[string(v)] = struct{}{}
				all = append(all, v)
			}
		}
	}
	m := secretmask.NewMasker(all)
	if decisionMasks.epoch != epoch {
		return m // a run was evicted meanwhile: this one is for this decision only
	}
	gens := make(map[uuid.UUID]uint64, len(keyed))
	for _, k := range keyed {
		gens[k.ID] = k.Gen
	}
	decisionMasks.gens, decisionMasks.m = gens, m
	return m
}

// droppedCount reports how many decision logs were dropped on backpressure.
func (s *decisionSink) droppedCount() uint64 { return s.dropped.Load() }

// close drains and stops the sink. It blocks until the worker exits or ctx
// is done.
// wait returns once the sink's worker has posted or dropped every queued row; only after close.
func (s *decisionSink) wait() { s.wg.Wait() }

func (s *decisionSink) close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	if s.remote != nil {
		s.mu.Unlock()
		return s.remote.close(ctx)
	}
	if s.local != nil {
		// An admitted record's append runs without s.mu (emitLocal); closed is set, so none starts now.
		s.mu.Unlock()
		s.appending.Wait()
		return s.closeLocal(ctx)
	}
	close(s.ch)
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		// A decision emitted once the sink closed is counted (emit), and one counted after the worker's final
		// summary would be in no summary: post one more for those, once the worker is gone, even when close
		// has stopped waiting.
		s.stopSpool(func() bool { return ctx.Err() != nil }) // replays what it can within the close budget; the rest is dropped and counted
		s.reportDropped(&s.reported)
		close(done)
	}()
	select {
	case <-done:
		if d := s.droppedCount(); d > 0 {
			return fmt.Errorf("decision sink closed with %d dropped records", d)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
