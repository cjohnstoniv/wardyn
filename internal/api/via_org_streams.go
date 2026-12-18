// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Per-run bounds of the via_org egress (design 0.9 §7.3): 16 concurrent streams, 8 GiB in total and
// a 10 minute idle timeout, constants and not knobs. Every open stream of a run ends when the run
// ends or is kept (its lease lapsed), or its runner goes offline; the run's engine is released then.
// The byte total is the run's: it outlives those releases and is dropped only when the run ends.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	viaOrgMaxStreams  = 16
	viaOrgMaxBytes    = int64(8) << 30
	viaOrgIdleTimeout = 10 * time.Minute
	viaOrgWatchPeriod = 5 * time.Second
)

// Test seams only: production reads the constants.
var (
	viaOrgByteCap    = viaOrgMaxBytes
	viaOrgIdle       = viaOrgIdleTimeout
	viaOrgWatchEvery = viaOrgWatchPeriod
)

// viaOrgState is this process's via_org runs, keyed by run id.
type viaOrgState struct {
	mu   sync.Mutex
	runs map[uuid.UUID]*viaOrgRun
	// spent is each run's via_org byte total: a ledger apart from the run's state, engine and
	// streams, kept through every release and dropped only when the run ends. It is this
	// process's: a wardynd restart, or a request served by another replica, starts from zero.
	spent map[uuid.UUID]*atomic.Int64
	// dial and lookupIP replace the network for tests; nil in production.
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)
	lookupIP func(host string) ([]net.IP, error)
}

// viaOrgRun is one run's engine and open streams.
type viaOrgRun struct {
	id, runner uuid.UUID
	token      atomic.Pointer[string]
	done       chan struct{}

	mu     sync.Mutex // the engine build and its generation; taken before smu, never after
	engine *viaOrgGen
	routes []proxy.ViaOrgRoute
	slot   store.PolicySlot // the run's policy generation slot engine was built at (viaOrgEngine)
	// upstreamRefused holds each build refused for the site's upstream proxy, a refused host or an upstream that
	// could not be resolved, by the setting it read.
	upstreamRefused map[viaOrgUpstreamSetting]error
	// grants holds the run's grants viaOrgGrant has read and checked as this run's via_org grants, by id, under
	// viaOrgState.mu. Grant rows never change under a state (TestCredentialGrantsStayInsertOnly: only a move's commit
	// records a delivery, and it moves the run off this state's runner), so a row read once answers this state's
	// later requests; a grant not held is read. The set goes with the state.
	grants map[uuid.UUID]types.CredentialGrant

	smu       sync.Mutex
	streams   map[*viaOrgStream]struct{}
	closed    bool
	idleSince time.Time
	bytes     *atomic.Int64 // the run's entry in viaOrgState.spent

	// The bounds, read once when the run's state starts.
	byteCap      int64
	idle, period time.Duration
}

// viaOrgGen is one engine generation of a run. A stream is admitted only to the run's current
// generation (open), and a retired generation's engine closes only once every stream admitted to
// it has returned, so its decision sink and masking corpus outlive their last producer.
type viaOrgGen struct {
	engine *proxy.ViaOrgEngine
	active sync.WaitGroup
}

// viaOrgStream is one forwarded request in flight.
type viaOrgStream struct {
	ctx    context.Context
	cancel context.CancelFunc
	run    *viaOrgRun
	gen    *viaOrgGen
	last   atomic.Int64 // unix nanoseconds of the last byte either way
}

// viaOrgDialTimeout bounds one dial of a via_org engine, and all of one host's addresses together.
const viaOrgDialTimeout = 30 * time.Second

func (s *Server) viaOrgDial(ctx context.Context, network, addr string) (net.Conn, error) {
	if s.viaOrg.dial != nil {
		return s.viaOrg.dial(ctx, network, addr)
	}
	return (&net.Dialer{Timeout: viaOrgDialTimeout}).DialContext(ctx, network, addr)
}

func (s *Server) viaOrgLookupIP(host string) ([]net.IP, error) {
	if s.viaOrg.lookupIP != nil {
		return s.viaOrg.lookupIP(host)
	}
	return net.DefaultResolver.LookupIP(context.Background(), "ip", host)
}

