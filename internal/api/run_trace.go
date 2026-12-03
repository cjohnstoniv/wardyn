// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Run tracing: a traced run gets one W3C trace id at create, its proxy and the otlp sink put every span under it,
// and its sandbox is told the run span so an app's own spans nest under the run.

// runTraceOTLPRoute is the run proxy's route for the sandbox's own trace export.
const runTraceOTLPRoute = "/wardyn/v1/otlp/v1/traces"

// runTraceID is the trace id a new run gets: "" unless features.run_tracing is on and the otlp sink exports spans,
// else a fresh random one. Never the caller's: a request's own trace becomes a link on the run span at the sink,
// after the sinks' masking. A site config that cannot be read leaves the run untraced.
func (s *Server) runTraceID(ctx context.Context) string {
	if !s.cfg.TraceSpans || s.cfg.Store == nil {
		return ""
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		slog.WarnContext(ctx, "run create: the site config could not be read, so the run is not traced", slog.Any("err", err))
		return ""
	}
	if !siteFeatureOn(sc, featureRunTracing) {
		return ""
	}
	return tracectx.NewTraceID()
}

// runTraceStart records a traced run's trace: the one row the otlp sink makes the run span from. Nothing for an
// untraced run. Dispatch writes it once the run's masking manifest is complete, so the run is covered and the sinks
// stamp its correlation id (data.correlation_id) beside the trace id (data.trace_id): a W3C traceparent there links
// the run span to the caller's span. The stored row carries no data, so a person's erasure of the id reaches it.
//
// A run that dispatch starts without call tracing (TraceDropCause) gets its run.trace.drop row right after: a span in
// its trace, written once the run is claimed.
func (s *Server) runTraceStart(ctx context.Context, run types.AgentRun) {
	if run.TraceID == "" {
		return
	}
	if m := traceRootOf(ctx); m != nil {
		m.written.Store(true)
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.trace.start", run.ID.String(), "success", json.RawMessage("{}")))
	if run.TraceDropCause != "" {
		e := &remote.ProxySettingError{Setting: runnerwire.ProxySettingTrace, ProxyImage: run.TraceDropCause == traceDropProxyImage}
		if run.RunnerID != nil && e.ProxyImage {
			// The digest remedy only for a runner known to carry release digests; one gone from this server gets none.
			if caps, ok := s.runnerLastCaps(*run.RunnerID); ok {
				e.DigestPin = remote.ProxyDigestPin(caps.Version)
			}
		}
		s.recordTraceDrop(ctx, run, e)
	}
}

// recordTraceDrop writes run's run.trace.drop row: e is why its runner cannot carry the trace, and names the cause.
func (s *Server) recordTraceDrop(ctx context.Context, run types.AgentRun, e *remote.ProxySettingError) {
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.trace.drop", run.ID.String(), "success",
		mustJSON(map[string]any{"cause": traceDropCause(e), "note": e.Error()})))
}

// runCarriesTrace reports whether run's proxy and sandbox get its trace context: a traced run that dispatch did not
// start without call tracing (TraceDropCause).
func runCarriesTrace(run types.AgentRun) bool { return run.TraceID != "" && run.TraceDropCause == "" }

// Every traced run gets exactly one root, so no span of its trace names a parent the collector never gets. A run
// that ends before its masking is complete gets the root where it ends, before the sinks hold its masking, so that
// root carries no caller link. The two owners never overlap: a run that left QUEUED or PENDING for an end was never
// claimed for dispatch (runTraceRootUndispatched), and a run dispatch claimed is dispatch's (endDispatchTraceRoot),
// unless wardynd stopped mid-dispatch: then the reconcile pass that ends it from STARTING writes any root still missing
// (runTraceRootStranded).

// traceRootMark is a dispatch's record of its run's root: claimed once claimDispatch has won the run, written once
// runTraceStart has written the root.
type traceRootMark struct{ claimed, written atomic.Bool }

type traceRootKey struct{}

// withTraceRoot is ctx carrying a new mark for one dispatch, and the mark.
func withTraceRoot(ctx context.Context) (context.Context, *traceRootMark) {
	m := &traceRootMark{}
	return context.WithValue(ctx, traceRootKey{}, m), m
}

func traceRootOf(ctx context.Context) *traceRootMark {
	m, _ := ctx.Value(traceRootKey{}).(*traceRootMark)
	return m
}

// endDispatchTraceRoot is dispatchRun's last step: a run the dispatch claimed whose root runTraceStart never wrote,
// because the dispatch failed or was killed before the run's masking was complete, gets it here.
func (s *Server) endDispatchTraceRoot(ctx context.Context, run types.AgentRun, m *traceRootMark) {
	if m.claimed.Load() && !m.written.Load() {
		s.runTraceStart(ctx, run)
	}
}

