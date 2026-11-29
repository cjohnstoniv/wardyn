// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A unit's candidate egress allowlist: PUT and DELETE /governance/units/{id}/egress-candidate. The list changes
// nothing a run may reach. Every allowed request of the unit's runs is checked against it and the row says how it
// fared (egress.DecisionLog.Candidate), and Walls counts the verdicts. The write is applied directly, never held
// for a second person, because it enforces nothing; it is still a strict-audit route, as every /governance write is.
//
// Each write appends its own audit row on the write's transaction, so the row commits with the list it records
// or not at all, and a retry after a stop between the commit and the answer finds the identical revision and
// writes nothing. That append skips the recorder chain, so the row takes the chain's two steps by hand: the
// request stamps, then cfg.RunnerAuditPrepare (masking and the seal policy), which runs on the transaction.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// govKindUnitEgressCandidate is the lock key of one unit's candidate: never a change kind, since the write is not held.
	govKindUnitEgressCandidate = "governance_unit_egress_candidate"
	auditEgressCandidateSet    = "governance.egress_candidate.set"
	auditEgressCandidateClear  = "governance.egress_candidate.clear"
)

// errEgressCandidateAudit marks a failed preparation of the write's audit row; the write rolled back.
var errEgressCandidateAudit = errors.New("api: the candidate's audit row could not be prepared")

// unitEgressCandidateRequest is PUT /governance/units/{id}/egress-candidate's body. The key is required: an empty
// list is a candidate that allows nothing.
type unitEgressCandidateRequest struct {
	AllowedDomains *[]string `json:"allowed_domains"`
}

// unitEgressCandidateView is a unit's candidate as the routes and GET /governance serve it.
type unitEgressCandidateView struct {
	Revision       string    `json:"revision"`
	AllowedDomains []string  `json:"allowed_domains"`
	SetBy          string    `json:"set_by"`
	SetAt          time.Time `json:"set_at"`
}

func egressCandidateView(c store.UnitEgressCandidate) *unitEgressCandidateView {
	return &unitEgressCandidateView{Revision: c.Revision, AllowedDomains: c.AllowedDomains, SetBy: c.SetBy, SetAt: c.SetAt}
}

// normalizeEgressCandidate is the entries trimmed, lower-cased and sorted, or the message naming the entry that
// breaks the list: one no request can match, a duplicate, or the list past the entry limit.
func normalizeEgressCandidate(in []string) ([]string, string) {
	list := make([]string, len(in))
	for i, d := range in {
		list[i] = strings.ToLower(strings.TrimSpace(d))
	}
	if err := validateAllowedDomainsCount(list); err != nil {
		return nil, err.Error()
	}
	if err := validateDomainEntries(types.RunPolicySpec{AllowedDomains: list}); err != nil {
		return nil, err.Error()
	}
	slices.Sort(list)
	for i := 1; i < len(list); i++ {
		if list[i] == list[i-1] {
			return nil, fmt.Sprintf("allowed_domains: %q is listed twice", list[i])
		}
	}
	return list, ""
}

// writeEgressCandidateError answers a failed write and reports true; false for nil.
func (s *Server) writeEgressCandidateError(w http.ResponseWriter, r *http.Request, unit uuid.UUID, err error) bool {
	var refusal *unitWriteError
	switch {
	case err == nil:
		return false
	case s.answerOutsideScope(w, r, "governance.unit_egress_candidate", err):
	case errors.As(err, &refusal):
		writeErrorReason(w, refusal.status, refusal.reason, refusal.msg)
	case errors.Is(err, errEgressCandidateAudit):
		slog.ErrorContext(r.Context(), "api: prepare a unit egress candidate's audit row", "unit", unit, "err", err)
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable, auditUnavailableMsg)
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonGovernanceUnitNotFoundByID, "governance unit not found")
	default:
		writeServerError(w, r, "write unit egress candidate", err)
	}
	return true
}

// lockEgressCandidate takes the graph lock and then the unit's candidate lock, the project's order, and then
// checks on the write's own transaction that the caller still governs the unit and that the unit exists: a
// re-parent between the route's precheck and this write cannot move it out of the caller's subtree unseen.
// It returns the unit rows it read, for the audit row's scope.
func (s *Server) lockEgressCandidate(ctx context.Context, q store.Querier, unit uuid.UUID) ([]types.GovernanceUnit, error) {
	if err := store.LockGovernanceGraph(ctx, q); err != nil {
		return nil, err
	}
	if err := store.LockGovernanceTarget(ctx, q, govKindUnitEgressCandidate, unit.String()); err != nil {
		return nil, err
	}
	if err := s.requireUnitScopeQ(ctx, q, false, unit); err != nil {
		return nil, err
	}
	all, err := store.ListGovernanceUnitsQ(ctx, q)
	if err != nil {
		return nil, err
	}
	if _, ok := unitsByID(all)[unit]; !ok {
		return nil, writeRefusal(http.StatusNotFound, reasonGovernanceUnitNotFoundByID, "governance unit not found")
	}
	return all, nil
}

