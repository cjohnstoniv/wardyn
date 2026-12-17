// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A list-source write is planned before any lock and committed under the locks. The plan reads the governance
// state with no lock, builds every target the write changes through the hand-write paths, and prepares every audit
// row it will insert (cfg.RunnerAuditPrepare, which may read the pool). The commit takes the locks in their one
// order (the graph lock, the source's target lock, the boundary's when a binding holds it, then the source row),
// re-reads the state and compares it with what the plan was built from. When anything moved, it rolls back and the
// write is planned again; inside the transaction only the planned writes and the prepared inserts run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// govKindEgressListSource is the governance target of a list source write, keyed by the source's name.
const govKindEgressListSource = types.GovernanceTargetEgressListSource

// listAttempts is how many times a list-source write is planned and committed: three attempts in all, then 409
// governance_change_stale with nothing written.
const listAttempts = 3

// errListMoved is a commit that found the state changed since its plan was read. Nothing was written.
var errListMoved = errors.New("api: the governance state changed while a list source write was planned")

// errListAudit marks an audit preparation that failed, so the write answers 503 audit_unavailable.
var errListAudit = errors.New("api: a list source audit row could not be prepared")

// errListSuperseded is a direct source write that found the source refreshed or written since it read it before its
// fetch (listWriteSuperseded). Nothing was written, and it is not planned again: its list may be the older one. A
// retry fetches the file again.
var errListSuperseded = errors.New("api: the list source was refreshed or written after this write fetched its list")

// listState is what a plan is built from, read on one transaction.
type listState struct {
	units    []types.GovernanceUnit
	boundary types.Boundary
	limit    int
	sources  []types.EgressListSource
	// creds is the credential versions of the one source name the read was for; site is the site config, read
	// for an Azure DevOps destination's resolution, which a commit compares by fingerprint, not by hash.
	creds []types.EgressListCredential
	site  types.SiteConfig
}

// readListStateQ reads the state on q. name, when set, also reads that source name's credential versions.
func readListStateQ(ctx context.Context, q store.Querier, name string) (listState, error) {
	var st listState
	var err error
	if name != "" {
		if st.creds, err = store.ListEgressListCredentialsQ(ctx, q, name); err != nil {
			return st, err
		}
	}
	if st.site, err = store.GetSiteConfigQ(ctx, q); err != nil {
		return st, err
	}
	if st.units, err = store.ListGovernanceUnitsQ(ctx, q); err != nil {
		return st, err
	}
	if st.boundary, err = store.GetBoundaryQ(ctx, q); err != nil {
		return st, err
	}
	if st.limit, err = unitDepthLimitQ(ctx, q); err != nil {
		return st, err
	}
	st.sources, err = store.ListEgressListSourcesQ(ctx, q)
	return st, err
}

// readListState reads the state with no lock held.
func (s *Server) readListState(ctx context.Context, name string) (listState, error) {
	var st listState
	err := s.cfg.Store.DryRunGovernance(ctx, func(q store.Querier) (err error) {
		st, err = readListStateQ(ctx, q, name)
		return err
	})
	return st, err
}

// hash names everything a plan depends on: each unit with its stamps, the boundary with its stamps, the depth
// limit, and each source's generation, revision, credential and bindings. The stamps are not part of the rows'
// JSON, so they are named here.
func (st listState) hash() string {
	type unitStamps struct {
		ID     uuid.UUID        `json:"id"`
		Stamps types.ListStamps `json:"stamps"`
	}
	type sourceState struct {
		ID           uuid.UUID                 `json:"id"`
		Generation   int64                     `json:"generation"`
		Revision     string                    `json:"revision"`
		CredentialID *uuid.UUID                `json:"credential_id"`
		Bindings     []types.EgressListBinding `json:"bindings"`
	}
	stamps := make([]unitStamps, 0, len(st.units))
	for _, u := range st.units {
		stamps = append(stamps, unitStamps{u.ID, u.ListStamps})
	}
	sources := make([]sourceState, 0, len(st.sources))
	for _, src := range st.sources {
		sources = append(sources, sourceState{src.ID, src.Generation, src.Revision, src.CredentialID, src.Bindings})
	}
	type credState struct {
		ID    uuid.UUID `json:"id"`
		State string    `json:"state"`
	}
	creds := make([]credState, 0, len(st.creds))
	for _, c := range st.creds {
		creds = append(creds, credState{c.ID, c.State})
	}
	return computeETag(struct {
		Units          []types.GovernanceUnit `json:"units"`
		UnitStamps     []unitStamps           `json:"unit_stamps"`
		Boundary       types.Boundary         `json:"boundary"`
		BoundaryStamps types.ListStamps       `json:"boundary_stamps"`
		Limit          int                    `json:"limit"`
		Sources        []sourceState          `json:"sources"`
		Creds          []credState            `json:"creds"`
	}{st.units, stamps, st.boundary, st.boundary.ListStamps, st.limit, sources, creds})
}