// runTraceRootTimeout bounds the read and the write of an undispatched run's root.
const runTraceRootTimeout = 10 * time.Second

// runTraceRootUndispatched writes the root of a traced run that ended from QUEUED or PENDING: no dispatch claimed it,
// so nothing else ever will. Every writer of such an end calls it once its own transition won. With tracing off on
// this server it reads nothing.
func (s *Server) runTraceRootUndispatched(runID uuid.UUID, from, to types.RunState) {
	if !s.cfg.TraceSpans || s.cfg.Store == nil || !to.IsTerminal() || from != types.RunQueued && from != types.RunPending {
		return
	}
	base := s.cfg.BaseCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, runTraceRootTimeout)
	defer cancel()
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		slog.WarnContext(ctx, "api: a run that ended before dispatch could not be read, so its trace has no root",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return
	}
	s.runTraceStart(ctx, run)
}

// runTraceRootStranded writes the root of a traced run that a reconcile pass ended from STARTING (cur is the run as
// read before that end). Its dispatch claimed it, then wardynd stopped before the dispatch's own end could write the
// root (endDispatchTraceRoot), so nothing else ever will. A run whose masking completed before the stop already has
// its run.trace.start row and gets none. A store that cannot answer, or a probe that fails, still writes: a repeated
// root is the same run span (tracectx.RunSpanID), a missing one leaves the trace without its root. A ctx that carries
// a dispatch's mark belongs to that dispatch, which settles the root itself.
func (s *Server) runTraceRootStranded(ctx context.Context, cur types.AgentRun) {
	if !s.cfg.TraceSpans || cur.TraceID == "" || cur.State != types.RunStarting || traceRootOf(ctx) != nil {
		return
	}
	if m, ok := s.cfg.Store.(store.RunAuditMatcher); ok {
		found, err := m.HasRunAuditEvent(ctx, cur.ID, store.AuditFilter{Action: "run.trace.start"})
		if err == nil && found {
			return
		}
		if err != nil {
			slog.WarnContext(ctx, "api: a stranded run's trace root could not be looked up, so it is written",
				slog.String("run_id", cur.ID.String()), slog.Any("err", err))
		}
	}
	s.runTraceStart(ctx, cur)
}

// auditRunCreated writes the rows that follow a run's run.create row: its components.
func (s *Server) auditRunCreated(ctx context.Context, run types.AgentRun, actorType types.ActorType, actor string, comps runComponents) {
	s.auditRunComponents(ctx, run.ID, actorType, actor, comps)
}

// runTraceExport reports whether a traced run's own spans can reach the collector: the otlp sink relays them
// (sandbox_traces) and the run's data_out rule lets content leave. The env's exporter variables and the proxy's
// export_spans both follow it, so an app is never pointed at a relay that would refuse it.
func (s *Server) runTraceExport(run types.AgentRun, policy types.RunPolicySpec) bool {
	return runCarriesTrace(run) && s.cfg.SandboxTraces && policy.DataOut.DataOut() == types.TransferAllowed
}

// applyRunTraceEnv gives a traced run's sandbox its trace context: TRACEPARENT names the run span
// and OTEL_RESOURCE_ATTRIBUTES names the run; with export, the OTLP trace exporter points at the run's proxy.
// It returns the names whose value is now wholly Wardyn's, OTEL_RESOURCE_ATTRIBUTES not among them: a component
// may have set one before, and no longer owns it, so a local strip of the component's config must not take it out.
func (s *Server) applyRunTraceEnv(run types.AgentRun, proxyURL string, export bool, env map[string]string) (wholly []string) {
	if !runCarriesTrace(run) {
		return nil
	}
	env["TRACEPARENT"] = tracectx.Traceparent(run.TraceID, tracectx.RunSpanID(run.TraceID, run.ID))
	env["OTEL_RESOURCE_ATTRIBUTES"] = resourceAttrsWithRun(env["OTEL_RESOURCE_ATTRIBUTES"], run.ID)
	wholly = []string{"TRACEPARENT"}
	if !export || proxyURL == "" {
		return wholly
	}
	for _, kv := range runTraceExporterEnv(proxyURL) {
		env[kv[0]] = kv[1]
		wholly = append(wholly, kv[0])
	}
	return wholly
}

