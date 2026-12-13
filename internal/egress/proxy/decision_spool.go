// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/contentscan"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/filelock"
	"github.com/cjohnstoniv/wardyn/internal/runneractivity"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/google/uuid"
)

type spoolTicketKey struct{}

func spoolTicket(ctx context.Context) uuid.UUID {
	id, _ := ctx.Value(spoolTicketKey{}).(uuid.UUID)
	return id
}

func newLocalDecisionSink(dir string, id uuid.UUID, out io.Writer) (*decisionSink, error) {
	spool, err := runnerspool.Open(dir, id)
	if err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "writer.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		spool.Close()
		return nil, err
	}
	st, err := lock.Stat()
	link, linkErr := os.Lstat(filepath.Join(dir, "writer.lock"))
	if err != nil || linkErr != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || link.Mode()&os.ModeSymlink != 0 || !os.SameFile(st, link) {
		lock.Close()
		spool.Close()
		return nil, errors.New("unsafe proxy spool writer lock")
	}
	if err := filelock.TryLock(lock); err != nil {
		lock.Close()
		spool.Close()
		return nil, errors.New("another proxy owns this run spool")
	}
	if err := spool.CanRecord(context.Background()); err != nil && !errors.Is(err, runnerspool.ErrFull) {
		lock.Close()
		spool.Close()
		return nil, err
	}
	return &decisionSink{local: spool, spoolRunID: id, writerLock: lock, out: out, activityDir: dir, reservations: map[uuid.UUID]spoolReservation{}}, nil
}

// spoolReservation is one admitted request's hold on the spool: the activity
// epoch it was admitted under, the bytes its records may still take and the
// record slots it may still fill. used is set once its first record has been charged.
type spoolReservation struct {
	epoch   uuid.UUID
	bytes   int64
	records int
	used    bool
}

// spoolFollowUpBytes is what a request keeps reserved after its first record,
// until release: room for the further records one served request may emit (a
// namespace-off allow, a credential heal and its replayed request).
const spoolFollowUpBytes = 16 << 10

// spoolFollowUpRecords is how many records those further rows are: each reservation holds one slot for its
// first record and this many for them, until release.
const spoolFollowUpRecords = 3

// errAuditLost is a latched refusal: a served request's record did not land.
var errAuditLost = errors.New("runner audit spool unavailable")

// spoolRecordEnvelope is what a decision record holds beyond its request's own
// strings: identifiers, times, the rule source, a cause sentence and a scan
// summary without findings (a skip or bypass).
const spoolRecordEnvelope = runnerspool.MinRequestReservation

// spoolAdmitTimeout bounds how long a request waits for its audit reservation before it is refused,
// including the wait for room in a full spool.
const spoolAdmitTimeout = 5 * time.Second

// spoolRoomPoll is how often a request held for room rechecks a full spool. Room also appears when
// wardyn-runnerd's replay is acknowledged, which no in-process signal reports.
const spoolRoomPoll = 100 * time.Millisecond

// spoolAppendTimeout bounds how long a decision waits for the spool lock: the bound wardyn-runnerd's own
// spool calls run under (offline/manager.go replayLoop), so a lock held by a slow replay or reclaim
// delays a record rather than losing it.
const spoolAppendTimeout = 30 * time.Second

// spoolRetryAfter is the Retry-After, in seconds, on a refusal the audit could not record. The
// Anthropic and OpenAI SDKs retry a 5xx and honour a Retry-After of up to 60 s; X-Should-Retry: true
// tells them to retry whatever the status.
const spoolRetryAfter = "1"

// spoolCallRecordBytes is the room a call record may take on a runner's spool: every string the call's holder keeps,
// each at its bound (egress.CallSpan cuts them), at JSON's worst-case escaping. A test marshals the largest record a
// holder can make under it.
const spoolCallRecordBytes = 12 << 10

// callFieldsTooLong says whether r's method or host is longer than a call record keeps (egress.CallMethodBytes,
// egress.CallHostBytes). The host is the one the request's rows name: the terminated tunnel's, else the absolute-form
// target's. An origin-form route names a host of its own (an LLM vendor, a forge, an MCP server), which the holder
// cuts to the bound if it is ever longer.
func callFieldsTooLong(r *http.Request, mitmHost string) bool {
	host := mitmHost
	if host == "" {
		host = r.URL.Hostname()
	}
	return len(r.Method) > egress.CallMethodBytes || len(host) > egress.CallHostBytes
}