// viaOrgRunFor is the run's via_org state, started on its first request with its liveness watch.
// false when the run's state belongs to another runner.
func (s *Server) viaOrgRunFor(runID, runner uuid.UUID) (*viaOrgRun, bool) {
	s.viaOrg.mu.Lock()
	defer s.viaOrg.mu.Unlock()
	if run, ok := s.viaOrg.runs[runID]; ok {
		return run, run.runner == runner
	}
	if s.viaOrg.runs == nil {
		s.viaOrg.runs = map[uuid.UUID]*viaOrgRun{}
	}
	if s.viaOrg.spent == nil {
		s.viaOrg.spent = map[uuid.UUID]*atomic.Int64{}
	}
	spent, ok := s.viaOrg.spent[runID]
	if !ok {
		spent = new(atomic.Int64)
		s.viaOrg.spent[runID] = spent
	}
	run := &viaOrgRun{id: runID, runner: runner, bytes: spent, done: make(chan struct{}), streams: map[*viaOrgStream]struct{}{}, idleSince: time.Now(),
		byteCap: viaOrgByteCap, idle: viaOrgIdle, period: viaOrgWatchEvery}
	s.viaOrg.runs[runID] = run
	// Background work, so a stopping daemon waits for the watcher and the engine close it starts.
	s.goBackground(func() { s.watchViaOrgRun(run) })
	return run, true
}

// viaOrgHeldGrant is grantID as this replica's via_org state of runID holds it (viaOrgRun.grants).
func (s *Server) viaOrgHeldGrant(runID, grantID uuid.UUID) (types.CredentialGrant, bool) {
	s.viaOrg.mu.Lock()
	defer s.viaOrg.mu.Unlock()
	run := s.viaOrg.runs[runID]
	if run == nil {
		return types.CredentialGrant{}, false
	}
	g, ok := run.grants[grantID]
	return g, ok
}

// holdViaOrgGrant keeps g, which viaOrgGrant read and checked, for run's later requests; one that is not this run's via_org grant is never held.
func (s *Server) holdViaOrgGrant(run *viaOrgRun, g types.CredentialGrant) {
	if g.RunID != run.id || g.Delivery != types.GrantDeliveryViaOrg {
		return
	}
	s.viaOrg.mu.Lock()
	defer s.viaOrg.mu.Unlock()
	if run.grants == nil {
		run.grants = map[uuid.UUID]types.CredentialGrant{}
	}
	run.grants[g.ID] = g
}

func (run *viaOrgRun) isClosed() bool {
	run.smu.Lock()
	defer run.smu.Unlock()
	return run.closed
}

// open admits one stream to gen under the run's bounds, or names the bound it would cross. retired
// is true when gen is no longer the run's generation: the caller takes the current one and asks again.
func (run *viaOrgRun) open(parent context.Context, gen *viaOrgGen) (st *viaOrgStream, refused string, retired bool) {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.engine != gen {
		return nil, "", true
	}
	run.smu.Lock()
	defer run.smu.Unlock()
	switch {
	case run.closed:
		return nil, "the run's via_org egress is closed", false
	case len(run.streams) >= viaOrgMaxStreams:
		return nil, "the run already has 16 via_org streams open", false
	case run.bytes.Load() >= run.byteCap:
		return nil, "the run has moved its 8 GiB of via_org traffic", false
	}
	ctx, cancel := context.WithCancel(parent)
	st = &viaOrgStream{ctx: ctx, cancel: cancel, run: run, gen: gen}
	st.last.Store(time.Now().UnixNano())
	run.streams[st] = struct{}{}
	gen.active.Add(1)
	return st, "", false
}

func (run *viaOrgRun) release(st *viaOrgStream) {
	st.cancel()
	run.smu.Lock()
	delete(run.streams, st)
	if len(run.streams) == 0 {
		run.idleSince = time.Now()
	}
	run.smu.Unlock()
	st.gen.active.Done()
}

// moved counts n bytes of a stream; past the run's total the stream is ended.
func (st *viaOrgStream) moved(n int) bool {
	st.last.Store(time.Now().UnixNano())
	if st.run.bytes.Add(int64(n)) > st.run.byteCap {
		st.cancel()
		return false
	}
	return true
}