func (st listState) source(name string) (types.EgressListSource, bool) {
	i := slices.IndexFunc(st.sources, func(src types.EgressListSource) bool { return src.Name == name })
	if i < 0 {
		return types.EgressListSource{}, false
	}
	return st.sources[i], true
}

// listActor is who a plan's rows name.
type listActor struct {
	actorType types.ActorType
	principal string
}

// listPlan is one list-source write as planned before any lock.
type listPlan struct {
	state    string    // listState.hash() at plan time
	sourceID uuid.UUID // the source written; a fresh id for a create
	exists   bool      // the source existed at plan time
	gen      int64     // its generation at plan time
	put      *types.EgressListSource
	del      bool
	content  *listContent // a good refresh's content
	failure  string       // a failed refresh's class
	at       time.Time    // a refresh's fetch time, its fetched_at and last_attempt_at
	units    []types.GovernanceUnit
	boundary *types.BoundaryWrite
	stamps   []listStampWrite
	unbinds  []types.EgressListBinding
	rows     []types.AuditEvent // prepared
	// targets and repaired name the materialized targets (a unit id or "boundary") for the source's rows.
	targets, repaired []string
	touchesBoundary   bool
	// credName is the source name whose credential versions the commit re-reads; credSteps are the version
	// transitions it runs, in order, each with its prepared row; setCred, when set, points the source at a version
	// (a nil *setCred clears it). fence is what an Azure DevOps fetch relied on. evict names the secrets whose masks
	// retire after the commit.
	credName  string
	credSteps []listCredStep
	setCred   **uuid.UUID
	fence     *listFence
	evict     []string
}

// listCredStep is one credential version transition of a plan.
type listCredStep struct {
	id   uuid.UUID
	from []string
	to   string
	row  *types.AuditEvent
}

// listFence is what an Azure DevOps fetch relied on: the destination as it resolved and the version it read.
// needActive holds the version to the active state (a refresh).
type listFence struct {
	fp         listFingerprint
	credID     uuid.UUID
	needActive bool
}

// listFenceError is a commit that found the destination or the version changed since its fetch. Nothing was
// written. class is ado_row_missing, credential_destination_changed, source_changed or credential_expired.
type listFenceError struct{ class string }

func (e *listFenceError) Error() string {
	return "api: a list source's fetch is fenced off: " + e.class
}

type listContent struct {
	revision string
	entries  []types.EgressListEntry
}

type listStampWrite struct {
	target types.ListTarget
	knob   string
	stamp  types.ListStamp
}

func targetName(t types.ListTarget) string {
	if t.Kind == types.ListTargetBoundary || t.UnitID == nil {
		return types.ListTargetBoundary
	}
	return t.UnitID.String()
}

// listEntries is a parsed list in its stored form.
func listEntries(l egresslist.List) []types.EgressListEntry {
	out := make([]types.EgressListEntry, 0, len(l.Entries))
	for _, e := range l.Entries {
		out = append(out, types.EgressListEntry{Entry: e, Reason: l.Reasons[e]})
	}
	return out
}

// prepareListRow stamps ev as every API-written row is and runs the serving preparation on it. It runs before any
// lock: the preparation may read the pool.
func (s *Server) prepareListRow(ctx context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
	if s.cfg.RunnerAuditPrepare == nil {
		return types.AuditEvent{}, errListAudit
	}
	ev = s.stampAuditEvent(ctx, ev)
	ev.Data = audit.StampDryRun(ctx, ev.Data)
	out, err := s.cfg.RunnerAuditPrepare(ctx, ev)
	if err != nil {
		return types.AuditEvent{}, fmt.Errorf("%w: %w", errListAudit, err)
	}
	return out, nil
}

