// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// histogramSpec names one latency histogram on /metrics and its buckets (upper bounds, in seconds). values is the
// closed label set written on every scrape, zeros included; nil writes only the values seen. label2 and values2 add
// an optional second label, written as the product of the two closed sets.
type histogramSpec struct {
	name, help, label string
	buckets           []float64
	values            []string
	label2            string
	values2           []string
}

// The phases of a command's overhead (metrics.execOverhead).
const (
	execPhaseStart = "start"
	execPhaseReply = "reply"
	execPhaseTotal = "total"
)

// The kinds of revocation wardyn_revocation_seconds times.
const (
	revocationNarrowingReadback = "narrowing_readback"
	revocationKill              = "kill"
	revocationSuspend           = "suspend"
)

// The start's phases, in order (metrics.runStarted).
const (
	startPhaseBeforeDispatch = "before_dispatch"
	startPhasePrepare        = "prepare"
	startPhaseCreate         = "create"
	startPhaseConfirm        = "confirm"
	startPhaseTotal          = "total"
)

// The start histogram's second label: the run's confinement class, or startClassUnknown when it has none.
const startClassUnknown = "unknown"

var startClasses = []string{string(types.CC1), string(types.CC2), string(types.CC3), startClassUnknown}

var (
	routeSeconds = histogramSpec{
		name: "wardyn_http_request_seconds",
		help: "Time wardynd took to answer a request, by the route pattern it matched (unmatched when none did). " +
			"An attach or stream counts its whole session.",
		label:   "route",
		buckets: []float64{0.005, 0.025, 0.1, 0.5, 2.5, 10},
	}
	startPhaseSeconds = histogramSpec{
		name: "wardyn_run_start_phase_seconds",
		help: "Time a run that reached RUNNING spent in each phase of its start: before_dispatch (creation to dispatch, " +
			"any pool queue wait included), prepare (dispatch to the sandbox create), create (the runner's create), " +
			"confirm (the proxy's confirmation and the move to RUNNING) and total (creation to RUNNING), by the run's " +
			"confinement class (CC1, CC2, CC3, or unknown).",
		label:   "phase",
		buckets: []float64{0.25, 0.5, 1, 2, 4, 8, 15, 30, 60, 300},
		values:  []string{startPhaseBeforeDispatch, startPhasePrepare, startPhaseCreate, startPhaseConfirm, startPhaseTotal},
		label2:  "confinement_class",
		values2: startClasses,
	}
	execOverheadSeconds = histogramSpec{
		name: "wardyn_run_exec_overhead_seconds",
		help: "Time wardynd spent on a POST /runs/{id}/exec outside the command: from the request to the runner starting " +
			"the command (start), from the command's end to the reply (reply), and both (total). On Kubernetes, start " +
			"includes the exec container's start.",
		label:   "phase",
		buckets: []float64{0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 10},
		values:  []string{execPhaseStart, execPhaseReply, execPhaseTotal},
	}
	revocationSeconds = histogramSpec{
		name: "wardyn_revocation_seconds",
		help: "Time a change that takes access away took to be confirmed, by kind. narrowing_readback is a live egress " +
			"edit that narrowed a running proxy in place: from the edit's start until the proxy's answer was confirmed. " +
			"An edit that replaced the proxy instead (the revive path), and one that was refused or undone, is not counted. " +
			"kill is a person's kill (POST /runs/{id}/kill) or an agent's kill of its child run: from the request until the run's credentials were revoked and its sandbox and that " +
			"sandbox's proxy was confirmed stopped (MCP sandboxes are ended but not confirmed); a kill queued for an " +
			"offline runner, one that failed a step, and one whose stop was not confirmed in time are not counted. " +
			"suspend is a person's suspension: from its start until this replica dropped the sessions it reuses without a " +
			"store read. Each replica records its own, so the slowest replica's is the bound. It includes the replicas' " +
			"clock difference. A replica that missed the notice records nothing and stops reusing such a session within " +
			"30 seconds.",
		label:   "kind",
		buckets: []float64{0.1, 0.5, 1, 2, 5, 15, 60},
		values:  []string{revocationNarrowingReadback, revocationKill, revocationSuspend},
	}
	warmStartSeconds = histogramSpec{
		name: "wardyn_run_start_warm_seconds",
		help: "Time a run that reached RUNNING on a driver with warm pools spent in the runner's create and in its whole " +
			"start (creation to RUNNING), by what the start made of the pools: claimed (it took a Ready placeholder), " +
			"no_ready (it fit a pool with no placeholder to take) or no_fit (it fit no pool). Runs of a driver with no " +
			"pools are not counted.",
		label:   "phase",
		buckets: []float64{0.25, 0.5, 1, 2, 4, 8, 15, 30, 60, 300},
		values:  []string{startPhaseCreate, startPhaseTotal},
		label2:  "warm_pool",
		values2: []string{runner.WarmPoolClaimed, runner.WarmPoolNoReady, runner.WarmPoolNoFit},
	}
	decisionRecordSeconds = histogramSpec{
		name: "wardyn_egress_decision_record_seconds",
		help: "Time from a run's proxy taking a request to wardynd writing its egress decision row to the audit log, " +
			"by decision, for proxies that post to wardynd directly (a runner's spooled rows, and a row kept in the " +
			"audit spool and written by its drain, are not counted). A decision whose row could not be saved is not " +
			"counted. A held request's wait for its approval is included. Clocks that disagree read as 0.",
		label:   "decision",
		buckets: []float64{0.01, 0.05, 0.25, 1, 5, 30, 120},
		values:  []string{string(egress.Allow), string(egress.Deny), string(egress.Pending)},
	}
)

