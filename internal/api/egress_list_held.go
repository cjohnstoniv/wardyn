// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The approval of a held list-source change, and the fenced refresh commit. Both fetch with no lock held and plan
// before any lock, as the direct write does (egress_list_commit.go).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// listApproval is what the approval of a held list-source change fetched and planned before its locks, handed to
// apply on the request context. fenceExists and fenceGen are the source as the fetch saw it.
type listApproval struct {
	change      listSourceChange
	list        egresslist.List
	fenceExists bool
	fenceGen    int64
	plan        *listPlan // nil when the pre-lock read already found the change stale
}

type listApprovalKey struct{}

// listFenceRefusal is apply's 409 when what the fetch relied on changed before the commit. The change stays
// pending, and the failure row records the class.
func listFenceRefusal(class string) *govRefusal {
	return &govRefusal{why: "the list source changed since its fetch", failure: class, write: func(w http.ResponseWriter, _ *http.Request) {
		writeErrorReason(w, http.StatusConflict, reasonListSourceFetchFailed,
			"the list source changed after its list was fetched; nothing was applied and the change is still pending: approve it again ("+class+")")
	}}
}

// listDecisionRefusal turns a plan failure into the decision's refusal, so the change stays pending.
func listDecisionRefusal(err error) error {
	var target *targetRefused
	switch {
	case errors.As(err, &target):
		return &govRefusal{why: "a target refused the list", failure: egresslist.ClassTargetRefused, write: func(w http.ResponseWriter, _ *http.Request) {
			writeErrorReason(w, http.StatusUnprocessableEntity, reasonListSourceFetchFailed,
				"the list could not be written to its targets: "+target.Error())
		}}
	case errors.Is(err, errListAudit):
		return writeRefusal(http.StatusServiceUnavailable, reasonAuditUnavailable, "%s", auditUnavailableMsg)
	case errors.Is(err, errListMoved):
		return &govRefusal{why: "the governance state kept moving", failure: "moved", write: func(w http.ResponseWriter, _ *http.Request) {
			writeErrorReason(w, http.StatusConflict, reasonGovernanceChangeStale,
				"the governance state kept changing while this approval was checked; nothing was applied and the change is still pending: approve it again")
		}}
	}
	return err
}

// prepareListApproval runs before the door lock of a list-source approval. It prechecks the change row it read,
// then fetches and parses the held definition with no lock held. proceed is false when the answer is written. A nil
// run with proceed true goes to the decision with no fetch: the change lapsed, the approver proposed it, or its
// payload no longer decodes, and the decision answers each.
func (s *Server) prepareListApproval(w http.ResponseWriter, r *http.Request, head types.GovernanceChange, bypass bool,
	actorType types.ActorType, principal, email string) (run *listApproval, proceed bool) {
	if head.State != types.GovernanceChangePending {
		s.answerFailedDecision(w, r, head, true, bypass, actorType, principal, &store.ErrGovernanceChangeNotPending{State: head.State})
		return nil, false
	}
	if !head.ExpiresAt.After(s.cfg.Now()) || (!bypass && sameGovernanceHuman(head, principal, email)) {
		return nil, true
	}
	var held listSourceChange
	if err := decodeHeldPayload(head.Payload, &held); err != nil {
		return nil, true
	}
	st, err := s.readListState(r.Context())
	if err != nil {
		writeServerError(w, r, "read list sources", err)
		return nil, false
	}
	cur, exists := st.source(held.Name)
	run = &listApproval{change: held, fenceExists: exists, fenceGen: cur.Generation}
	if held.Body == nil || listBaseHash(st, held.Name) != head.BaseHash {
		return run, true // a delete fetches nothing; a stale definition goes stale at the decision
	}
	body, err := s.normalizeListSourceBody(*held.Body)
	if err != nil {
		return nil, true // apply refuses it as it no longer validates
	}
	run.change.Body = &body
	if run.list, err = s.fetchList(r.Context(), body); err != nil {
		var fe *egresslist.Error
		if !errors.As(err, &fe) {
			writeServerError(w, r, "fetch list source", err)
			return nil, false
		}
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonListSourceFetchFailed, listFetchRefusal(http.StatusUnprocessableEntity, fe).msg)
		return nil, false
	}
	return run, true
}

// planListApproval plans run from a fresh read, before any lock. A definition that no longer matches the base hash
// gets no plan: apply then finds it stale under the locks.
func (s *Server) planListApproval(ctx context.Context, run *listApproval, baseHash string) error {
	st, err := s.readListState(ctx)
	if err != nil {
		return err
	}
	run.plan = nil
	if listBaseHash(st, run.change.Name) != baseHash {
		return nil
	}
	if run.change.Body == nil {
		run.plan, err = s.planListDelete(ctx, st, run.change.Name)
	} else {
		run.plan, err = s.planListPut(ctx, st, run.change.Name, *run.change.Body, run.list)
	}
	return err
}