func (s *Server) addListRow(ctx context.Context, p *listPlan, a listActor, action, target string, data map[string]any) error {
	ev, err := s.prepareListRow(ctx, s.auditEvent(nil, a.actorType, a.principal, action, target, "success", mustJSON(data)))
	if err != nil {
		return err
	}
	p.rows = append(p.rows, ev)
	return nil
}

// directWriteRows prepares the rows a direct governance write appends on its own transaction, so the write and its
// attribution commit together: the human action, and the break-glass row when mode bypassed the second human.
func (s *Server) directWriteRows(r *http.Request, mode govWriteMode, kind, action, target string, data any) ([]types.AuditEvent, error) {
	evs := []types.AuditEvent{s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), action, target, "success", mustJSON(data))}
	if mode == govBypass {
		evs = append(evs, s.governanceBypassEvent(r, kind, target, "success", nil))
	}
	for i := range evs {
		ev, err := s.prepareListRow(r.Context(), evs[i])
		if err != nil {
			return nil, err
		}
		evs[i] = ev
	}
	return evs, nil
}

// targetRefused is a materialize that a target refused. It names the target, never the refusal's text.
type targetRefused struct{ target string }

func (e *targetRefused) Error() string { return egresslist.ClassTargetRefused + ": " + e.target }

// materializeListSource plans the write of list into each binding of src, in order: the boundary first, then the
// units from the top down, each built on the state the earlier ones leave, so every target is validated before any
// is written. Each target is built through its hand-write path with the materialize marker, as the system actor and
// never held, and gets its ordinary write row with list_source and list_revision. A refusal is *targetRefused.
func (s *Server) materializeListSource(ctx context.Context, st *listState, p *listPlan, a listActor, src types.EgressListSource,
	list egresslist.List, bindings []types.EgressListBinding) error {
	// Each built unit replaces its entry in st.units. The slice is the caller's read too, which a refused target
	// plans its failure on and hashes, so the builds go into a copy.
	st.units = slices.Clone(st.units)
	stamp := types.ListStamp{SourceID: src.ID, Source: src.Name, Revision: list.Revision}
	ordered := slices.Clone(bindings)
	depth := map[uuid.UUID]int{}
	for _, u := range st.units {
		depth[u.ID] = u.Depth
	}
	slices.SortStableFunc(ordered, func(x, y types.EgressListBinding) int {
		dx, dy := -1, -1
		if x.UnitID != nil {
			dx = depth[*x.UnitID]
		}
		if y.UnitID != nil {
			dy = depth[*y.UnitID]
		}
		if dx != dy {
			return dx - dy
		}
		return compareTargetNames(targetName(x.ListTarget), targetName(y.ListTarget))
	})
	for _, b := range ordered {
		m := &listMaterialize{SourceID: src.ID, Knob: b.Knob, Stamp: stamp}
		var err error
		if b.Kind == types.ListTargetBoundary {
			err = s.materializeBoundary(ctx, st, p, a, src, list, m)
		} else {
			err = s.materializeUnit(ctx, st, p, a, src, list, *b.UnitID, m)
		}
		if errors.Is(err, errListAudit) {
			return err
		}
		if err != nil {
			return &targetRefused{target: targetName(b.ListTarget)}
		}
		p.stamps = append(p.stamps, listStampWrite{target: b.ListTarget, knob: b.Knob, stamp: stamp})
		p.targets = append(p.targets, targetName(b.ListTarget))
	}
	return nil
}