// egressCandidateScope is auditUnitScope read on the write's own transaction q, over the unit rows it already
// read: a unit admin's write holds the graph lock, so it must not wait for a second connection. A read error
// fails the write.
func (s *Server) egressCandidateScope(ctx context.Context, q store.Querier, units []types.GovernanceUnit, unit uuid.UUID) (string, error) {
	if s.isSecurityOperator(ctx) {
		return "security", nil
	}
	users, groups := s.unitAdminSubjects(ctx)
	if s.unitAdminStore() == nil || len(users)+len(groups) == 0 {
		return "", nil
	}
	grants, err := store.ListUnitAdminOfQ(ctx, q, users, groups)
	if err != nil {
		return "", err
	}
	return nearestGrantingUnit(grants, units, unit, false), nil
}

// egressCandidatePrepare is the audit preparation of the serving chain, with a refusal marked so the route
// answers 503 audit_unavailable.
func (s *Server) egressCandidatePrepare(ctx context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
	out, err := s.cfg.RunnerAuditPrepare(ctx, ev)
	if err != nil {
		return types.AuditEvent{}, fmt.Errorf("%w: %w", errEgressCandidateAudit, err)
	}
	return out, nil
}

// egressCandidateEvent is the set or clear row, stamped as every API-written row is and as the chain's dry-run
// recorder marks it. The store prepares it on the transaction.
func (s *Server) egressCandidateEvent(r *http.Request, action string, unit uuid.UUID, scope string, data map[string]any) types.AuditEvent {
	ctx := r.Context()
	data["unit_id"] = unit.String()
	data["unit_scope"] = scope
	ev := s.stampAuditEvent(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), action, unit.String(), "success", mustJSON(data)))
	ev.Data = audit.StampDryRun(ctx, ev.Data)
	return ev
}

// emitEgressCandidateRow sends the prepared row, with the hashes its insert filled, to the store's sink once the
// write has committed. The sink never gets an unprepared row.
func (s *Server) emitEgressCandidateRow(ctx context.Context, ev types.AuditEvent) {
	if st, ok := s.cfg.Store.(store.UnitEgressCandidateStore); ok {
		if sink := st.EgressCandidateSIEM(); sink != nil {
			_ = sink.Emit(context.WithoutCancel(ctx), ev)
		}
	}
}

// egressCandidateAuditReady answers 503 audit_unavailable, before any transaction, when no audit preparation is configured.
func (s *Server) egressCandidateAuditReady(w http.ResponseWriter) bool {
	if s.cfg.RunnerAuditPrepare != nil {
		return true
	}
	writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable, auditUnavailableMsg)
	return false
}

// handlePutUnitEgressCandidate is PUT /governance/units/{id}/egress-candidate: 200 with the stored candidate. A list
// whose revision is the stored one writes nothing and leaves no audit row.
func (s *Server) handlePutUnitEgressCandidate(w http.ResponseWriter, r *http.Request) {
	unit, ok := parseIDParam(w, r, "id", "governance unit")
	if !ok {
		return
	}
	var req unitEgressCandidateRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if req.AllowedDomains == nil {
		writeErrorReason(w, http.StatusBadRequest, reasonEgressCandidateInvalid, "allowed_domains is required; an empty list is a candidate that allows nothing")
		return
	}
	list, msg := normalizeEgressCandidate(*req.AllowedDomains)
	if msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonEgressCandidateInvalid, msg)
		return
	}
	if !s.requireUnitsInScope(w, r, "governance.unit_egress_candidate", false, unit) || !s.egressCandidateAuditReady(w) {
		return
	}
	ctx := r.Context()
	cand := store.UnitEgressCandidate{UnitID: unit, AllowedDomains: list, Revision: egress.ListRevision(list), SetBy: principalFromRequest(r)}
	var stored store.UnitEgressCandidate
	var ev types.AuditEvent
	wrote := false
	err := s.writeGovernance(ctx, func(q store.Querier) error {
		units, err := s.lockEgressCandidate(ctx, q, unit)
		if err != nil {
			return err
		}
		cur, err := store.GetUnitEgressCandidateQ(ctx, q, unit, true)
		switch {
		case err == nil && cur.Revision == cand.Revision:
			stored = cur
			return nil
		case err != nil && !errors.Is(err, store.ErrNotFound):
			return err
		}
		data := map[string]any{"revision": cand.Revision, "allowed_domains": list}
		if err == nil {
			data["was_revision"] = cur.Revision
		}
		scope, err := s.egressCandidateScope(ctx, q, units, unit)
		if err != nil {
			return err
		}
		ev = s.egressCandidateEvent(r, auditEgressCandidateSet, unit, scope, data)
		if err := store.PutUnitEgressCandidateQ(ctx, q, cand, &ev, s.egressCandidatePrepare); err != nil {
			return err
		}
		wrote = true
		stored, err = store.GetUnitEgressCandidateQ(ctx, q, unit, false)
		return err
	})
	if s.writeEgressCandidateError(w, r, unit, err) {
		return
	}
	if wrote {
		s.emitEgressCandidateRow(ctx, ev)
	}
	writeJSON(w, http.StatusOK, egressCandidateView(stored))
}