// latencyHist is one histogramSpec's counts. The zero value is ready. It has its own lock, not metrics.mu: the
// route series is recorded on every request.
type latencyHist struct {
	mu     sync.Mutex
	counts map[string][]int64 // per label value, one slot per bucket
	sum    map[string]float64
	n      map[string]int64
}

// latencyHists are the histograms on metrics.
type latencyHists struct {
	route, startPhase, warmStart, decisionRecord, execOverhead, revocation latencyHist
}

// histKey is the map key of one series: value alone, or value and value2 when the spec has a second label.
func histKey(spec *histogramSpec, value, value2 string) string {
	if spec.label2 == "" {
		return value
	}
	return value + "\x00" + value2
}

func (h *latencyHist) observe(spec *histogramSpec, value string, d time.Duration) {
	h.observe2(spec, value, "", d)
}

func (h *latencyHist) observe2(spec *histogramSpec, value, value2 string, d time.Duration) {
	value = histKey(spec, value, value2)
	sec := max(d.Seconds(), 0)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.counts == nil {
		h.counts, h.sum, h.n = map[string][]int64{}, map[string]float64{}, map[string]int64{}
	}
	c := h.counts[value]
	if c == nil {
		c = make([]int64, len(spec.buckets))
		h.counts[value] = c
	}
	for i, le := range spec.buckets {
		if sec <= le {
			c[i]++
		}
	}
	h.sum[value] += sec
	h.n[value]++
}

// write appends the histogram. Label values are route patterns from this package's router and the closed sets
// above, never request input.
func (h *latencyHist) write(w io.Writer, spec *histogramSpec) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", spec.name, spec.help, spec.name)
	values := spec.values
	if values == nil {
		values = slices.Sorted(maps.Keys(h.n))
	}
	values2 := []string{""}
	if spec.label2 != "" {
		values2 = spec.values2
	}
	for _, v := range values {
		for _, v2 := range values2 {
			k := histKey(spec, v, v2)
			lbl := fmt.Sprintf("%s=%q", spec.label, v)
			if spec.label2 != "" {
				lbl += fmt.Sprintf(",%s=%q", spec.label2, v2)
			}
			for i, le := range spec.buckets {
				var c int64
				if h.counts[k] != nil {
					c = h.counts[k][i]
				}
				fmt.Fprintf(w, "%s_bucket{%s,le=\"%g\"} %d\n", spec.name, lbl, le, c)
			}
			fmt.Fprintf(w, "%s_bucket{%s,le=\"+Inf\"} %d\n", spec.name, lbl, h.n[k])
			fmt.Fprintf(w, "%s_sum{%s} %g\n", spec.name, lbl, h.sum[k])
			fmt.Fprintf(w, "%s_count{%s} %d\n", spec.name, lbl, h.n[k])
		}
	}
}