// callTicketKey holds a traced request's reservation for its call record (reservesCallRecord).
type callTicketKey struct{}

// reservesCallRecord says whether r's admission also reserves room for its call record: the run is traced, the
// sink takes call records, and r can be sent upstream. The outer CONNECT of a tunnel cannot: it is never sent
// through a transport, and each inner request of a terminated tunnel is admitted again (mitmHost set) and reserves
// for itself. Nor can an origin-form request to the proxy's own API (localAPIPrefix), as ServeHTTP routes it.
func (p *Proxy) reservesCallRecord(r *http.Request, mitmHost string) bool {
	if p.trace == "" || !p.sink.takesTrace() {
		return false
	}
	if mitmHost != "" {
		return true
	}
	if r.Method == http.MethodConnect {
		return false
	}
	return r.URL.Host != "" || !strings.HasPrefix(r.URL.Path, localAPIPrefix)
}

// spoolReservationBytes is the most a request's final decision record may take.
// A request that may be scanned while content inspection is on (a body-bearing
// one, or one with a query when forward egress is inspected: an API door scans
// the query on any method) carries its findings in its record, up to the
// scanner's cap and each with a field path, which no request-derived bound
// covers: it reserves the largest wire record. Any other request reserves its
// target escaped twice over (JSON can expand one byte into six, and a cause
// sentence can name the target again) plus the record's envelope, never more
// than the largest wire record.
// Reserving every request at the wire maximum held a 32 MiB spool to 32
// requests in flight.
func (p *Proxy) spoolReservationBytes(r *http.Request) int64 {
	if p.scanner != nil && p.scanner.Mode() != contentscan.ModeOff &&
		(bodyBearingMethod(r.Method) || p.scanner.InspectForwardEgress() && r.URL.RawQuery != "") {
		return runnerspool.MaxRecordBytes
	}
	return min(int64(2*6*(len(r.URL.String())+len(r.Host)+len(r.Method))+spoolRecordEnvelope), runnerspool.MaxRecordBytes)
}

// Reserve the request's own record bound before forwarding. The mutex covers both
// reservation and append accounting; a burst cannot all observe the same free
// slot and then forward requests whose final decision has nowhere to land.
//
// A full spool holds the request until room appears or ctx ends; only then is
// the refusal counted. The spool's own bounds are the backlog a dropped runner
// link may build: admission never waits on the link itself.
func (s *decisionSink) reserve(ctx context.Context, need int64) (uuid.UUID, error) {
	if s.remote != nil {
		return s.remote.reserve(ctx, need)
	}
	sawFull := false
	for {
		if err := s.lockCtx(ctx); err != nil {
			return uuid.Nil, s.refused(ctx, sawFull, err)
		}
		id, err := s.tryReserve(ctx, need)
		s.mu.Unlock()
		if err == nil {
			return id, nil
		}
		// A deadline that runs out inside a check after the spool was seen full is still a full spool's refusal.
		if !errors.Is(err, runnerspool.ErrFull) {
			return uuid.Nil, s.refused(ctx, sawFull, err)
		}
		sawFull = true
		select {
		case <-ctx.Done():
		case <-time.After(spoolRoomPoll):
		}
		if ctx.Err() != nil {
			return uuid.Nil, s.refused(ctx, true, ctx.Err())
		}
	}
}

// tryReserve checks the spool once and reserves need when it has room; the caller holds s.mu.
func (s *decisionSink) tryReserve(ctx context.Context, need int64) (uuid.UUID, error) {
	if s.closed || s.localErr != nil {
		return uuid.Nil, errAuditLost
	}
	err := s.local.CanRecord(ctx)
	if err == nil {
		var depth int
		var bytes int64
		depth, bytes, _, err = s.local.Stats(ctx)
		if err == nil && s.noRoom(depth, bytes, need, 1+spoolFollowUpRecords) {
			err = runnerspool.ErrFull
		}
	}
	if err != nil {
		return uuid.Nil, err
	}
	id := uuid.New()
	s.reservations[id] = spoolReservation{epoch: runneractivity.Capture(s.activityDir), bytes: need, records: 1 + spoolFollowUpRecords}
	s.heldBytes += need
	s.heldRecords += 1 + spoolFollowUpRecords
	return id, nil
}

