// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// auditExportPageSize bounds each internal page handleExportAudit walks. The
// export itself has NO offset cap — it pages until the store is exhausted — but
// reads in bounded slices so a quarter of history is never buffered whole.
const auditExportPageSize = 1000

// auditScope resolves the run scope BOTH audit reads share and applies the member gate identically to each. It returns (scope,
// ok): ok==false means the response is already decided and the handler must return (auditScope wrote the 400 for a malformed
// run_id, or the caller's writeEmpty ran for the member collapse). scope is nil for the global feed and &runID for one run's
// trail. unit is non-nil for a unit admin served through their subtrees (unitAuditScopeFor): with a nil scope it is their units'
// feed, never the global one.
// The ORDER is load-bearing: run_id is parsed BEFORE the role is consulted, so a malformed run_id is a 400 regardless of who asks
// (an input-shape error, never an authz one). Members are then scoped to ?run_id= of a run THEY created: no run_id, an unowned
// run_id and an unknown run_id ALL collapse to the SAME empty success, because /audit is a collection endpoint and the
// no-existence-oracle property is an empty 200, never the 404 of the single-resource /runs/{id} routes. writeEmpty is what
// "empty" looks like in each caller's media type (JSON [] for the query, a zero-line NDJSON body for the export).
// isSecurityOperator, not isOperator: reading the org-wide audit log and verifying its hash chain is the security admin's job; a
// tier that governs approvals without reading what happened is not a security tier.
func (s *Server) auditScope(w http.ResponseWriter, r *http.Request, writeEmpty func()) (*uuid.UUID, *unitAuditScope, bool) {
	raw := r.URL.Query().Get("run_id")
	var runID uuid.UUID
	if raw != "" {
		var err error
		if runID, err = uuid.Parse(raw); err != nil {
			writeErrorReason(w, http.StatusBadRequest, reasonAuditInvalidRunID, "invalid run_id")
			return nil, nil, false
		}
	}
	if !s.isSecurityOperator(r.Context()) {
		var run types.AgentRun
		owned := raw != ""
		if owned {
			var gerr error
			run, gerr = s.cfg.Store.GetRun(r.Context(), runID)
			if gerr != nil && !errors.Is(gerr, store.ErrNotFound) {
				// An ownership read that cannot be answered is not "not yours":
				// the empty 200 below would present an outage as a run with no
				// events. Not-found and another person's run keep that empty 200.
				slog.ErrorContext(r.Context(), "wardyn: audit scope could not read the run",
					slog.String("run_id", runID.String()), slog.Any("err", gerr))
				writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditScopeUnavailable, "the audit scope could not be determined; try again")
				return nil, nil, false
			}
			owned = gerr == nil && run.CreatedBy == principalFromRequest(r) && apiRunsReach(r, run)
			if errors.Is(gerr, store.ErrNotFound) {
				// The retention sweep may have deleted it: its tombstone keeps the unit a unit admin is judged by.
				run = types.AgentRun{UnitID: s.retainedRunUnit(r.Context(), runID)}
			}
		}
		if !owned {
			unit := s.unitAuditScopeFor(r, raw != "", run)
			if unit == nil {
				writeEmpty()
				return nil, nil, false
			}
			if raw == "" {
				return nil, unit, true
			}
			return &runID, unit, true
		}
	}
	if raw == "" {
		return nil, nil, true
	}
	return &runID, nil, true
}

// Audit-feed default page sizes. Unlike the list endpoints (defaultListLimit),
// an unparameterised /audit keeps the historical caps the store applied (per-run
// 1000 / global 500) so the UI audit trail and the CLI exit-code lookup
// (docs/sdk.md: run.complete -> .data.exit_code) see the same window they did
// before pagination. A caller pages past the cap with ?limit=&offset=; a
// truncated page sets X-Wardyn-Truncated (per-run stays ASC, so ?offset= walks
// forward to the newest events).
const (
	auditPerRunDefaultLimit = 1000
	auditGlobalDefaultLimit = 500
)