// handleDeleteUnitEgressCandidate is DELETE /governance/units/{id}/egress-candidate: 204. Clearing a unit that
// has none writes no row.
func (s *Server) handleDeleteUnitEgressCandidate(w http.ResponseWriter, r *http.Request) {
	unit, ok := parseIDParam(w, r, "id", "governance unit")
	if !ok {
		return
	}
	if !s.requireUnitsInScope(w, r, "governance.unit_egress_candidate", false, unit) || !s.egressCandidateAuditReady(w) {
		return
	}
	ctx := r.Context()
	var ev types.AuditEvent
	cleared := false
	err := s.writeGovernance(ctx, func(q store.Querier) error {
		units, err := s.lockEgressCandidate(ctx, q, unit)
		if err != nil {
			return err
		}
		cur, err := store.GetUnitEgressCandidateQ(ctx, q, unit, true)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		scope, err := s.egressCandidateScope(ctx, q, units, unit)
		if err != nil {
			return err
		}
		ev = s.egressCandidateEvent(r, auditEgressCandidateClear, unit, scope, map[string]any{"was_revision": cur.Revision})
		cleared, err = store.DeleteUnitEgressCandidateQ(ctx, q, unit, &ev, s.egressCandidatePrepare)
		return err
	})
	if s.writeEgressCandidateError(w, r, unit, err) {
		return
	}
	if cleared {
		s.emitEgressCandidateRow(ctx, ev)
	}
	w.WriteHeader(http.StatusNoContent)
}

// unitEgressCandidates is every unit's candidate by unit id; none when the store keeps none.
func (s *Server) unitEgressCandidates(ctx context.Context) (map[uuid.UUID]store.UnitEgressCandidate, error) {
	st, ok := s.cfg.Store.(store.UnitEgressCandidateStore)
	if !ok {
		return nil, nil
	}
	rows, err := st.ListUnitEgressCandidates(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]store.UnitEgressCandidate, len(rows))
	for _, c := range rows {
		out[c.UnitID] = c
	}
	return out, nil
}

// auditStepReadEgressCandidate is the dispatch step that reads a run's unit's candidate allowlist.
const auditStepReadEgressCandidate = "Read the unit's egress candidate"

// dispatchEgressCandidateField is embedded in effectivePolicyDatum: the candidate allowlist of the run's unit, which
// the proxy checks every allow against. Absent when the unit has none.
type dispatchEgressCandidateField struct {
	EgressCandidate *dispatchEgressCandidate `json:"egress_candidate,omitempty"`
}

// dispatchEgressCandidate is a run's candidate allowlist as run.policy.resolve records it.
type dispatchEgressCandidate struct {
	UnitID         uuid.UUID `json:"unit_id"`
	Revision       string    `json:"revision"`
	AllowedDomains []string  `json:"allowed_domains"`
}

// runEgressCandidate is the candidate of the run's frozen unit (nil meaning the Default unit), nil when the unit
// has none or the store keeps none. A read error is returned: the run does not start.
func (s *Server) runEgressCandidate(ctx context.Context, run types.AgentRun) (*store.UnitEgressCandidate, error) {
	st, ok := s.cfg.Store.(store.UnitEgressCandidateStore)
	if !ok {
		return nil, nil
	}
	c, err := st.GetUnitEgressCandidate(ctx, wallsTopoUnitOf(&run))
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return &c, nil
}

// egressCandidateProxyConfig is the candidate the run's proxy is sent: nil for no candidate, so no key.
func egressCandidateProxyConfig(c *store.UnitEgressCandidate) *proxy.EgressCandidateConfig {
	if c == nil {
		return nil
	}
	return &proxy.EgressCandidateConfig{Revision: c.Revision, AllowedDomains: c.AllowedDomains}
}

// egressCandidateDatum is the candidate as run.policy.resolve records it.
func egressCandidateDatum(c *store.UnitEgressCandidate) *dispatchEgressCandidate {
	if c == nil {
		return nil
	}
	return &dispatchEgressCandidate{UnitID: c.UnitID, Revision: c.Revision, AllowedDomains: c.AllowedDomains}
}