func compareTargetNames(x, y string) int {
	switch {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}

func listRowData(data map[string]any, src types.EgressListSource, revision string) map[string]any {
	data["list_source"] = src.Name
	data["list_revision"] = revision
	return data
}

// materializeBoundary builds the boundary with the list in knob, through the boundary's validate path and its
// content checks (the reason rule and the bound-knob refusal, which the marker passes for this source's knob).
func (s *Server) materializeBoundary(ctx context.Context, st *listState, p *listPlan, a listActor, src types.EgressListSource,
	list egresslist.List, m *listMaterialize) error {
	cur := st.boundary
	before := boundaryState(cur)
	body := boundaryState(cur)
	entries := slices.Clone(list.Entries)
	if m.Knob == string(egresslist.KnobAllowed) {
		body.Spec.AllowedDomains = &entries
		reasons := maps.Clone(list.Reasons)
		if reasons == nil {
			reasons = map[string]string{}
		}
		body.DomainReasons = &reasons
	} else {
		body.Spec.DeniedDomains = &entries
	}
	if err := validateBoundaryHolding(&body, boundaryGrants(cur)); err != nil {
		return err
	}
	chk, err := s.checkBoundaryContent(body, cur, before, m)
	if err != nil {
		return err
	}
	data := boundaryAuditData(before, chk.after)
	addDomainReasonsAudit(data, cur.DomainReasons, chk.reasons)
	if err := s.addListRow(ctx, p, a, boundaryWriteAction, govBoundaryKey, listRowData(data, src, list.Revision)); err != nil {
		return err
	}
	written := chk.body
	p.boundary, p.touchesBoundary = &written, true
	st.boundary.Spec, st.boundary.DomainReasons = chk.body.Spec, chk.reasons
	st.boundary.ListStamps = withStamp(st.boundary.ListStamps, m.Knob, m.Stamp)
	return nil
}

func withStamp(stamps types.ListStamps, knob string, st types.ListStamp) types.ListStamps {
	out := maps.Clone(stamps)
	if out == nil {
		out = types.ListStamps{}
	}
	out[knob] = st
	return out
}

// materializeUnit builds the unit with the list in knob through buildGovernanceUnit: the stored row is turned back
// into the request a held write replays (unitChangePayload) with the one knob replaced, so every rule a hand write
// meets applies.
func (s *Server) materializeUnit(ctx context.Context, st *listState, p *listPlan, a listActor, src types.EgressListSource,
	list egresslist.List, id uuid.UUID, m *listMaterialize) error {
	cur, ok := unitsByID(st.units)[id]
	if !ok {
		return store.ErrNotFound
	}
	raw, err := unitMaterializePayload(cur, m.Knob, list)
	if err != nil {
		return err
	}
	req, msg := unitRequestFromPayload(raw)
	if msg != "" {
		return errors.New(msg)
	}
	req.materialize = m
	built, res, _, err := s.buildGovernanceUnit(cur.CreatedBy, true, id, req, st.units, st.boundary, st.limit)
	if err != nil {
		return err
	}
	built.ID, built.Depth, built.UpdatedAt = id, cur.Depth, cur.UpdatedAt
	data := unitWriteAuditData(built, res)
	addDomainReasonsAudit(data, cur.DomainReasons, built.DomainReasons)
	if err := s.addListRow(ctx, p, a, "governance.unit.write", id.String(), listRowData(data, src, list.Revision)); err != nil {
		return err
	}
	p.units = append(p.units, built)
	built.ListStamps = withStamp(cur.ListStamps, m.Knob, m.Stamp)
	for i := range st.units {
		if st.units[i].ID == id {
			st.units[i] = built
		}
	}
	return nil
}

// unitMaterializePayload is the stored unit as the request that would write it again, with knob replaced by the
// list (and, for allowed_domains, the reasons by the list's).
func unitMaterializePayload(u types.GovernanceUnit, knob string, list egresslist.List) (json.RawMessage, error) {
	entries := slices.Clone(list.Entries)
	pl := unitChangePayload{Name: u.Name, Mode: u.Mode} // no locked_knobs keeps the stored locks
	if u.Contact != nil {
		pl.Contact = mustJSON(u.Contact)
	}
	if u.Composed() {
		ov := *u.Overlay
		if knob == string(egresslist.KnobAllowed) {
			ov.AllowedDomains = &entries
		} else {
			ov.DeniedDomains = &entries
		}
		pl.Overlay = mustJSON(ov)
		pl.ParentID = mustJSON(u.ParentID)
		if u.OverlayLimits != nil {
			pl.OverlayLimits = mustJSON(u.OverlayLimits)
		}
	} else {
		pl.Ceiling, pl.Limits = u.Ceiling, u.Limits
		if knob == string(egresslist.KnobAllowed) {
			pl.Ceiling.AllowedDomains = entries
		} else {
			pl.Ceiling.DeniedDomains = entries
		}
	}
	reasons := maps.Clone(u.DomainReasons)
	if knob == string(egresslist.KnobAllowed) {
		reasons = maps.Clone(list.Reasons)
	}
	if reasons == nil {
		reasons = map[string]string{}
	}
	pl.DomainReasons = &reasons
	return json.Marshal(pl)
}

// planUnbind plans the removal of src's stamp from each pair, with one governance.list_source.unbind row per pair.
// The target keeps its values exactly, and the knob becomes editable by hand.
func (s *Server) planUnbind(ctx context.Context, st listState, p *listPlan, a listActor, src types.EgressListSource,
	pairs []types.EgressListBinding, cause string) error {
	for _, b := range pairs {
		var stamps types.ListStamps
		if b.Kind == types.ListTargetBoundary {
			stamps, p.touchesBoundary = st.boundary.ListStamps, true
		} else if u, ok := unitsByID(st.units)[*b.UnitID]; ok {
			stamps = u.ListStamps
		}
		revision := ""
		if stamp, ok := stamps[b.Knob]; ok && stamp.SourceID == src.ID {
			revision = stamp.Revision
		}
		p.unbinds = append(p.unbinds, b)
		if err := s.addListRow(ctx, p, a, listSourceUnbindAction, src.Name, map[string]any{
			"name": src.Name, "source_id": src.ID.String(), "target": targetName(b.ListTarget), "knob": b.Knob,
			"revision": revision, "cause": cause,
		}); err != nil {
			return err
		}
	}
	return nil
}

// bindingKey names a (target, knob) pair.
func bindingKey(b types.EgressListBinding) string { return targetName(b.ListTarget) + "\x1f" + b.Knob }

// diffBindings splits a source's stored and new pairs into removed and the rest (added and kept).
func diffBindings(old, next []types.EgressListBinding) (removed []types.EgressListBinding) {
	in := map[string]bool{}
	for _, b := range next {
		in[bindingKey(b)] = true
	}
	for _, b := range old {
		if !in[bindingKey(b)] {
			removed = append(removed, b)
		}
	}
	return removed
}

// sameListUpstream reports whether b reads the file src reads: the same kind, url, repo, provider row, ref and path.
// The knob, the interval, the bindings and the credential version are not the upstream.
func sameListUpstream(src types.EgressListSource, b listSourceBody) bool {
	return src.Kind == b.Kind && src.URL == b.URL && src.Repo == b.Repo && src.ProviderRow == b.ProviderRow &&
		src.Ref == b.Ref && src.Path == b.Path
}

// listWriteSuperseded reports whether a write of b could put an older list back. pre is the source as the write read
// it before its fetch (zero for none); cur is the source as a plan read it or the commit locked it. It is true when
// cur still reads the write's upstream and its last attempt or its revision moved since pre: a refresh, or another
// write, committed after the fetch began (a refresh moves neither the generation nor the definition). A delete (b
// nil) and a write that moves the source to another upstream are never superseded.
func listWriteSuperseded(pre, cur types.EgressListSource, exists bool, b *listSourceBody) bool {
	return b != nil && exists && sameListUpstream(cur, *b) &&
		(!cur.LastAttemptAt.Equal(pre.LastAttemptAt) || cur.Revision != pre.Revision)
}

// commitListPlan is the transaction of a plan. check, when set, judges the source row as locked (a held apply's
// base hash and fence, a direct write's listWriteSuperseded, a refresh's attempt); a source whose existence or
// generation moved, or a state that hashes differently, is errListMoved.
func (s *Server) commitListPlan(ctx context.Context, q store.Querier, p *listPlan, by string,
	check func(cur types.EgressListSource, exists bool) error) error {
	if err := store.LockGovernanceGraph(ctx, q); err != nil {
		return err
	}
	if err := store.LockGovernanceTarget(ctx, q, govKindEgressListSource, p.sourceID.String()); err != nil {
		return err
	}
	if p.touchesBoundary {
		if err := store.LockGovernanceTarget(ctx, q, govKindBoundary); err != nil {
			return err
		}
	}
	cur, err := store.GetEgressListSourceForUpdateQ(ctx, q, p.sourceID)
	exists := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if check != nil {
		if err := check(cur, exists); err != nil {
			return err
		}
	}
	if exists != p.exists || (exists && cur.Generation != p.gen) {
		return errListMoved
	}
	if err := lockListCreds(ctx, q, p); err != nil {
		return err
	}
	st, err := readListStateQ(ctx, q, p.credName)
	if err != nil {
		return err
	}
	if err := checkListFence(st, p.fence); err != nil {
		return err
	}
	if err := checkListCredExpiry(st, p, s.cfg.Now()); err != nil {
		return err
	}
	if st.hash() != p.state {
		return errListMoved
	}
	return s.writeListPlan(ctx, q, p, by)
}

// lockListCreds locks the version rows a plan changes or relied on, FOR UPDATE in id order (lock order step 5).
func lockListCreds(ctx context.Context, q store.Querier, p *listPlan) error {
	var ids []uuid.UUID
	for _, st := range p.credSteps {
		ids = append(ids, st.id)
	}
	if p.fence != nil {
		ids = append(ids, p.fence.credID)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	for _, id := range slices.Compact(ids) {
		if _, err := store.GetEgressListCredentialForUpdateQ(ctx, q, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// checkListFence compares what an Azure DevOps fetch relied on with the state read under the door lock: the
// destination resolved again from the site config, and the version it read.
func checkListFence(st listState, f *listFence) error {
	if f == nil {
		return nil
	}
	i := slices.IndexFunc(st.creds, func(c types.EgressListCredential) bool { return c.ID == f.credID })
	if i < 0 || (f.needActive && st.creds[i].State != types.ListCredentialActive) || st.creds[i].State == types.ListCredentialRetired {
		return &listFenceError{class: egresslist.ClassSourceChanged}
	}
	c := st.creds[i]
	fp, class := resolveListADO(st.site, c.ProviderRow, f.fp.RepoURL)
	switch {
	case class == egresslist.ClassADORowMissing:
		return &listFenceError{class: class}
	case class != "" || fp != f.fp:
		return &listFenceError{class: egresslist.ClassCredentialDestinationChanged}
	}
	return nil
}

// checkListCredExpiry refuses a plan that activates a version whose expiry has passed since the plan read it. Time
// moves no row the state hash covers, so the activation is checked against the clock under the commit's locks.
func checkListCredExpiry(st listState, p *listPlan, now time.Time) error {
	for _, step := range p.credSteps {
		if step.to != types.ListCredentialActive {
			continue
		}
		if c, ok := findListCred(st.creds, step.id); ok && !now.Before(c.ExpiresOn) {
			return &listFenceError{class: egresslist.ClassCredentialExpired}
		}
	}
	return nil
}

// writeListPlan runs the planned writes and the prepared inserts, under the locks commitListPlan took. It first
// marks the transaction as the list's, which the database's bound-knob guard lets change a knob a source keeps.
func (s *Server) writeListPlan(ctx context.Context, q store.Querier, p *listPlan, by string) error {
	if err := store.MarkListWriteQ(ctx, q); err != nil {
		return err
	}
	for _, b := range p.unbinds {
		if _, err := store.ClearListStampQ(ctx, q, b.ListTarget, b.Knob, p.sourceID); err != nil {
			return err
		}
	}
	switch {
	case p.del:
		if err := store.DeleteEgressListSourceQ(ctx, q, p.sourceID); err != nil {
			return err
		}
	case p.put != nil:
		if _, err := store.PutEgressListSourceQ(ctx, q, *p.put, by); errors.Is(err, store.ErrConflict) {
			return errListMoved // a racing write took the name or a knob first; the next attempt sees it
		} else if err != nil {
			return err
		}
	case p.content != nil:
		if err := store.SetEgressListContentQ(ctx, q, p.sourceID, p.content.revision, p.content.entries, p.at); err != nil {
			return err
		}
	case p.failure != "":
		if err := store.RecordEgressListFailureQ(ctx, q, p.sourceID, p.failure, p.at); err != nil {
			return err
		}
	}
	for _, st := range p.credSteps {
		if err := store.TransitionListCredentialQ(ctx, q, st.id, st.from, st.to, st.row); errors.Is(err, store.ErrNotFound) {
			return errListMoved // the version changed state since the plan read it
		} else if err != nil {
			return err
		}
	}
	if p.setCred != nil {
		if err := store.SetEgressListSourceCredentialQ(ctx, q, p.sourceID, *p.setCred); err != nil {
			return err
		}
	}
	if p.boundary != nil {
		if _, err := store.PutBoundaryQ(ctx, q, *p.boundary, by); err != nil {
			return err
		}
	}
	for _, u := range p.units {
		if _, err := store.WriteGovernanceUnitQ(ctx, q, u.ID, func([]types.GovernanceUnit, []types.GovernanceMembership) (types.GovernanceUnit, error) {
			return u, nil
		}); err != nil {
			return err
		}
	}
	for _, w := range p.stamps {
		if err := store.SetListStampQ(ctx, q, w.target, w.knob, w.stamp); err != nil {
			return err
		}
	}
	for i := range p.rows {
		if err := store.AppendPreparedAuditQ(ctx, q, &p.rows[i]); err != nil {
			return err
		}
	}
	return nil
}

// afterListCommit sends a committed plan's prepared rows to the store's sink and retires the masks of the
// versions it retired (their values stay masked through the registry's grace). A version this process never
// masked is left to the next mask pass, which loads its value first and then retires it, as for a retirement
// another replica ran.
func (s *Server) afterListCommit(ctx context.Context, p *listPlan) {
	if p == nil {
		return
	}
	for _, name := range p.evict {
		if s.listCredMasked(name) {
			s.evictListCredMask(name)
		}
	}
	var rows []types.AuditEvent
	rows = append(rows, p.rows...)
	for _, st := range p.credSteps {
		if st.row != nil {
			rows = append(rows, *st.row)
		}
	}
	s.emitListAudit(ctx, rows...)
}

// emitListAudit sends prepared rows, already committed, to the store's sink.
func (s *Server) emitListAudit(ctx context.Context, rows ...types.AuditEvent) {
	st, ok := s.cfg.Store.(store.ListSourceStore)
	if !ok {
		return
	}
	if sink := st.ListSourceSIEM(); sink != nil {
		for _, ev := range rows {
			_ = sink.Emit(context.WithoutCancel(ctx), ev)
		}
	}
}

// listLockError is the site-config door lock refused (writeLockRefused answers it).
type listLockError struct{ err error }

func (e *listLockError) Error() string { return "api: the site-config lock: " + e.err.Error() }
func (e *listLockError) Unwrap() error { return e.err }

// runListPlan plans and commits a list-source write, three attempts in all: an attempt whose commit found the
// state moved is planned again from a fresh read. Each plan runs before any lock; door then takes the site-config
// door lock around the commit (lock order step 1). A nil plan writes nothing. It returns the committed plan, or
// errListMoved after the third attempt.
func (s *Server) runListPlan(ctx context.Context, by string, door bool, plan func() (*listPlan, error),
	check func(cur types.EgressListSource, exists bool) error) (*listPlan, error) {
	for attempt := 1; ; attempt++ {
		p, err := plan()
		if err != nil || p == nil {
			return nil, err
		}
		err = s.commitListAttempt(ctx, by, door, p, check)
		if errors.Is(err, errListMoved) && attempt < listAttempts {
			continue
		}
		if err != nil {
			return nil, err
		}
		s.afterListCommit(ctx, p)
		return p, nil
	}
}

func (s *Server) commitListAttempt(ctx context.Context, by string, door bool, p *listPlan,
	check func(cur types.EgressListSource, exists bool) error) error {
	if door {
		lctx, unlock, err := s.lock(ctx, db.SiteConfigLockClass)
		if err != nil {
			return &listLockError{err: err}
		}
		defer unlock()
		ctx = lctx
	}
	return s.writeGovernance(ctx, func(q store.Querier) error { return s.commitListPlan(ctx, q, p, by, check) })
}