// handleQueryAudit returns audit events. The route is AUTHENTICATED (it sits inside the humanOrAdminAuth group) and ROW-SCOPED:
// auditScope narrows a member to their own runs, so member-reachable here means "reachable by a member", not "readable by
// anyone". The WRITE side is free forever — no audit emit is gated or sampled.
//
// With no run_id it returns the global SIEM-style feed (newest first across all runs) that the Audit view renders; with ?run_id=
// it returns that run's chronological trail. Either can be narrowed by
// ?since=&until=&action=&action_prefix=&actor_type=&outcome=&exclude_dest_category=&cp_contact= (see parseAuditFilter), the questions more
// rows never answer ("every secret.write this quarter"): the answer is 40 events inside 200k.
//
// Session history is v1 audit-feed-only: a client filters THIS response on `data.session_id`; there is no server-side query param
// for it. If that gets slow, the upgrade path is a store method (e.g. QueryAuditEventsBySession) backed by a
// `(data->>'session_id')` expression index, not a new table: the session id already lives in Data (JSONB).
func (s *Server) handleQueryAudit(w http.ResponseWriter, r *http.Request) {
	pager, _ := s.cfg.Store.(store.Pager)
	filter, ok := s.parseAuditFilterFor(w, r)
	if !ok {
		return
	}
	scope, unit, ok := s.auditScope(w, r, func() { writeJSON(w, http.StatusOK, []types.AuditEvent{}) })
	if !ok || (unit != nil && (!unitTargetFilterOK(w, filter) || !unitDataFilterOK(w, filter))) {
		return
	}
	if unit != nil && scope == nil {
		s.serveUnitAuditFeed(w, r, unit, filter)
		return
	}
	served := s.auditRowsFor(r, scope)
	if unit != nil {
		served = s.unitAuditRows(r, unit)
	}
	// The historical caps differ by shape: a run's whole trail is worth more
	// rows than the org-wide feed's first screen.
	limit := auditGlobalDefaultLimit
	if scope != nil {
		limit = auditPerRunDefaultLimit
	}
	page, ok := parseListPage(w, r, limit)
	if !ok {
		return
	}
	// ?order=desc on a run's trail answers its newest window, newest first; the default stays oldest-first.
	page.Newest = scope != nil && r.URL.Query().Get("order") == "desc"
	var pageFn func(store.Page) ([]types.AuditEvent, error)
	if pager != nil {
		pageFn = func(p store.Page) ([]types.AuditEvent, error) {
			switch {
			case !filter.IsZero():
				// One filtered query serves both shapes: scope is exactly the
				// nil/&runID this argument already took.
				return pager.QueryAuditEventsFilteredPage(r.Context(), scope, filter, p)
			case scope == nil:
				return pager.QueryRecentAuditEventsPage(r.Context(), p)
			default:
				return pager.QueryAuditEventsPage(r.Context(), *scope, p)
			}
		}
	}
	// The fetch-all fallback MUST apply the same predicate: filtering only on
	// the pager path would answer a filtered request with unfiltered events.
	servePage(w, r, page, servedPage(served, pageFn), func() ([]types.AuditEvent, error) {
		if scope == nil {
			all, err := s.cfg.Store.QueryRecentAuditEvents(r.Context(), 0)
			return served(filter.Keep(all), err)
		}
		all, err := s.cfg.Store.QueryAuditEvents(r.Context(), *scope, 0)
		rows, err := served(filter.Keep(all), err)
		if page.Newest {
			// The pager arm reads DESC; windowing the reversed list gives the same newest-first window.
			slices.Reverse(rows)
		}
		return rows, err
	})
}

// auditRowsFor is how rows leave for this caller, on both feed reads: sealed
// fields opened, and for anyone auditScope narrowed to a run of their own, no
// reference to an organisation's shared secret (sharedRefs) and no node record's
// source id (withoutNodeRecordSource). The caller it
// exempts is the one auditScope hands the whole log — the same predicate, so
// the two cannot drift: the security tier reads every operator row there is,
// the rows that name the operator's secrets among them. Below a super admin
// (isOperator) every reader, the security tier included, is also served each
// row of the actions auditHostViews names without the host detail the super-only reads hold back.
func (s *Server) auditRowsFor(r *http.Request, scope *uuid.UUID) func([]types.AuditEvent, error) ([]types.AuditEvent, error) {
	ctx := r.Context()
	if s.isOperator(ctx) {
		return func(evs []types.AuditEvent, err error) ([]types.AuditEvent, error) { return s.unsealed(ctx, evs, err) }
	}
	if s.isSecurityOperator(ctx) {
		return func(evs []types.AuditEvent, err error) ([]types.AuditEvent, error) {
			if evs, err = s.unsealed(ctx, evs, err); err != nil {
				return nil, err
			}
			return withoutHostDetail(evs), nil
		}
	}
	refs := &sharedRefs{}
	if scope != nil {
		refs.grants = func() ([]types.CredentialGrant, error) { return s.cfg.Store.ListGrantsByRun(ctx, *scope) }
	}
	return func(evs []types.AuditEvent, err error) ([]types.AuditEvent, error) {
		if evs, err = s.unsealed(ctx, evs, err); err != nil {
			return nil, err
		}
		if evs, err = refs.events(evs); err != nil {
			return nil, err
		}
		return withoutGovernanceDetail(withoutHostDetail(withoutNodeRecordSource(evs))), nil
	}
}