// runTraceExporterEnv is the OTLP trace exporter variables, name and value, that applyRunTraceEnv writes for a run
// whose proxy is at proxyURL.
func runTraceExporterEnv(proxyURL string) [3][2]string {
	return [3][2]string{
		{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", strings.TrimSuffix(proxyURL, "/") + runTraceOTLPRoute},
		{"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf"},
		{"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "none"},
	}
}

// withoutKeys is keys without the names in drop.
func withoutKeys(keys, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return slices.Contains(drop, k) })
}

// resourceAttrsWithRun is existing with every wardyn.-prefixed member and every empty member dropped, then
// wardyn.run_id=<runID> appended: a component's own attributes stay, and none can forge the run's.
func resourceAttrsWithRun(existing string, runID uuid.UUID) string {
	var out []string
	for _, m := range strings.Split(existing, ",") {
		key, _, _ := strings.Cut(m, "=")
		if strings.TrimSpace(m) == "" || strings.HasPrefix(strings.TrimSpace(key), "wardyn.") {
			continue
		}
		out = append(out, m)
	}
	return strings.Join(append(out, "wardyn.run_id="+runID.String()), ",")
}

// proxyTrace is the run proxy's trace key: nil, so no key is written, for an untraced run. spoolCalls lets a run
// placed on a runner write call records to the runner's spool (runSpoolCalls).
func proxyTrace(run types.AgentRun, export, spoolCalls bool) *proxy.TraceConfig {
	if !runCarriesTrace(run) {
		return nil
	}
	return &proxy.TraceConfig{TraceID: run.TraceID, ExportSpans: export, SpoolCalls: spoolCalls}
}

// runSpoolCalls reports whether a run's proxy may write call records to its runner's spool: the run is placed on a
// runner whose last caps say it writes and replays version-2 spool records. A server placement, or a runner that is
// not connected or is older, gets false, and its proxy writes none. The proxy still waits for the runner's accept.
func (s *Server) runSpoolCalls(run types.AgentRun) bool {
	if run.RunnerID == nil {
		return false
	}
	caps, connected := s.runnerLastCaps(*run.RunnerID)
	return spoolCallsByCaps(caps, connected)
}

// spoolCallsByCaps is runSpoolCalls for a runner's last caps.
func spoolCallsByCaps(caps runnerwire.Caps, connected bool) bool {
	return connected && caps.SpoolVersion >= 2
}

// runnerTraceRefusal is why run's runner cannot carry its trace (remote.CheckProxySettings's refusal), nil when it can
// or is not known: an untraced run, a run on this server, a runner not connected here, or one whose caps name trace.
func (s *Server) runnerTraceRefusal(run types.AgentRun) *remote.ProxySettingError {
	if run.TraceID == "" || run.RunnerID == nil {
		return nil
	}
	caps, connected := s.runnerLastCaps(*run.RunnerID)
	if !connected || caps.Carries(runnerwire.ProxySettingTrace) {
		return nil
	}
	return remote.NewProxySettingError(caps, runnerwire.ProxySettingTrace)
}

// traceDropWarning is the create response's note for a traced run whose connected runner cannot carry its trace now.
// Dispatch decides again before the claim (dispatchTraceDrop), and a runner not connected then is decided at create on
// the session that takes it (withTraceDrop), so the run keeps its trace only if its runner can carry it by then. Once
// it starts without call tracing it stays untraced; a later run on a runner that can carry trace is traced.
func (s *Server) traceDropWarning(run types.AgentRun) []string {
	if e := s.runnerTraceRefusal(run); e != nil {
		return []string{"Unless its runner can carry trace when the run is dispatched, this run starts without call tracing and " +
			"stays untraced, because " + e.Error() + ". Later runs on a runner that can carry trace are traced."}
	}
	return nil
}

// Causes of a run started without call tracing (TraceDropCause), as its run.trace.drop row names them.
const (
	traceDropProxyImage    = "proxy_image"
	traceDropRunnerVersion = "runner_version"
)

// dispatchTraceDrop is run's TraceDropCause: "" when it carries its trace, else why its connected runner cannot
// (runnerTraceRefusal). Tracing is observability, not a control, so such a run starts without call tracing rather than
// failing: its proxy and sandbox get no trace context (runCarriesTrace), its stored config has none for a revive or
// move to carry, and runTraceStart writes a run.trace.drop row naming the cause. A runner not connected here keeps the
// trace, and its create judges the caps it is sent on.
func (s *Server) dispatchTraceDrop(run types.AgentRun) string {
	if e := s.runnerTraceRefusal(run); e != nil {
		return traceDropCause(e)
	}
	return ""
}

// traceDropCause is the TraceDropCause of e, a runner's refusal of trace.
func traceDropCause(e *remote.ProxySettingError) string {
	if e.ProxyImage {
		return traceDropProxyImage
	}
	return traceDropRunnerVersion
}