// decideListSourceApproval is the approval of a held list-source change: the fetch, then up to three attempts of
// plan, door lock and decision. ok false means the answer is written; otherwise err goes to answerFailedDecision.
func (s *Server) decideListSourceApproval(w http.ResponseWriter, r *http.Request, id uuid.UUID, head types.GovernanceChange, kind govKind,
	bypass bool, actorType types.ActorType, principal, email string, ar *approvalRun, applied *govApplied) (types.GovernanceChange, bool, error) {
	run, ok := s.prepareListApproval(w, r, head, bypass, actorType, principal, email)
	if !ok {
		return types.GovernanceChange{}, false, nil
	}
	decision := store.GovernanceDecision{To: types.GovernanceChangeApplied, By: principal, ByEmail: email}
	for attempt := 1; ; attempt++ {
		ctx := r.Context()
		if run != nil {
			if err := s.planListApproval(ctx, run, head.BaseHash); err != nil {
				return head, true, listDecisionRefusal(err)
			}
			ctx = context.WithValue(ctx, listApprovalKey{}, run)
		}
		lctx, unlock, err := s.lock(ctx, db.SiteConfigLockClass)
		if err != nil {
			writeLockRefused(w, r, err)
			return types.GovernanceChange{}, false, nil
		}
		dr := r.WithContext(lctx)
		out, err := s.cfg.Store.DecideGovernanceChange(lctx, id, decision, s.decideInTx(lctx, dr, kind, true, bypass, false, principal, email, ar, applied))
		unlock()
		if run != nil && errors.Is(err, errListMoved) && attempt < listAttempts {
			continue
		}
		if errors.Is(err, errListMoved) {
			err = listDecisionRefusal(err)
		}
		if err == nil && run != nil {
			s.emitListRows(r.Context(), run.plan)
		}
		return out, true, err
	}
}

// applyEgressListSourceChange applies a held list-source change inside the decision transaction. It never fetches
// and never reads the pool: it commits the plan its approval made before the locks, after, in order, the base hash,
// then the fence (what the fetch relied on).
func applyEgressListSourceChange(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error) {
	ctx := r.Context()
	var held listSourceChange
	if err := decodeHeldPayload(ch.Payload, &held); err != nil {
		return govApplied{}, fmt.Errorf("governance change %s: payload: %w", ch.ID, err)
	}
	if held.Body != nil {
		if _, err := s.normalizeListSourceBody(*held.Body); err != nil {
			return govApplied{}, err
		}
	}
	run, _ := ctx.Value(listApprovalKey{}).(*listApproval)
	if run == nil || run.change.Name != held.Name {
		return govApplied{}, listFenceRefusal(egresslist.ClassSourceChanged)
	}
	if run.plan == nil {
		if err := store.LockGovernanceGraph(ctx, q); err != nil {
			return govApplied{}, err
		}
		st, err := readListStateQ(ctx, q)
		if err != nil {
			return govApplied{}, err
		}
		if listBaseHash(st, held.Name) != ch.BaseHash {
			return govApplied{}, store.ErrGovernanceChangeStale
		}
		return govApplied{}, errListMoved
	}
	err := s.commitListPlan(ctx, q, run.plan, principalFromRequest(r), func(cur types.EgressListSource, exists bool) error {
		base := computeETag(nil)
		if exists {
			base = computeETag(listDefinition(cur))
		}
		if base != ch.BaseHash {
			return store.ErrGovernanceChangeStale
		}
		if exists != run.fenceExists || (exists && cur.Generation != run.fenceGen) {
			return listFenceRefusal(egresslist.ClassSourceChanged)
		}
		return nil
	})
	if err != nil {
		return govApplied{}, err
	}
	if held.Body == nil {
		var bindings []types.ListTarget
		for _, b := range run.plan.unbinds {
			bindings = append(bindings, b.ListTarget)
		}
		return govApplied{action: listSourceDeleteAction, target: held.Name,
			data: map[string]any{"name": held.Name, "bindings": bindings}}, nil
	}
	return govApplied{action: listSourceWriteAction, target: held.Name,
		data: listWriteData(held.Name, *run.change.Body, run.plan.gen+1, run.list.Revision, "")}, nil
}

// targetCurrent reports whether a bound target already holds list under stamp: its stamp, its knob's entries and,
// for an allowed knob, its reasons.
func targetCurrent(st listState, b types.EgressListBinding, list egresslist.List, stamp types.ListStamp) bool {
	var stamps types.ListStamps
	var val knobValue
	var reasons map[string]string
	if b.Kind == types.ListTargetBoundary {
		stamps, val, reasons = st.boundary.ListStamps, boundaryKnob(st.boundary.Spec, b.Knob), st.boundary.DomainReasons
	} else {
		u, ok := unitsByID(st.units)[*b.UnitID]
		if !ok {
			return false
		}
		stamps, val, reasons = u.ListStamps, unitKnob(u, b.Knob), u.DomainReasons
	}
	if stamps[b.Knob] != stamp || !val.equal(knobValue{present: true, entries: list.Entries}) {
		return false
	}
	if b.Knob != string(egresslist.KnobAllowed) {
		return true
	}
	want := list.Reasons
	if len(want) == 0 {
		want = nil
	}
	if len(reasons) == 0 {
		reasons = nil
	}
	return maps.Equal(reasons, want)
}