// watchViaOrgRun keeps the run's state until the run ends. A stream idle past the timeout is ended;
// while the run is away (kept, idle-paused, its runner offline, or two reads of it failing in a row) every stream
// is ended and the engine released, and so is an engine idle with no stream; the run's byte total is kept through all of these. The
// state, and with it the total, is dropped only when the run ends (the bounds are per run). An engine
// whose run's policy generation moved is retired with its streams (retireViaOrgStale), so a replica that gets no new
// request does not keep streaming under the old rules; a failed read of the generation counts as a failed read of the run.
func (s *Server) watchViaOrgRun(run *viaOrgRun) {
	t := time.NewTicker(run.period)
	defer t.Stop()
	misses := 0 // consecutive reads of the run that failed
	for {
		select {
		case <-run.done:
			return
		case <-s.cfg.BaseCtx.Done():
			s.releaseViaOrgRun(run, true, false)
			return
		case <-t.C:
		}
		status := s.viaOrgRunState(run)
		if status == viaOrgRunLive && s.retireViaOrgStale(run) {
			status = viaOrgRunUnreadable
		}
		if status == viaOrgRunUnreadable {
			// One failed read is a database blip, not an answer: closing every relayed stream on it would cut a
			// run's streams for nothing. A second in a row is treated as the run being away.
			if misses++; misses < 2 {
				continue
			}
			status = viaOrgRunAway
		} else {
			misses = 0
		}
		switch status {
		case viaOrgRunEnded:
			s.releaseViaOrgRun(run, true, true)
			return
		case viaOrgRunMoved:
			s.releaseViaOrgRun(run, true, false)
			return
		case viaOrgRunAway:
			s.releaseViaOrgRun(run, false, false)
		default:
			if gen := run.closeIdle(time.Now()); gen != nil {
				s.goBackground(func() { closeViaOrgGen(run.id, gen) })
			}
		}
	}
}

// retireViaOrgStale retires the run's engine and ends its streams when the run's policy generation slot has moved
// past the one the engine was built at, as the request path does (viaOrgEngine). A run with no engine reads nothing.
// unread is true when the slot could not be read: the caller counts it as a failed read of the run.
func (s *Server) retireViaOrgStale(run *viaOrgRun) (unread bool) {
	run.mu.Lock()
	built := run.engine != nil
	run.mu.Unlock()
	if !built {
		return false
	}
	slot, err := s.viaOrgPolicySlot(s.cfg.BaseCtx, run.id)
	if err != nil {
		return true
	}
	// A request may have rebuilt the engine since the read; one built at this slot or later is kept.
	run.mu.Lock()
	var gen *viaOrgGen
	if run.engine != nil && viaOrgSlotNewer(slot, run.slot) {
		gen = run.retireStale()
	}
	run.mu.Unlock()
	if gen != nil {
		s.goBackground(func() { closeViaOrgGen(run.id, gen) })
	}
	return false
}

// closeIdle ends every stream idle past the timeout and, when the run has had nothing open that long,
// retires its engine generation and returns it for the caller to close. The check and the retire are one
// step under both locks, so a stream admitted after a check is never cut by it.
func (run *viaOrgRun) closeIdle(now time.Time) *viaOrgGen {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.smu.Lock()
	defer run.smu.Unlock()
	for st := range run.streams {
		if now.Sub(time.Unix(0, st.last.Load())) > run.idle {
			st.cancel()
		}
	}
	if run.closed || len(run.streams) > 0 || now.Sub(run.idleSince) <= run.idle {
		return nil
	}
	gen := run.engine
	run.engine = nil
	return gen
}

// retireStale retires the run's engine, built at an older policy generation slot, and ends its streams, as
// releaseViaOrgEngineOf does on the replica that stored the revive; it returns the generation for the caller to
// close, or nil when there is none. The caller holds mu, so no stream is admitted to it after this.
func (run *viaOrgRun) retireStale() *viaOrgGen {
	gen := run.engine
	if gen == nil {
		return nil
	}
	run.engine = nil
	run.smu.Lock()
	for st := range run.streams {
		st.cancel()
	}
	run.smu.Unlock()
	return gen
}

type viaOrgRunStatus int

const (
	viaOrgRunLive       viaOrgRunStatus = iota
	viaOrgRunAway                       // kept, idle-paused, or its runner offline: nothing may stream
	viaOrgRunUnreadable                 // the run could not be read: away only once it fails twice in a row
	viaOrgRunMoved                      // placed on another runner: this runner's state is dropped
	viaOrgRunEnded                      // terminal or gone: the state and the run's byte total are dropped
)

// viaOrgRunState reads where the run stands for its via_org egress.
func (s *Server) viaOrgRunState(run *viaOrgRun) viaOrgRunStatus {
	got, err := s.cfg.Store.GetRun(s.cfg.BaseCtx, run.id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return viaOrgRunEnded
	case err != nil:
		return viaOrgRunUnreadable
	case isTerminalRunState(got.State):
		return viaOrgRunEnded
	case got.RunnerID == nil || *got.RunnerID != run.runner:
		return viaOrgRunMoved
	// A waiting pause is parked on a request nobody has answered yet, which may be a request this run's org engine
	// holds open: ending its stream would leave the answer nothing to release. A run paused for any other reason is away.
	case runIsKept(got) || (got.PausedAt != nil && got.PausedReason != types.PauseWaiting) || (s.cfg.RunnerOnline != nil && !s.cfg.RunnerOnline(run.runner)):
		return viaOrgRunAway
	}
	return viaOrgRunLive
}

