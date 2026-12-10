// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Composed governance profiles (migration 0125): a profile may name a base (another profile, or the
// deployment default) and carry an overlay that can only narrow it. This file is the ONLY reader of a
// profile's authority. A composed row stores no ceiling or limits of its own, so a reader that
// took the stored row as authority would read it as empty (every limit unset) and fail OPEN;
// the resolver below composes from the deployment down, and a source guard
// (governance_compose_census_test.go) fails any other file in this package that calls the store's
// raw profile reads. types.GovernanceUnit is the stored row and ResolvedUnit is what
// every reader takes, so a reader left on the row stops compiling.
//
// A chain that cannot be read or composed returns an error and never a partial chain: every caller
// takes the branch it already has for a store failure, and a composition the meet cannot satisfy
// (overlayUnsatisfiableError) is the explicit deny-all state, refused with the authz reason
// governance_overlay_unsatisfiable.
package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// maxUnitDepthDefault is the longest unit path from the top when site_config.governance_max_depth
// is 0: Default (or a top-level unit) counts as 1. The configured limit is never above
// store.MaxUnitDepthCap, which bounds every walk here structurally.
const maxUnitDepthDefault = 16

var (
	errUnitCycle = errors.New("api: a governance profile chain repeats a profile")
	errUnitDepth = errors.New("api: a governance unit path is deeper than the configured maximum")
)

// ResolvedUnit is one profile as authority: the leaf's identity and contact beside the EFFECTIVE
// content composed from its chain. It carries nothing a member may not see except through
// AdminWarnings, which names bases and is never put on a member surface.
type ResolvedUnit struct {
	ID       uuid.UUID
	Name     string
	Contact  *policyref.Contact // the leaf's own: never inherited from a base
	Composed bool
	// Chain is the leaf first, then each base: admin surfaces only.
	Chain   []unitLink
	Ceiling types.RunPolicySpec
	Limits  types.GovernanceLimits
	// AuthoredResources is the CPU, memory, PIDs limit and disk the chain's own rows set, before Ceiling inherits
	// the deployment's size: a zero field is one no row set. The member cap reads its CPU and memory (#1949),
	// so a maximum with no size of its own is the size; provenance reads all of it, so a row that sets only
	// a disk is credited for its size.
	AuthoredResources types.ResourceLimits
	// Warnings name the LEAF only and never a base's name, id, overlay or contact: they reach a
	// member's 201 clamp_warnings.
	Warnings []string
	// AdminWarnings carry the base-level detail for GET /governance and the 409 bodies.
	AdminWarnings []string
	// PathProvenance is, per knob, the layer that last changed it from the deployment default to
	// Ceiling: the deployment, or the unit on the path whose step changed it (never a pass-through
	// unit, which changes nothing). It names the bases, so it is admin surfaces only.
	PathProvenance knobProvenance
	// StandaloneRoot says the chain's root is a standalone row: walls it states itself, which do not
	// follow a later change to the deployment default (a size it omits does). Display only: it
	// decides who provenance names, never a value.
	StandaloneRoot bool
}

// unitLink names one profile of a chain, with the knobs it locks for the units below it and its
// contact (markLocked reads both).
type unitLink struct {
	ID      uuid.UUID
	Name    string
	Locked  []string
	Contact *policyref.Contact
	// DomainReasons is the unit's stored reasons for its own allowlist's entries, which dispatch records.
	DomainReasons map[string]string
	// ListStamps names the list source and revision each of the unit's bound knobs holds, which dispatch records.
	ListStamps types.ListStamps
}

// overlayUnsatisfiableError is a composition the meet refuses: no value satisfies both the base and
// the overlay. Error() names the LEAF only and says nothing about the base, because it reaches a
// member's refusal; Detail is for an admin surface.
type overlayUnsatisfiableError struct {
	Leaf   string
	Detail string
}

func (e *overlayUnsatisfiableError) Error() string {
	return fmt.Sprintf("governance profile %q cannot be applied: nothing satisfies it and the profile it builds on together, "+
		"so runs under it are refused until an administrator fixes it", e.Leaf)
}

func isOverlayUnsatisfiable(err error) (*overlayUnsatisfiableError, bool) {
	var u *overlayUnsatisfiableError
	return u, errors.As(err, &u)
}