// unsealed opens the sealed personal fields of evs (WARDYN_AUDIT_SEAL) on their
// way out; a field whose person was erased reads "[erased]". A key store that
// cannot answer fails the read, so ciphertext never passes for the record.
func (s *Server) unsealed(ctx context.Context, evs []types.AuditEvent, err error) ([]types.AuditEvent, error) {
	if err != nil || s.cfg.AuditUnsealer == nil {
		return evs, err
	}
	return s.cfg.AuditUnsealer.Unseal(ctx, evs)
}

// parseAuditFilterFor is parseAuditFilter plus the one translation sealing
// needs: under WARDYN_AUDIT_SEAL=full a human row stores "subject:<id>" as its
// actor, and a person-target row as its target, so ?actor=<person> and
// ?target=<person> also match the subject the person resolves to. Rows written
// before it was turned on keep the name, so the name still matches.
func (s *Server) parseAuditFilterFor(w http.ResponseWriter, r *http.Request) (store.AuditFilter, bool) {
	return s.parseAuditFilterWith(w, r, func(err error) {
		writeServerError(w, r, "translate the audit actor or target filter", err)
	})
}

// parseAuditFilterWith is parseAuditFilterFor with lookupFailed answering a translation that could not be read: it
// must write the response. A malformed filter is still the 400 parseAuditFilter writes.
func (s *Server) parseAuditFilterWith(w http.ResponseWriter, r *http.Request, lookupFailed func(error)) (store.AuditFilter, bool) {
	f, ok := parseAuditFilter(w, r)
	if !ok || (f.Actor == "" && f.Target == "") {
		return f, ok
	}
	t, has := s.cfg.AuditUnsealer.(audit.ActorTranslator)
	if !has {
		return f, true
	}
	for _, p := range []struct{ name, alt *string }{{&f.Actor, &f.ActorAlt}, {&f.Target, &f.TargetAlt}} {
		if *p.name == "" {
			continue
		}
		stored, found, err := t.StoredActor(r.Context(), *p.name)
		if err != nil {
			lookupFailed(err)
			return store.AuditFilter{}, false
		}
		if found {
			*p.alt = stored
		}
	}
	return f, true
}

// servedPage is pageFn with its rows passed through served (auditRowsFor); nil stays nil, the store has no pager.
func servedPage(served func([]types.AuditEvent, error) ([]types.AuditEvent, error), pageFn func(store.Page) ([]types.AuditEvent, error)) func(store.Page) ([]types.AuditEvent, error) {
	if pageFn == nil {
		return nil
	}
	return func(p store.Page) ([]types.AuditEvent, error) { return served(pageFn(p)) }
}