// noRoom reports whether size more bytes and records more record slots, beyond what the reservations
// hold, would take the room kept for closeLocal's summary: the spool's last record slot and
// runnerspool.LossReserveBytes, which the spool gives only to its loss row (AppendLoss), as the remote
// sink's grant keeps them for its builtin:spool-lost row. The caller holds s.mu.
func (s *decisionSink) noRoom(depth int, bytes, size int64, records int) bool {
	return depth+s.heldRecords+records >= runnerspool.MaxRecords || bytes+s.heldBytes+size+runnerspool.LossReserveBytes > runnerspool.MaxBytes
}

// refused ends an admission that did not reserve. A full spool's refusal (the spool was seen full and
// the admission deadline ran out) is counted; anything else is returned as it is. A refusal the spool
// could not count is counted for closeLocal's summary instead, as emitLocal counts a record it lost.
func (s *decisionSink) refused(ctx context.Context, sawFull bool, err error) error {
	if !sawFull || !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, runnerspool.ErrFull) {
		return err
	}
	countErr := s.refuse(ctx)
	if countErr != nil {
		s.dropped.Add(1)
	}
	return errors.Join(runnerspool.ErrFull, countErr)
}

// lockCtx takes s.mu unless ctx ends first. A decision may hold s.mu for up to spoolAppendTimeout while
// it waits on the spool lock; admission must still answer within its own deadline.
func (s *decisionSink) lockCtx(ctx context.Context) error {
	for !s.mu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return nil
}

// refuse counts one refused admission for the builtin:spool-full record. Only a spool that stayed full
// for the whole admission wait is counted: an admission that ran out of time behind other requests or
// whose client hung up gets an uncounted 503 instead. The count runs on its own deadline, since the
// request's own is spent.
func (s *decisionSink) refuse(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), spoolAdmitTimeout)
	defer cancel()
	if err := s.lockCtx(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	return s.local.Refuse(ctx)
}

// drop ends a reservation; the caller holds s.mu.
func (s *decisionSink) drop(id uuid.UUID) {
	held := s.reservations[id]
	s.heldBytes -= held.bytes
	s.heldRecords -= held.records
	delete(s.reservations, id)
}

func (s *decisionSink) release(id uuid.UUID) {
	if s.remote != nil {
		s.remote.release(id)
		return
	}
	s.mu.Lock()
	s.drop(id)
	s.mu.Unlock()
}