// resolveUnitByID is the resolver for a run's captured profile: the leaf and its ancestors in
// ONE statement, composed from the deployment down. store.ErrNotFound when the leaf is gone, which
// each caller reads its own way (a door has nothing to bind; revive refuses); any other error is a
// failed read and the caller fails closed.
func (s *Server) resolveUnitByID(ctx context.Context, id uuid.UUID) (*ResolvedUnit, error) {
	chain, err := s.cfg.Store.GetGovernanceUnitChain(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		return nil, fmt.Errorf("api: read the governance profile chain: %w", err)
	}
	if err := s.checkConfiguredDepth(ctx, chain); err != nil {
		return nil, err
	}
	return s.composeChain(chain)
}

// wallsChainRead is the chain of a run's own unit, leaf first, read as resolveUnitByID reads it and
// refused past the configured depth, for the Walls view's re-fold. A run with no unit has none: nil, nil.
func (s *Server) wallsChainRead(ctx context.Context, run types.AgentRun) ([]types.GovernanceUnit, error) {
	if run.UnitID == nil {
		return nil, nil
	}
	chain, err := s.cfg.Store.GetGovernanceUnitChain(ctx, *run.UnitID)
	if err != nil {
		return nil, fmt.Errorf("api: read the run's governance unit chain: %w", err)
	}
	if err := s.checkConfiguredDepth(ctx, chain); err != nil {
		return nil, err
	}
	return chain, nil
}

// unitLeafName is the name of the profile id names and nothing else: no chain is composed and no
// base is returned, so it is safe for a member surface. store.ErrNotFound when the profile is gone. It reads
// on the transaction ctx carries (withUnitScopeTx), so a held change's apply never asks the pool.
func (s *Server) unitLeafName(ctx context.Context, id uuid.UUID) (string, error) {
	if q, inTx := ctx.Value(unitScopeTxKey{}).(store.Querier); inTx {
		u, err := store.GetGovernanceUnitQ(ctx, q, id, false)
		return u.Name, err
	}
	chain, err := s.cfg.Store.GetGovernanceUnitChain(ctx, id)
	if err != nil {
		return "", err
	}
	return chain[0].Name, nil
}

// unitOutlines is every unit's id, name, kind and parent and nothing else: walls, overlay, limits
// and contact stay here, so no reader can take authority from what it returns. It is for the readers
// that only name units or walk their paths (the check's contexts, a legacy delete's activations).
func (s *Server) unitOutlines(ctx context.Context) ([]types.GovernanceUnit, error) {
	rows, err := s.cfg.Store.ListGovernanceUnits(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]types.GovernanceUnit, len(rows))
	for i, r := range rows {
		out[i] = types.GovernanceUnit{ID: r.ID, Name: r.Name, Kind: r.Kind, ParentID: r.ParentID}
	}
	return out, nil
}

// unitRowsForWrite is every stored unit row, for the readers that stand in for a profile write without
// making it (a held change's review and its impact's stand-in). They hand the rows to the write's own
// build, whose walls are composed here, and hash what units state for a change's base. The upgrade
// notice reads them too, asking only whether any row states a setting; no reader takes authority from
// a row it returns.
func (s *Server) unitRowsForWrite(ctx context.Context) ([]types.GovernanceUnit, error) {
	return s.cfg.Store.ListGovernanceUnits(ctx)
}

// unitResolution is one profile of the whole list with what composing it gave. Err is why it
// has no effective content (a cycle, a depth overflow, an unsatisfiable overlay), shown to admins
// rather than failing the list.
type unitResolution struct {
	Row      types.GovernanceUnit
	Resolved *ResolvedUnit
	Err      error
}

// resolveAllUnits composes every unit from ONE list read, for the readers that show the
// whole list. Default is a node like any other: its effective content is the deployment default.
func (s *Server) resolveAllUnits(ctx context.Context) ([]unitResolution, error) {
	rows, err := s.cfg.Store.ListGovernanceUnits(ctx)
	if err != nil {
		return nil, err
	}
	limit, err := s.unitDepthLimit(ctx)
	if err != nil {
		return nil, err
	}
	return s.composeAll(rows, limit), nil
}