// handleExportAudit streams the audit feed as newline-delimited JSON (application/x-ndjson), applying the SAME filters
// (parseAuditFilter, incl. ?actor=) and member scoping as handleQueryAudit but with NO offset cap: it pages the store until
// exhausted, so a per-principal evidence pull is ONE request however many events it spans. It is also where a held push's
// complete path list joins its approval.push_paths.record row (withPushPaths): the chained row carries only the digest.
// A member is scoped exactly as in handleQueryAudit (only ?run_id= of a run they created; an unowned or absent run_id is an empty
// 200, zero-line export). A unit admin gets that empty export for every request that is not their own run (they read the unit
// view on GET /audit). Requires a Pager backend (store.PG is one); a non-Pager store gets 501 rather than a silently-capped read.
// An export that cannot be finished never looks finished. A read failure before the first byte is a 503
// (reasonAuditExportReadFailed, never the store's error text). After a byte is written the 200 is committed, so the failure
// aborts the response (http.ErrAbortHandler: net/http cuts the connection with no trailing chunk): an unreadable push path list,
// an unencodable event, a retention drop mid-export (store.AuditRetentionMarker). A buffering reverse proxy can hide the abort
// (docs/OPERATIONS.md).
func (s *Server) handleExportAudit(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("partition") {
		s.exportAuditPartition(w, r)
		return
	}
	pager, ok := s.cfg.Store.(store.Pager)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonAuditExportStoreUnavailable, "audit export requires a paging store backend")
		return
	}
	// A person's stored subject that cannot be read is a read failure before the first byte, like any other.
	filter, ok := s.parseAuditFilterWith(w, r, func(err error) {
		s.failAuditExport(w, r, "actor or target filter translation", 0, false, err)
	})
	if !ok {
		return
	}
	// Same gate as handleQueryAudit by construction, not by copy — see the
	// member paragraph above, which auditScope is now the single home of.
	writeEmpty := func() { w.Header().Set("Content-Type", "application/x-ndjson") }
	scope, unit, ok := s.auditScope(w, r, writeEmpty)
	if !ok {
		return
	}
	if unit != nil {
		writeEmpty() // a unit admin reads the unit view on GET /audit; the export is not theirs, and answers as a member's does
		return
	}
	served := s.auditRowsFor(r, scope)
	w.Header().Set("Content-Type", "application/x-ndjson")
	wrote := false // a byte has reached the response: the 200 is committed
	offset := 0    // rows read so far; the OFFSET of a store without keyset paging, the log's position otherwise
	sent, complete := 0, false
	// Deferred so a transfer cut part way, by either end, is on record too.
	defer func() {
		if wrote || complete {
			_, sealing := s.cfg.AuditUnsealer.(audit.ActorTranslator)
			asked, target := auditExportAsked(r, filter, sealing)
			s.recordAuditExport(r, target, asked, sent, complete)
		}
	}()
	var after int64
	keyset, _ := pager.(store.AuditKeysetPager)
	readPage := func(after int64, offset int) ([]types.AuditEvent, int64, error) {
		if keyset != nil {
			// By position, not OFFSET: rows written while the export runs cannot move a later page.
			return keyset.QueryAuditEventsFilteredAfter(r.Context(), scope, filter, after, auditExportPageSize)
		}
		page, err := pager.QueryAuditEventsFilteredPage(r.Context(), scope, filter,
			store.Page{Limit: auditExportPageSize, Offset: offset})
		return page, after, err
	}
	fail := func(what string, err error) { s.failAuditExport(w, r, what, offset, wrote, err) }
	// Retention removes whole partitions between pages; a page read after that is short without saying so. The
	// export therefore reads the retention mark first and again after every page, and a change ends it as
	// incomplete like any other read failure.
	marker, _ := pager.(store.AuditRetentionMarker)
	var mark int64
	if marker != nil {
		var err error
		if mark, err = marker.AuditRetentionMark(r.Context()); err != nil {
			fail("retention mark read", err)
			return
		}
	}
	for {
		page, next, err := readPage(after, offset)
		after = next
		if err != nil {
			fail("page read", err)
			return
		}
		if marker != nil {
			now, err := marker.AuditRetentionMark(r.Context())
			if err != nil {
				fail("retention mark read", err)
				return
			}
			if now != mark {
				fail("retention dropped a partition during the export", errAuditExportRetentionMoved)
				return
			}
		}
		if page, err = served(page, nil); err != nil {
			fail("row view", err)
			return
		}
		for i := range page {
			ev := page[i]
			if ev.Action == pushPathsAuditAction {
				if ev, err = s.withPushPaths(r.Context(), ev); err != nil {
					fail("push path list read", err)
					return
				}
			}
			line, err := json.Marshal(ev)
			if err != nil {
				fail("event encode", err)
				return
			}
			wrote = true
			if _, err := w.Write(append(line, '\n')); err != nil {
				return // client hung up
			}
			sent++
		}
		if len(page) < auditExportPageSize {
			complete = true
			return
		}
		offset += len(page)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
			wrote = true
		}
	}
}

// auditFilterUnresolved is recorded for an actor or target filter that a sealing deployment found no subject for.
const auditFilterUnresolved = "unresolved"

// auditExportAsked is the filter an export's audit.export row records, and that row's target. A person the
// filter names is recorded as the stored subject when the sealing layer resolved one, not by name. With sealing on
// and no subject, the value is left out: it may name a person, and nothing could erase it from this row later.
func auditExportAsked(r *http.Request, f store.AuditFilter, sealing bool) (asked map[string]string, target string) {
	asked, target = map[string]string{}, "events"
	for p, v := range r.URL.Query() {
		if slices.Contains(auditNarrowingParams, p) && v[0] != "" {
			asked[p] = v[0]
		}
	}
	for p, stored := range map[string]string{"actor": f.ActorAlt, "target": f.TargetAlt} {
		switch {
		case asked[p] == "":
		case stored != "":
			asked[p] = stored
		case sealing && !strings.HasPrefix(asked[p], audit.SubjectActorPrefix):
			asked[p] = auditFilterUnresolved
		}
	}
	if asked["run_id"] != "" {
		target = "run:" + asked["run_id"]
	}
	return asked, target
}