// admitSpoolHTTP reserves r's audit record before r is served. mitmHost is the
// terminated tunnel's host and port for an inner request, "" and 0 for one ServeHTTP admits.
func (p *Proxy) admitSpoolHTTP(w http.ResponseWriter, r *http.Request, mitmHost string, mitmPort int) (*http.Request, func()) {
	// Also the gate for a terminated tunnel's inner requests: no credential is
	// injected once a self-lapsing proxy has closed.
	if !p.lapse.serving() {
		p.lapse.refuse(w)
		return nil, nil
	}
	if p.sink == nil || (p.sink.local == nil && p.sink.remote == nil) {
		if p.reserve != nil {
			r = r.WithContext(withReservationHolder(r.Context()))
		}
		return r, func() {}
	}
	// JSON can expand one control byte into six. Refuse an oversized target
	// before forwarding rather than discover that the final row cannot fit.
	if r.URL == nil || 6*(len(r.URL.String())+len(r.Host)+len(r.Method)) > runnerspool.MaxRecordBytes-4096 {
		p.recordTooLarge(r, mitmHost)
		p.refuseUnaudited(w, r, mitmHost, http.StatusRequestURITooLong, reasonAuditRecordTooLarge, "egress audit record too large",
			"the request target is too long to record in the run's egress audit, so it was not sent")
		return nil, nil
	}
	// A call record copies the request's method and host; its reservation is sized for them at their bounds.
	call := p.reservesCallRecord(r, mitmHost)
	if call && callFieldsTooLong(r, mitmHost) {
		p.recordTooLarge(r, mitmHost)
		p.refuseUnaudited(w, r, mitmHost, http.StatusRequestURITooLong, reasonAuditRecordTooLarge, "egress audit record too large",
			"the request's method or host is too long to record in the run's call trace, so it was not sent")
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), spoolAdmitTimeout)
	defer cancel()
	id, err := p.sink.reserve(ctx, p.spoolReservationBytes(r))
	usageID, callID, gitID := uuid.Nil, uuid.Nil, uuid.Nil
	if err == nil {
		if usageID, err = p.reserveUsageRow(ctx, r, mitmHost, mitmPort); err != nil {
			p.sink.release(id)
		}
	}
	// A brokered git request's byte counts are a row of their own, written after the answer: its room is held now.
	if err == nil && p.reservesGitTransfer(r, mitmHost) {
		if gitID, err = p.sink.reserve(ctx, gitTransferRecordBytes(r)); err != nil {
			p.sink.release(id)
			p.releaseUsageRow(usageID)
		}
	}
	// The call record's room is held before the send, whatever the policy then decides, so the record never meets
	// a spent grant.
	if err == nil && call {
		if callID, err = p.sink.reserve(ctx, spoolCallRecordBytes); err != nil {
			p.sink.release(id)
			p.releaseUsageRow(usageID)
			p.releaseGitTransfer(gitID)
		}
	}
	if err != nil {
		plain, sentence := "egress audit spool unavailable", "the run's egress audit is unavailable, so it was not sent"
		// Only a full spool or an admission that ran out of time can succeed on a retry; a sealed or
		// corrupt spool, or a lost record, refuses for the rest of the run.
		if errors.Is(err, runnerspool.ErrFull) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			sentence = "the run's egress audit cannot record another request now, so it was not sent"
			// wardyn-runnerd withdraws the activity epoch while its link to the organisation is down: a
			// full spool then cannot drain until the link is back.
			if errors.Is(err, runnerspool.ErrFull) && runneractivity.Capture(p.sink.activityDir) == uuid.Nil {
				plain += ": the runner's link to the organisation is down"
				sentence = "the runner's link to the organisation is down and the run's egress audit is full, so this request was not sent; retry"
			}
			w.Header().Set("Retry-After", spoolRetryAfter)
			w.Header().Set("X-Should-Retry", "true")
		}
		slog.Warn("proxy refused a request its egress audit could not record", "reason", reasonAuditUnavailable, "cause", sentence, "err", err)
		p.refuseUnaudited(w, r, mitmHost, http.StatusServiceUnavailable, reasonAuditUnavailable, plain, sentence)
		return nil, nil
	}
	ctx = context.WithValue(context.WithValue(r.Context(), spoolTicketKey{}, id), usageTicketKey{}, usageID)
	if callID != uuid.Nil {
		ctx = context.WithValue(ctx, callTicketKey{}, callID)
	}
	if gitID != uuid.Nil {
		ctx = context.WithValue(ctx, gitTransferTicketKey{}, gitID)
	}
	return r.WithContext(ctx), func() {
		p.sink.release(id)
		p.releaseUsageRow(usageID)
		p.releaseGitTransfer(gitID)
		if callID != uuid.Nil { // a call record that went spent it already; one that did not is given back
			p.sink.release(callID)
		}
	}
}

// ruleSourceAuditRecordTooLarge marks the deny written for a request whose target is too long to record.
const ruleSourceAuditRecordTooLarge = "builtin:audit-record-too-large"

// tooLargeFieldBytes bounds each request string the too-large deny keeps.
const tooLargeFieldBytes = 512

// recordTooLarge writes a bounded deny for a request refused because its target cannot be recorded:
// the host, method and the start of the path (an MCP broker path redacted as every broker record is),
// never the query. It was never sent, so it needs no
// reservation; a spool with no room counts it as a refusal, as any unadmitted deny.
func (p *Proxy) recordTooLarge(r *http.Request, mitmHost string) {
	host, path := mitmHost, ""
	if r.URL != nil {
		path = r.URL.Path
		if host == "" {
			host = r.URL.Hostname()
		}
	}
	if host == "" {
		host = r.Host
	}
	if strings.HasPrefix(path, routeMCPBroker) {
		// A broker path names its binding: keep only what every broker record keeps.
		_, key, _ := strings.Cut(strings.TrimPrefix(path, routeMCPBroker), "/")
		path = mcpRedactedPath("", key)
	}
	clip := func(v string) string { return strings.ToValidUTF8(v[:min(len(v), tooLargeFieldBytes)], "") }
	p.sink.emit(decisionLog(egress.Request{RunID: p.runID, Host: clip(strings.ToLower(host)), Method: clip(strings.ToUpper(r.Method)),
		Path: clip(path), Time: p.now(), Relayed: p.relayLane(r.Context())}, egress.Deny, ruleSourceAuditRecordTooLarge))
}