// entryDiff counts the entries list adds to and removes from stored.
func entryDiff(stored []types.EgressListEntry, list egresslist.List) (added, removed int) {
	old := map[string]bool{}
	for _, e := range stored {
		old[e.Entry] = true
	}
	for _, e := range list.Entries {
		if !old[e] {
			added++
		}
		delete(old, e)
	}
	return added, len(old)
}

// refreshListSource fetches src as it was read, with no lock held, and commits the result through the fence: the
// result is dropped, with nothing written, when the source is gone or its generation or credential version is not
// the one the fetch started with. A fetch or parse failure is the source's status, not an error; a store error, a
// refused audit preparation and the third moved attempt are errors, and leave the source for its next interval
// with no status change.
func (s *Server) refreshListSource(ctx context.Context, src types.EgressListSource) error {
	def := listDefinition(src)
	list, err := s.fetchList(ctx, def)
	class := ""
	if err != nil {
		var fe *egresslist.Error
		if !errors.As(err, &fe) {
			return err
		}
		class = fe.Class
		slog.WarnContext(ctx, "api: a list source could not be refreshed", slog.String("name", src.Name), slog.String("class", class))
	}
	_, err = s.runListPlan(ctx, "system", false, func() (*listPlan, error) {
		st, err := s.readListState(ctx)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(st.sources, func(x types.EgressListSource) bool { return x.ID == src.ID })
		if i < 0 || st.sources[i].Generation != src.Generation || !sameUUIDPtr(st.sources[i].CredentialID, src.CredentialID) {
			slog.DebugContext(ctx, "api: a list source changed during its refresh; the result is dropped", slog.String("name", src.Name))
			return nil, nil
		}
		cur := st.sources[i]
		if class != "" {
			return s.planListFailure(ctx, st, cur, class)
		}
		p, err := s.planListContent(ctx, st, cur, list)
		var target *targetRefused
		if errors.As(err, &target) {
			return s.planListFailure(ctx, st, cur, target.Error())
		}
		return p, err
	}, nil)
	return err
}

func sameUUIDPtr(a, b *uuid.UUID) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func newRefreshPlan(st listState, cur types.EgressListSource) *listPlan {
	return &listPlan{state: st.hash(), sourceID: cur.ID, exists: true, gen: cur.Generation, touchesBoundary: listHoldsBoundary(cur.Bindings)}
}

// planListFailure records a failed attempt. A row is written only on entering failing.
func (s *Server) planListFailure(ctx context.Context, st listState, cur types.EgressListSource, class string) (*listPlan, error) {
	p := newRefreshPlan(st, cur)
	p.failure = class
	if cur.FailingSince == nil {
		if err := s.addListRow(ctx, p, systemListActor, listSourceRefreshAction, cur.Name, map[string]any{
			"name": cur.Name, "outcome": "failing", "class": class, "failing_since": s.cfg.Now().UTC(),
		}); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// planListContent records a good fetch. A new revision materializes every binding; the same revision repairs only
// the targets that no longer hold it. A row is written on a new revision, on recovery and on a repair, never on an
// unchanged success.
func (s *Server) planListContent(ctx context.Context, st listState, cur types.EgressListSource, list egresslist.List) (*listPlan, error) {
	p := newRefreshPlan(st, cur)
	p.content = &listContent{revision: list.Revision, entries: listEntries(list)}
	stamp := types.ListStamp{SourceID: cur.ID, Source: cur.Name, Revision: list.Revision}
	data := map[string]any{"name": cur.Name}
	if list.Revision != cur.Revision {
		if err := s.materializeListSource(ctx, &st, p, systemListActor, cur, list, cur.Bindings); err != nil {
			return nil, err
		}
		added, removed := entryDiff(cur.Entries, list)
		data["outcome"], data["revision"], data["was_revision"] = "updated", list.Revision, cur.Revision
		data["added"], data["removed"], data["targets"] = added, removed, p.targets
	} else {
		var stale []types.EgressListBinding
		for _, b := range cur.Bindings {
			if !targetCurrent(st, b, list, stamp) {
				stale = append(stale, b)
			}
		}
		if err := s.materializeListSource(ctx, &st, p, systemListActor, cur, list, stale); err != nil {
			return nil, err
		}
		p.repaired, p.targets = p.targets, nil
		if len(p.repaired) == 0 && cur.FailingSince == nil {
			return p, nil
		}
		data["outcome"], data["revision"] = "unchanged", list.Revision
		if len(p.repaired) > 0 {
			data["repaired"] = p.repaired
		}
	}
	if cur.FailingSince != nil {
		data["recovered"], data["failing_since"] = true, cur.FailingSince
	}
	if err := s.addListRow(ctx, p, systemListActor, listSourceRefreshAction, cur.Name, data); err != nil {
		return nil, err
	}
	return p, nil
}