// releaseViaOrgRun cancels every open stream of the run and releases its engine. final also drops
// the run's state; retire, only for a run that has ended, drops its byte total too.
func (s *Server) releaseViaOrgRun(run *viaOrgRun, final, retire bool) {
	// Retire the generation first: from here no stream can be admitted to it.
	run.mu.Lock()
	gen := run.engine
	run.engine = nil
	run.mu.Unlock()
	if gen != nil {
		s.goBackground(func() { closeViaOrgGen(run.id, gen) })
	}
	run.smu.Lock()
	if run.closed {
		run.smu.Unlock()
		return
	}
	if final {
		run.closed = true
		close(run.done)
		s.viaOrg.mu.Lock()
		if s.viaOrg.runs[run.id] == run {
			delete(s.viaOrg.runs, run.id)
		}
		if retire {
			delete(s.viaOrg.spent, run.id)
		}
		s.viaOrg.mu.Unlock()
	}
	for st := range run.streams {
		st.cancel()
	}
	run.smu.Unlock()
}

// releaseViaOrgEngineOf releases runID's engine on this replica and ends its open streams, as a run away is released
// (releaseViaOrgRun's away form): the run keeps its state and byte total, and its next request builds a fresh engine
// from the configuration as it stands then. Two callers use it: a withdrawn grant (ado_run_pat_withdraw.go), and a
// stored revive, a restart or an egress edit (run_revive_after_claim.go), where no engine built from the earlier config
// may serve again. After a revive, another replica's engine is retired at its next request, which reads the newer
// policy generation (viaOrgEngine); after a withdraw, another replica's engine keeps its copy until its own next resolve. The run is looked up under s.viaOrg's lock, which is let go before
// releaseViaOrgRun takes the run's own locks, as endViaOrgRunner does: releaseViaOrgRun's final form takes s.viaOrg's
// lock under the run's smu, so holding it here would invert that order.
func (s *Server) releaseViaOrgEngineOf(runID uuid.UUID) {
	s.viaOrg.mu.Lock()
	run := s.viaOrg.runs[runID]
	s.viaOrg.mu.Unlock()
	if run != nil {
		s.releaseViaOrgRun(run, false, false)
	}
}

// closeViaOrgGen closes a retired generation's engine once every stream admitted to it has returned
// (they were cancelled): its sink and masking corpus stay alive for their last producer, and the
// engine keeps them until its sink has posted every queued row (proxy.Server.Shutdown).
func closeViaOrgGen(runID uuid.UUID, gen *viaOrgGen) {
	gen.active.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := gen.engine.Close(ctx); err != nil {
		slog.Warn("api: close a via_org engine", slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}

// endViaOrgRunner ends every open via_org stream of a runner that went offline; each run keeps its
// state and byte total for when the runner is back.
func (s *Server) endViaOrgRunner(runner uuid.UUID) {
	s.viaOrg.mu.Lock()
	var runs []*viaOrgRun
	for _, run := range s.viaOrg.runs {
		if run.runner == runner {
			runs = append(runs, run)
		}
	}
	s.viaOrg.mu.Unlock()
	for _, run := range runs {
		s.releaseViaOrgRun(run, false, false)
	}
}

// viaOrgCountingBody counts the sandbox's request body against the run's bounds.
type viaOrgCountingBody struct {
	io.ReadCloser
	st *viaOrgStream
}

func (b *viaOrgCountingBody) Read(p []byte) (int, error) {
	if err := b.st.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := b.ReadCloser.Read(p)
	if n > 0 && !b.st.moved(n) {
		return n, context.Canceled
	}
	return n, err
}

// viaOrgCountingWriter counts the response against the run's bounds.
type viaOrgCountingWriter struct {
	http.ResponseWriter
	st *viaOrgStream
}

func (w *viaOrgCountingWriter) Write(p []byte) (int, error) {
	if err := w.st.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.ResponseWriter.Write(p)
	if n > 0 && !w.st.moved(n) {
		return n, context.Canceled
	}
	return n, err
}

func (w *viaOrgCountingWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w *viaOrgCountingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