// refuseUnaudited answers a request the audit could not record with its status
// and X-Wardyn-Reason: plain text on the forward lane, the SDK's error shape on a brokered
// route or an LLM or AWS host. ServeHTTP admits before it routes, so a
// brokered route is told by its path here.
func (p *Proxy) refuseUnaudited(w http.ResponseWriter, r *http.Request, mitmHost string, status int, reason, plainMsg, sentence string) {
	shape := shapePlain
	switch {
	case mitmHost != "":
		shape = p.shapeOfHost(mitmHost)
	case r.Method == http.MethodConnect || r.URL == nil:
	case r.URL.Host != "":
		shape = p.shapeOfHost(r.URL.Hostname())
	case strings.HasPrefix(r.URL.Path, llmAnthropicPrefix):
		host, _, _ := p.llmUpstream(anthropicHost)
		shape = routeShape(shapeAnthropic, host)
	case strings.HasPrefix(r.URL.Path, llmOpenAIPrefix):
		host, _, _ := p.llmUpstream(openaiHost)
		shape = routeShape(shapeOpenAI, host)
	}
	if shape == shapePlain {
		w.Header().Set(egressHeaderWardynReason, reason) // as writeProviderError sets it on the other shapes
		http.Error(w, plainMsg, status)
		return
	}
	writeProviderError(w, shape, status, reason, "wardyn: "+reason+": "+sentence, nil)
}

func (s *decisionSink) emitLocal(log egress.DecisionLog) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		// The spool takes nothing once the sink has closed: counted for closeLocal's summary, in place of its
		// request's reservation if it had one, so the two are not both counted.
		s.dropped.Add(1)
		s.drop(log.Request.AuditReservation)
		return
	}
	id := log.Request.AuditReservation
	held, live := s.reservations[id]
	pending := log.Decision == egress.Pending
	// Served: an allowed request, or any final record of an admitted one. A deny or a pending hold
	// without a live reservation was never sent.
	served := !pending && (live || log.Decision == egress.Allow)
	b, err := json.Marshal(log)
	if err == nil {
		b = maskDecisionBytes(b)
		err = json.Unmarshal(b, &log)
	}
	ctx, cancel := context.WithTimeout(context.Background(), spoolAppendTimeout)
	defer cancel()
	size := int64(len(b)) + 1024
	charged := false
	if err == nil && live && !pending && held.records > 0 && (!held.used || size <= held.bytes) {
		// The first record takes its reservation (sized for it); a follow-up record takes what is left,
		// capped at spoolFollowUpBytes after the first, and one of the record slots held for it.
		// release drops the rest.
		keep := held.bytes - size
		if !held.used {
			keep = min(max(keep, 0), spoolFollowUpBytes)
		}
		freed := held.bytes - keep
		held.bytes, held.used = keep, true
		held.records--
		s.reservations[id] = held
		charged = true
		// The append runs without s.mu, so concurrent decisions share one spool commit (runnerspool's
		// group commit) and admission does not wait behind it. freed stays held until the record is in
		// the spool's own count, so no admission sees that room twice.
		s.appending.Add(1)
		s.mu.Unlock()
		err = s.local.AppendAdmitted(ctx, log)
		s.mu.Lock()
		s.appending.Done()
		s.heldBytes -= freed
		s.heldRecords--
	} else if err == nil {
		depth, bytes, _, statErr := s.local.Stats(ctx)
		// A live reservation's own slots are its to fill, so only the others' count against this record.
		wantRecords := 1 - held.records
		switch {
		case statErr != nil:
			err = statErr
		case s.noRoom(depth, bytes, size, wantRecords):
			// A served record that does not fit is lost, not a refused admission: it is not counted as one.
			err = runnerspool.ErrFull
			if !served {
				if rerr := s.local.Refuse(ctx); rerr != nil {
					err = rerr // the refusal is not counted, so the record is counted below
				}
			}
		case served:
			err = s.local.AppendAdmitted(ctx, log) // the spool must not count it as a refusal either
		default:
			err = s.local.Append(ctx, log)
		}
	}
	if err == nil && charged && egress.CountsAsActivityFor(log, s.activityIgnore) {
		_ = runneractivity.Record(s.activityDir, held.epoch)
	}
	// A served request whose record did not land, for any reason, is an audit gap: it refuses all
	// later egress, and it is counted for closeLocal's summary, so a replay of the run fails on it. A deny
	// or a pending hold was never sent, and a full or broken spool still refuses at the next reservation;
	// one the spool neither took nor counted as a refusal (spoolCounted) is counted for the summary too.
	if err != nil && served {
		slog.Error("proxy lost the audit record of a served request; refusing further egress", "host", log.Request.Host, "rule_source", log.RuleSource, "err", err)
		s.localErr = err
		s.dropped.Add(1)
	} else if err != nil && !spoolCounted(err) {
		slog.Error("proxy could not spool a decision for a request it did not serve", "host", log.Request.Host, "rule_source", log.RuleSource, "err", err)
		s.dropped.Add(1)
	}
}