// recordAuditExport writes the one audit.export row of an export that read the log: who asked, for what, and how
// many rows were sent. complete is false when the transfer was cut. The row carries no run id, so it is not part
// of a run's trail, and it is written after the caller has gone too.
func (s *Server) recordAuditExport(r *http.Request, target string, filter map[string]string, sent int, complete bool) {
	outcome := "failure"
	if complete {
		outcome = "success"
	}
	s.recordAudit(context.WithoutCancel(r.Context()), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"audit.export", target, outcome, mustJSON(map[string]any{"filter": filter, "count": sent})))
}

// errAuditExportRetentionMoved is why an export ended: a retention drop committed after it started, so a page read
// after it may be missing rows the export was asked for.
var errAuditExportRetentionMoved = errors.New("audit retention dropped a partition while the export was running")

// failAuditExport ends an export that cannot be finished: a 503 while nothing has been written,
// otherwise an aborted response. It always logs first (the abort carries no message of its own) and
// never returns.
func (s *Server) failAuditExport(w http.ResponseWriter, r *http.Request, what string, offset int, wrote bool, err error) {
	slog.ErrorContext(r.Context(), "wardyn: audit export failed",
		slog.String("what", what), slog.Int("offset", offset), slog.Bool("after_first_byte", wrote),
		slog.String("request_id", middleware.GetReqID(r.Context())), slog.String("actor", principalFromRequest(r)),
		slog.Any("err", err))
	if !wrote {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditExportReadFailed, "the audit store could not be read; nothing was exported")
		return
	}
	panic(http.ErrAbortHandler)
}

// handleVerifyAuditChain runs the audit hash-chain sweep (migration 0047) and reports what it found. Registered on routes.go's
// securityOps group, i.e. admin OR security_admin — the tamper-evidence verdict over the audit chain is the evidence the security
// tier's whole job rests on.
//
// It is gated at all because a member reading it would learn the deployment's total audit volume across every other user's runs —
// the same disclosure that keeps the scrape surface gated.
//
// This is the ONLY surface that verifies the chain, and it is deliberately PULL-based: wardynd does NOT verify at boot, because
// the sweep re-hashes every chained row (O(whole audit log)) for an answer that is "fine" on every start that is not an incident.
// An operator, or a cron with the admin bearer, chooses when to pay it. A BROKEN chain answers 200 with ok=false, not 5xx: the
// sweep SUCCEEDED and found something. 5xx means "the sweep could not run", so an alert on ok=false never fires on a store hiccup
// and a hiccup is never mistaken for tampering.
func (s *Server) handleVerifyAuditChain(w http.ResponseWriter, r *http.Request) {
	v, ok := s.cfg.Store.(store.AuditChainVerifier)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonAuditChainVerifyStoreUnavailable, "audit chain verification requires the Postgres store backend")
		return
	}
	// One sweep at a time. The sweep re-hashes every row of a table that can never be pruned, so N concurrent GETs are N full
	// passes, each pinning a pool connection, and a cron or retrying client stacks them unprompted. Refusing the second beats
	// serving it slowly: it would return the answer the in-flight sweep is already computing, and 429 tells a retrying client
	// what to do. Deliberately NOT a deadline as well: this is the endpoint reached during a suspected tamper incident, and a
	// fixed timeout would cap how large a log can be verified AT ALL. The paged sweep checks the request context between pages
	// instead, so a client that goes away stops the work.
	// The lock is taken last in db.LockOrder and only ever tried: a sweep never waits for another, on this replica or any other.
	sweepCtx, unlockSweep, got, lerr := s.locker().TryLock(r.Context(), db.NewLockKey(db.AuditSweepLockClass))
	if lerr != nil {
		writeLockRefused(w, r, lerr)
		return
	}
	if !got {
		w.Header().Set("Retry-After", "30")
		writeErrorReason(w, http.StatusTooManyRequests, reasonAuditChainVerifyBusy, "an audit chain verification is already running; retry when it finishes")
		return
	}
	defer unlockSweep()
	r = r.WithContext(sweepCtx)

	st, err := v.VerifyAuditChain(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "wardyn: audit chain sweep failed", slog.Any("err", err))
		writeErrorReason(w, http.StatusInternalServerError, reasonAuditChainSweepFailed, "audit chain sweep failed")
		return
	}
	if !st.OK {
		// Loud on the daemon's own logger too: whoever is paged is not
		// necessarily whoever ran the sweep.
		slog.ErrorContext(r.Context(), "wardyn: AUDIT CHAIN BROKEN",
			slog.Int64("broken_seq", st.BrokenSeq),
			slog.String("reason", st.Reason))
	}
	writeJSON(w, http.StatusOK, st)
}