// runStarted records a run's start phases when it reaches RUNNING, from the times dispatch stamped, under the run's
// confinement class (unknown when it has none). The label is the run's stored class, never request input.
func (m *metrics) runStarted(class types.ConfinementClass, created, dispatched, createStart, createEnd, running time.Time) {
	c := startClassUnknown
	if class.Rank() > 0 {
		c = string(class)
	}
	h, s := &m.latency.startPhase, &startPhaseSeconds
	h.observe2(s, startPhaseBeforeDispatch, c, dispatched.Sub(created))
	h.observe2(s, startPhasePrepare, c, createStart.Sub(dispatched))
	h.observe2(s, startPhaseCreate, c, createEnd.Sub(createStart))
	h.observe2(s, startPhaseConfirm, c, running.Sub(createEnd))
	h.observe2(s, startPhaseTotal, c, running.Sub(created))
}

// warmStarted records the create and total time of a run that reached RUNNING on a driver with warm pools, under what
// the start made of them (runner.Sandbox.WarmPool). An empty or unknown outcome is not counted, so a driver with no
// pools adds nothing.
func (m *metrics) warmStarted(outcome string, created, createStart, createEnd, running time.Time) {
	if !slices.Contains(warmStartSeconds.values2, outcome) {
		return
	}
	h, s := &m.latency.warmStart, &warmStartSeconds
	h.observe2(s, startPhaseCreate, outcome, createEnd.Sub(createStart))
	h.observe2(s, startPhaseTotal, outcome, running.Sub(created))
}

// decisionRecorded records one egress decision row's time from the proxy's request stamp to its record. A row that
// was not kept, a row with no stamp, or a decision outside the closed set, is not counted.
func (m *metrics) decisionRecorded(kept bool, d egress.Decision, taken, recorded time.Time) {
	if !kept || taken.IsZero() || !slices.Contains(decisionRecordSeconds.values, string(d)) {
		return
	}
	m.latency.decisionRecord.observe(&decisionRecordSeconds, string(d), recorded.Sub(taken))
}

// execOverhead records the time wardynd spent on one command that ran and was answered 200: entered to started (the
// runner started the command), ended (the command's output was read) to answered, and the two together. The command's
// own time is in none of them.
func (m *metrics) execOverhead(entered, started, ended, answered time.Time) {
	h, s := &m.latency.execOverhead, &execOverheadSeconds
	start, reply := started.Sub(entered), answered.Sub(ended)
	h.observe(s, execPhaseStart, start)
	h.observe(s, execPhaseReply, reply)
	h.observe(s, execPhaseTotal, start+reply)
}

// narrowingConfirmed records the time from an in-place egress edit's start to the confirmation of its readback.
func (m *metrics) narrowingConfirmed(d time.Duration) {
	m.latency.revocation.observe(&revocationSeconds, revocationNarrowingReadback, d)
}

// killConfirmed records the time from a person's kill request, or an agent's kill of its child run, to the confirmation
// that the run's sandbox, and so its proxy, is stopped, the revokes having finished first.
func (m *metrics) killConfirmed(d time.Duration) {
	m.latency.revocation.observe(&revocationSeconds, revocationKill, d)
}

// suspendObserved records the time from a person's suspension's start to this replica dropping the sessions it
// reuses without a store read. A replica's clock behind the start's reads as zero.
func (m *metrics) suspendObserved(d time.Duration) {
	m.latency.revocation.observe(&revocationSeconds, revocationSuspend, max(d, 0))
}

// writeLatency appends the histograms.
func (m *metrics) writeLatency(w io.Writer) {
	m.latency.route.write(w, &routeSeconds)
	m.latency.startPhase.write(w, &startPhaseSeconds)
	m.latency.warmStart.write(w, &warmStartSeconds)
	m.latency.decisionRecord.write(w, &decisionRecordSeconds)
	m.latency.execOverhead.write(w, &execOverheadSeconds)
	m.latency.revocation.write(w, &revocationSeconds)
}

// timeRoute records each request's time in wardyn_http_request_seconds under the route pattern chi matched, read
// once the handler has returned (the pattern is complete only then). A path no route matched is "unmatched", so a
// scan of random paths adds one series, not one per path.
func (s *Server) timeRoute(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// In a defer, so a request whose handler panicked is timed too, ErrAbortHandler's re-panic included.
		defer func() {
			route := "unmatched"
			if rctx := chi.RouteContext(r.Context()); rctx != nil && rctx.RoutePattern() != "" {
				route = rctx.RoutePattern()
			}
			s.metrics.latency.route.observe(&routeSeconds, route, time.Since(start))
		}()
		next.ServeHTTP(w, r)
	})
}