// spoolCounted reports whether err is the spool's full refusal and nothing else, the one answer to a record
// of a request that was not sent whose refusal the spool counted. Its group commit joins each record's answer
// to the batch's error, so a full refusal joined with a write error is one whose count may not have been kept.
func spoolCounted(err error) bool {
	for err != runnerspool.ErrFull {
		joined, ok := err.(interface{ Unwrap() []error })
		if !ok || len(joined.Unwrap()) != 1 {
			return false
		}
		err = joined.Unwrap()[0]
	}
	return true
}

// closeLocal closes the spool sink once closed is set and no admitted append runs (close). The spool takes
// nothing after this, so the records it will never hold are counted into one summary row first, the same
// egress:dropped-decisions-<n> row the run-token sink posts: each record emitted since the sink closed, each
// served record the spool did not take, and each dropped by the proxy (emitLocal, the blind-host cap), and one
// for each admitted request whose first record has not come, as it can come only now. A later record of a
// request whose first one landed is not counted. The summary is the spool's loss row (AppendLoss), the one
// record that may take the room kept for it; one that still does not fit is close's error, never a refusal.
func (s *decisionSink) closeLocal(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.dropped.Load()
	for _, held := range s.reservations {
		if !held.used {
			n++
		}
	}
	var summary error
	if n > 0 {
		log := droppedSummaryLog(n)
		log.Request.RunID = s.spoolRunID
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), spoolAppendTimeout)
		summary = s.local.AppendLoss(actx, log)
		cancel()
		if summary != nil {
			slog.Error("proxy could not spool the summary of the decisions it dropped at close", "dropped", n, "err", summary)
		}
	}
	return errors.Join(summary, s.local.Close(), s.writerLock.Close())
}

func configuredDecisionSink(cfg *Config, token *tokenSource, client *http.Client, out io.Writer) (*decisionSink, error) {
	if cfg.DecisionSink != nil {
		remote, err := newRemoteSink(cfg.RunID, *cfg.DecisionSink)
		if err != nil {
			return nil, err
		}
		remote.activityIgnore = cfg.ActivityIgnoreHosts
		return &decisionSink{remote: remote, out: out, spoolCalls: cfg.Trace != nil && cfg.Trace.SpoolCalls}, nil
	}
	if cfg.DecisionSpoolDir != "" {
		if err := preparedSpool(cfg.DecisionSpoolDir); err != nil {
			return nil, err
		}
		s, err := newLocalDecisionSink(cfg.DecisionSpoolDir, cfg.RunID, out)
		if s != nil {
			s.activityIgnore = cfg.ActivityIgnoreHosts
		}
		return s, err
	}
	s := newRunDecisionSink(cfg.RunID, cfg.ControlPlaneURL, token, cfg.DecisionBufferSize, client, out)
	if cfg.ReserveMustRecord {
		s.reserveAt = newReserver(cfg.ControlPlaneURL, token, client)
	}
	return s, nil
}

// preparedSpool refuses a spool directory wardyn-runnerd did not prepare. Only a wardyn-runnerd from 0.9.3-rc.2
// or older still sets decision_spool_dir, with this image when it follows its organisation: it creates the
// run's spool, state.json included, in its own state directory and mounts it there before the proxy starts. A
// directory without state.json is no mount, or one an engine that cannot see wardyn-runnerd's state directory
// made up: a spool opened there would never reach the organisation.
func preparedSpool(dir string) error {
	_, err := os.Lstat(filepath.Join(dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the run's audit spool %s holds no state.json, so wardyn-runnerd's spool for this run is not mounted there: "+
			"the Docker engine does not see wardyn-runnerd's state directory. Upgrade wardyn-runnerd, whose proxies then share no directory with it, "+
			"or share that directory with the engine", dir)
	}
	return err
}