// auditContactLost is the one value ?cp_contact= takes, the label the decision door puts on a row made during an outage.
const auditContactLost = "lost"

// parseAuditFilter reads the optional narrowing predicates off the query string
// (?since=&until=&action=&action_prefix=&actor=&target=&actor_type=&outcome=&origin=&cp_contact=),
// writing a 400 and returning ok=false on a malformed value. ?actor= is the exact
// principal ("everything developer X did"); ?target= is the exact target column,
// a person's principal for a person.* row; ?origin= separates the rows enrolled
// devices forwarded (device) from the organisation's own (organisation). ?exclude_dest_category=apple_system_service
// leaves out the rows whose data names that destination category (egress.DecisionLog.DestCategoryFields): a
// destination filter, so a task's own refused request to one of those hosts is left out too. All are additive
// and optional; none set is the zero filter, which changes nothing about the query taken.
// ?cp_contact=lost keeps only the rows a proxy reported while it had lost contact with the control plane (egress
// decisions, DNS queries, Git transfers, call ends, scan bypasses; the rows labelled cp_contact "lost" by the decision door),
// for an audit of an outage.
// Timestamps are RFC3339, the same encoding the audit rows are served in.
func parseAuditFilter(w http.ResponseWriter, r *http.Request) (store.AuditFilter, bool) {
	q := r.URL.Query()
	f := store.AuditFilter{
		Action:       q.Get("action"),
		ActionPrefix: q.Get("action_prefix"),
		Actor:        q.Get("actor"),
		Target:       q.Get("target"),
		ActorType:    types.ActorType(q.Get("actor_type")),
		Outcome:      q.Get("outcome"),
		Origin:       q.Get("origin"),
	}
	for _, p := range []struct {
		name string
		dst  *time.Time
	}{{"since", &f.Since}, {"until", &f.Until}} {
		v := q.Get(p.name)
		if v == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeErrorReason(w, http.StatusBadRequest, reasonAuditInvalidTimestampParam, "invalid "+p.name+" (want an RFC3339 timestamp)")
			return store.AuditFilter{}, false
		}
		*p.dst = t
	}
	switch f.ActorType {
	case "", types.ActorHuman, types.ActorAgent, types.ActorSystem, types.ActorService:
	default:
		writeErrorReason(w, http.StatusBadRequest, reasonAuditInvalidActorType, "invalid actor_type (want human, agent, system, or service)")
		return store.AuditFilter{}, false
	}
	switch f.Origin {
	case "", store.AuditOriginDevice, store.AuditOriginOrganisation:
	default:
		writeErrorReason(w, http.StatusBadRequest, reasonAuditInvalidOrigin, "invalid origin (want device or organisation)")
		return store.AuditFilter{}, false
	}
	switch c := q.Get("exclude_dest_category"); c {
	case "":
	case egress.DestCategoryAppleSystemService:
		f.DataNotContains = string(mustJSON(map[string]string{"dest_category": c}))
	default:
		writeErrorReason(w, http.StatusBadRequest, reasonAuditInvalidDestCategory, "invalid exclude_dest_category (want apple_system_service)")
		return store.AuditFilter{}, false
	}
	switch c := q.Get("cp_contact"); c {
	case "":
	case auditContactLost:
		f.DataContains = string(mustJSON(map[string]string{"cp_contact": c}))
	default:
		writeErrorReason(w, http.StatusBadRequest, reasonAuditInvalidCPContact, "invalid cp_contact (want lost)")
		return store.AuditFilter{}, false
	}
	return f, true
}

// auditEvent is a small constructor used across handlers.
func (s *Server) auditEvent(runID *uuid.UUID, actorType types.ActorType, actor, action, target, outcome string, data []byte) types.AuditEvent {
	return types.AuditEvent{
		ID:        uuid.New(),
		Time:      s.cfg.Now().UTC(),
		RunID:     runID,
		ActorType: actorType,
		Actor:     actor,
		Action:    action,
		Target:    target,
		Outcome:   outcome,
		Data:      data,
	}
}