// composeAll composes each row of an already-read list independently, refusing a path past limit.
func (s *Server) composeAll(rows []types.GovernanceUnit, limit int) []unitResolution {
	byID := unitsByID(rows)
	out := make([]unitResolution, len(rows))
	for i, row := range rows {
		out[i] = unitResolution{Row: row}
		chain, err := chainFromRows(byID, row.ID, limit)
		if err == nil {
			out[i].Resolved, err = s.composeChain(chain)
		}
		out[i].Err = err
	}
	return out
}

func unitsByID(rows []types.GovernanceUnit) map[uuid.UUID]types.GovernanceUnit {
	byID := make(map[uuid.UUID]types.GovernanceUnit, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	return byID
}

// chainFromRows walks id's bases through an in-memory list, leaf first, refusing a repeat
// (errUnitCycle), a path longer than limit (errUnitDepth) and a base the list lacks.
func chainFromRows(byID map[uuid.UUID]types.GovernanceUnit, id uuid.UUID, limit int) ([]types.GovernanceUnit, error) {
	var chain []types.GovernanceUnit
	for cur := &id; cur != nil; {
		row, ok := byID[*cur]
		if !ok {
			return nil, fmt.Errorf("api: governance profile %s names a base that does not exist", id)
		}
		if slices.ContainsFunc(chain, func(r types.GovernanceUnit) bool { return r.ID == row.ID }) {
			return nil, errUnitCycle
		}
		if len(chain) == min(limit, store.MaxUnitDepthCap) {
			return nil, errUnitDepth
		}
		chain = append(chain, row)
		cur = row.ParentID
	}
	return chain, nil
}

// checkUnitChain refuses a chain that is not a clean line to a root: an id that repeats, a link
// that does not point at the next row, a standalone row with a base above it, or a last row that
// still names a base (the bound cut the chain short, or the base is missing). limit is the longest
// path it admits.
func checkUnitChain(chain []types.GovernanceUnit, limit int) error {
	seen := make(map[uuid.UUID]bool, len(chain))
	for i, r := range chain {
		if seen[r.ID] {
			return errUnitCycle
		}
		seen[r.ID] = true
		if r.ParentID != nil && !r.Composed() {
			return fmt.Errorf("api: governance profile %s has a base but no overlay", r.ID)
		}
		if i+1 < len(chain) && (r.ParentID == nil || *r.ParentID != chain[i+1].ID) {
			return fmt.Errorf("api: governance profile chain is not contiguous at %s", r.ID)
		}
	}
	last := chain[len(chain)-1]
	if last.ParentID != nil {
		switch {
		case seen[*last.ParentID]:
			return errUnitCycle
		case len(chain) >= limit:
			return errUnitDepth
		}
		// The base was not read: only reachable from a store that returned a short chain.
		return fmt.Errorf("api: governance profile %s names a base that was not read", last.ID)
	}
	if len(chain) > limit {
		return errUnitDepth
	}
	return nil
}

// composeChain composes a chain (leaf first) from the top down. Its shape is checked at the store's
// cap; the configured depth is the caller's (checkConfiguredDepth, chainFromRows).
func (s *Server) composeChain(chain []types.GovernanceUnit) (*ResolvedUnit, error) {
	return s.composeChainObserved(chain, nil)
}

// composeChainObserved is composeChain that hands obs each step that sets the chain's walls, top down:
// the deployment's, when the root is Default or a composed row with no base, then each unit that is not
// a pass-through. A standalone root is no step. A nil obs is handed nothing, and no step is built for it.
func (s *Server) composeChainObserved(chain []types.GovernanceUnit, obs wallsObserver) (*ResolvedUnit, error) {
	if len(chain) == 0 {
		return nil, errors.New("api: an empty governance profile chain")
	}
	if err := checkUnitChain(chain, store.MaxUnitDepthCap); err != nil {
		return nil, err
	}
	leaf := chain[0]
	out := &ResolvedUnit{ID: leaf.ID, Name: leaf.Name, Contact: leaf.Contact, Composed: leaf.Composed()}
	for _, r := range chain {
		out.Chain = append(out.Chain, unitLink{ID: r.ID, Name: r.Name, Locked: r.LockedKnobs, Contact: r.Contact, DomainReasons: r.DomainReasons,
			ListStamps: r.ListStamps})
	}
	root := len(chain) - 1
	var base composer.Authority
	next := root
	switch {
	case chain[root].Kind == types.UnitKindDefault:
		// Default's walls are the deployment default, read now; the row stores none.
		base = s.deploymentAuthority()
		next = root - 1
	case chain[root].Composed():
		// A composed row with no base: a store read before the unit-tree migration put it under Default.
		base = s.deploymentAuthority()
	default:
		var warns []string
		base, warns = s.standaloneAuthority(chain[root])
		out.StandaloneRoot = true
		if r := chain[root].Ceiling.Resources; r != nil {
			out.AuthoredResources = *r
		}
		out.AdminWarnings = append(out.AdminWarnings, warns...)
		if root == 0 {
			out.Warnings = warns
		}
		next = root - 1
	}
	if obs != nil && !out.StandaloneRoot {
		obs(wallsRefoldDeploymentStep(base.Ceiling))
	}
	// The path's provenance, step by step. A default-rooted or base-less chain starts from the
	// deployment's walls with its own size filled in: that fill-in is the deployment's (Default's
	// root changes nothing), and each step's changes are its unit's. A standalone root's walls are
	// the root's whether or not they equal the deployment's, since a change to the deployment default
	// does not reach them; only a size it omits follows the deployment. The exception is the root's
	// grants, which standaloneAuthority re-intersects against the deployment's, so a redeploy can drop
	// one; they are still the root's to state.
	deployment := s.deploymentAuthority().Ceiling
	last := policyref.Provenance{Layer: policyref.LayerUnit, Name: chain[root].Name}
	if out.StandaloneRoot {
		out.PathProvenance = startProvenance(last)
		if out.AuthoredResources == (types.ResourceLimits{}) {
			out.PathProvenance["resources"] = deploymentProvenance
		}
	} else {
		out.PathProvenance = startProvenance(deploymentProvenance)
		out.PathProvenance.setBy(last, deployment, base.Ceiling)
	}
	for i := next; i >= 0; i-- {
		if chain[i].Mode == types.UnitModePassThrough {
			continue // its parent's walls exactly: the step is the identity
		}
		before := base.Ceiling.Clone()
		var err error
		if base, err = s.applyStep(out, base, chain[i], i == 0); err != nil {
			return nil, err
		}
		last = policyref.Provenance{Layer: policyref.LayerUnit, Name: chain[i].Name}
		out.PathProvenance.setBy(last, before, base.Ceiling)
		if obs != nil {
			obs(wallsRefoldUnitStep(chain[i], before, base.Ceiling))
		}
	}
	out.Ceiling, out.Limits = base.Ceiling, base.Limits
	if out.Composed {
		out.Ceiling.Resources = s.inheritDeploymentResources(out.Ceiling.Resources)
	}
	if !out.StandaloneRoot {
		out.PathProvenance.resetUnchanged(deploymentProvenance, deployment, out.Ceiling)
	}
	return out, nil
}

// deploymentAuthority is the root of a chain whose root names no base: the deployment default, with
// the deployment's own size filled in for a field it leaves unset, and no limits.
func (s *Server) deploymentAuthority() composer.Authority {
	spec := s.cfg.DefaultPolicy.Clone()
	spec.Resources = s.inheritDeploymentResources(spec.Resources)
	return composer.Authority{Ceiling: spec}
}

// standaloneAuthority is a standalone row's authority exactly as the resolver has always read it:
// a size it omits inherited from the deployment, its grants re-intersected against the deployment's
// (a redeploy may have dropped one), and a dropped push-rules warning.
func (s *Server) standaloneAuthority(p types.GovernanceUnit) (composer.Authority, []string) {
	spec := p.Ceiling.Clone()
	spec.Resources = s.inheritDeploymentResources(spec.Resources)
	kept, warns := reintersectGovernanceGrants(spec.EligibleGrants, s.cfg.DefaultPolicy.EligibleGrants, p.Name)
	spec.EligibleGrants = kept
	warns = append(warns, droppedPushRulesWarning(spec, s.cfg.DefaultPolicy, p.Name)...)
	return composer.Authority{Ceiling: spec, Limits: p.Limits}, warns
}

// overlayOf is a composed row's overlay as the composer takes it.
func overlayOf(p types.GovernanceUnit) composer.Overlay {
	ov := composer.Overlay{}
	if p.Overlay != nil {
		ov.Ceiling = *p.Overlay
	}
	if p.OverlayLimits != nil {
		ov.Limits = *p.OverlayLimits
	}
	return ov
}

// applyStep narrows base by one composed row's overlay: the meet, then the row's own grants
// re-intersected against that resolved base. leaf says the row is the profile being resolved, whose
// warnings are the only ones a member sees.
func (s *Server) applyStep(out *ResolvedUnit, base composer.Authority, row types.GovernanceUnit, leaf bool) (composer.Authority, error) {
	res, warns, err := composer.ApplyUnitOverlay(base, overlayOf(row))
	if err == nil {
		if msg := governanceLimitsRefusal(res.Limits); msg != "" {
			err = &composer.OverlayError{Reason: composer.ReasonOverlayUnsatisfiable, Field: "limits", Detail: msg}
		}
	}
	if err != nil {
		return composer.Authority{}, &overlayUnsatisfiableError{Leaf: out.Name,
			Detail: fmt.Sprintf("governance profile %q: %v", row.Name, err)}
	}
	for _, w := range warns {
		out.AdminWarnings = append(out.AdminWarnings, fmt.Sprintf("governance profile %q: overlay %s", row.Name, w))
		if leaf {
			field, _, _ := strings.Cut(w, ": ")
			out.Warnings = append(out.Warnings, fmt.Sprintf(
				"governance profile %q: its overlay names %s beyond what the profile it builds on allows, so it was narrowed", row.Name, field))
		}
	}
	baseAuthored := out.AuthoredResources
	out.AuthoredResources = authoredAfter(baseAuthored, row, res)
	// The member cap never rises above the base's, whatever the base became after this overlay was
	// written: a maximum the base no longer bounds is lowered to the base's own cap, and said so.
	baseCap := s.memberCapOf(baseAuthored, base.Limits, base.Ceiling.Resources)
	resCap := s.memberCapOf(out.AuthoredResources, res.Limits, res.Ceiling.Resources)
	if raises := memberCapRaises(resCap, baseCap); len(raises) > 0 {
		// The result's member default is within the base's (its size is the meet's), so a maximum of
		// the base's cap brings the cap down to it.
		if resCap.CPUMillis > baseCap.CPUMillis {
			res.Limits.MaxCPUMillis = baseCap.CPUMillis
		}
		if resCap.MemoryMiB > baseCap.MemoryMiB {
			res.Limits.MaxMemoryMiB = baseCap.MemoryMiB
		}
		for _, field := range raises {
			out.AdminWarnings = append(out.AdminWarnings, fmt.Sprintf("governance profile %q: overlay limits.%s: above the member cap of the profile it builds on, lowered to it", row.Name, field))
		}
		if leaf {
			out.Warnings = append(out.Warnings, fmt.Sprintf(
				"governance profile %q: its overlay names a member size beyond what the profile it builds on allows, so it was narrowed", row.Name))
		}
	}
	// The meet passes the overlay's own grants through unchanged: bound them by the resolved base.
	if row.Overlay != nil && row.Overlay.EligibleGrants != nil {
		kept := res.Ceiling.EligibleGrants[:0:0]
		for _, g := range res.Ceiling.EligibleGrants {
			if err := governanceGrantWithinCeiling(g, base.Ceiling.EligibleGrants); err != nil {
				out.AdminWarnings = append(out.AdminWarnings, fmt.Sprintf(
					"governance profile %q: dropped %s grant no longer within the profile it builds on (%v)", row.Name, g.Kind, err))
				if leaf {
					out.Warnings = append(out.Warnings, fmt.Sprintf(
						"governance profile %q: dropped %s grant the profile it builds on no longer allows", row.Name, g.Kind))
				}
				continue
			}
			kept = append(kept, g)
		}
		res.Ceiling.EligibleGrants = kept
	}
	return res, nil
}
