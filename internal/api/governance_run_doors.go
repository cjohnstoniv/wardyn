// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// The governance limits that reach past create: deny_ui_apps strips ui_apps
// at create and closes the UI gateway (#1391), deny_interactive closes the
// terminal attach and the SSH gateway (#1392). The create-path refusals are
// denyUserGovernance's.
//
// The gateway doors key on the profile the RUN was created under, read as it
// stands now so a limit an admin sets later reaches runs already going, and
// never on the caller's ceiling: only the owner or a super admin gets this
// far, and the SSH lane has no session to resolve a ceiling from. A super
// admin is exempt at every door, as at create (effectiveCeiling resolves no
// profile for an operator).

// runUnit is the governance profile run was created under, as it stands
// now and composed from its chain (governance_compose.go): a child sees what its base
// carries today, so an edit to the base reaches runs already going. nil when the run captured none
// (an unassigned or super-admin owner), or when the run has ended and the profile has since been
// deleted, which leaves nothing to bind — the run-limits reclamp reads a deleted profile the same way.
// A run that has not ended and whose profile is gone is errRunUnitMissing: its entry limits cannot be
// read, so every door stays shut. An error is returned, never read as "no profile": a base that cannot
// be read, a chain that loops or runs deeper than the maximum unit depth, and a composition nothing
// satisfies all close the door. ownerUnit (revive) refuses a deleted profile instead, since a revive
// re-issues authority while a door only narrows a session; the two are left apart on purpose.
func (s *Server) runUnit(ctx context.Context, run types.AgentRun) (*ResolvedUnit, error) {
	var p *ResolvedUnit
	if run.UnitID != nil {
		var err error
		p, err = s.resolveUnitByID(ctx, *run.UnitID)
		switch {
		case errors.Is(err, store.ErrNotFound) && !run.State.IsTerminal():
			return nil, errRunUnitMissing
		case errors.Is(err, store.ErrNotFound):
			p = nil
		case err != nil:
			return nil, fmt.Errorf("resolve the run's governance profile: %w", err)
		}
	}
	// The run's captured restrictions are met into its limits at their current spec (restrictions.go).
	return s.foldRestrictionLimits(ctx, run, p)
}

// errRunUnitMissing is a run that has not ended whose governance profile does not exist.
var errRunUnitMissing = errors.New("the governance profile this run was launched under does not exist")

// refuseRunUnitError answers a door whose profile read failed: a live run whose profile is gone is the
// audited authz refusal governance_unit, a composition nothing satisfies is governance_overlay_unsatisfiable
// (naming the run's own profile only), anything else a 500, and either way the door stays shut. True when
// it has answered.
func (s *Server) refuseRunUnitError(w http.ResponseWriter, r *http.Request, target, op string, run types.AgentRun, err error) bool {
	if errors.Is(err, errRunUnitMissing) {
		// The profile is gone, so the refusal names the unit layer with no name, and the site's policy_help
		// as a profile with no contact of its own gets (unitRefOrSiteHelp).
		var help *policyref.Contact
		if sc, ok := s.siteConfigSnapshot(r.Context()); ok {
			help = sc.PolicyHelp
		}
		return s.refuse(w, r, authz.Deny(authz.ReasonGovernanceUnit, target,
			"The governance profile this run was launched under no longer exists; start a new run.").OnRun(run.ID).
			WithPolicy(policyref.Project(policyref.SourceUnit, "", help)))
	}
	if u, ok := isOverlayUnsatisfiable(err); ok {
		return s.refuse(w, r, authz.Deny(authz.ReasonGovernanceOverlayUnsatisfiable, target, u.Error()).OnRun(run.ID))
	}
	if issuerOpeningIn(r.Context()) {
		refuseIssuerOpeningUnread(r.Context(), w, op, issuerOpeningUnverifiableMsg, err)
		return true
	}
	writeServerError(w, r, op, err)
	return true
}

// interactiveDeniedUnit names the profile whose deny_interactive closes a
// live session into run — a terminal attach, an SSH connection, the desktop, whether a VM's or a
// declared noVNC app, the desktop's file transfers or a desktop sign-in — or "" when none does. The create path already refuses an interactive run under
// the limit; this closes the shell a person could still open in a task or exec
// run. The harness sign-in run is exempt, as harnessLoginGovernance exempts it
// at create: its terminal is a device-code step, not the member's session.
func (s *Server) interactiveDeniedUnit(ctx context.Context, run types.AgentRun) (string, error) {
	p, err := s.interactiveDeniedBy(ctx, run)
	if err != nil || p == nil {
		return "", err
	}
	return p.Name, nil
}

// interactiveDeniedBy is interactiveDeniedUnit's profile itself, nil when no
// profile closes the session, so the attach refusal can name the policy as well.
func (s *Server) interactiveDeniedBy(ctx context.Context, run types.AgentRun) (*ResolvedUnit, error) {
	if run.Task == harnessLoginTask {
		return nil, nil
	}
	p, err := s.runUnit(ctx, run)
	if err != nil || p == nil || !p.Limits.DenyInteractive {
		return nil, err
	}
	return p, nil
}

// refuseInteractiveAttach is the terminal attach's deny_interactive door: true
// when it has answered. Callers skip it for a super admin.
func (s *Server) refuseInteractiveAttach(w http.ResponseWriter, r *http.Request, run types.AgentRun) bool {
	p, err := s.interactiveDeniedBy(r.Context(), run)
	if err != nil {
		return s.refuseRunUnitError(w, r, "runs.attach", "attach", run, err)
	}
	if p == nil {
		return false
	}
	return s.refuse(w, r, authz.Deny(authz.ReasonGovernanceUnit, "runs.attach", fmt.Sprintf(
		"attaching is not allowed under the governance profile %q this run was launched under: it denies interactive sessions.", p.Name)).OnRun(run.ID).WithPolicy(s.unitRefWithSiteHelp(r.Context(), p)).OnKnob(s.runLockOf(r.Context(), p, "deny_interactive")))
}

// refuseUIAppsDenied is the UI gateway's deny_ui_apps door, for a run created
// before the limit was set (a run created after it carries no ui_apps at all,
// boundUIApps): true when it has answered. Callers skip it for a super admin.
func (s *Server) refuseUIAppsDenied(w http.ResponseWriter, r *http.Request, run types.AgentRun) bool {
	p, err := s.runUnit(r.Context(), run)
	if err != nil {
		return s.refuseRunUnitError(w, r, "runs.ui_apps", "ui gateway", run, err)
	}
	if p == nil || !p.Limits.DenyUIApps {
		return false
	}
	return s.refuse(w, r, authz.Deny(authz.ReasonGovernanceUnit, "runs.ui_apps", fmt.Sprintf(
		"UI apps are not allowed under the governance profile %q this run was launched under.", p.Name)).OnRun(run.ID).WithPolicy(s.unitRefWithSiteHelp(r.Context(), p)).OnKnob(s.runLockOf(r.Context(), p, "deny_ui_apps")))
}

// boundUIApps is deny_ui_apps at create, called from both of resolveRunPolicy's
// arms like boundResources, since composer.Clamp never sees the default
// arm's spec. It binds whoever the ceiling's limits bind: an assigned member or
// security admin, never an operator. Audited as a drop unless dryRun.
func (s *Server) boundUIApps(ctx context.Context, r *http.Request, spec *types.RunPolicySpec, ceiling governanceCeiling, dryRun bool) []string {
	if !s.uiAppsDenied(r, *spec, ceiling) {
		warns := s.boundInboundApps(ctx, r, spec, ceiling, dryRun)
		return append(warns, s.desktopAppsDeniedWarnings(r, *spec, ceiling)...)
	}
	dropped := make([]string, 0, len(spec.UIApps))
	for _, a := range spec.UIApps {
		dropped = append(dropped, fmt.Sprintf("%s:%d", a.Name, a.Port))
	}
	spec.UIApps = nil
	if !dryRun {
		s.recordRefusal(ctx, r, authz.Drop(authz.ReasonGovernanceUnit, "runs.ui_apps", dropped))
	}
	return []string{fmt.Sprintf("dropped %d ui_app(s) denied by governance profile %q: %s",
		len(dropped), ceiling.Unit.Name, strings.Join(dropped, ","))}
}

// boundInboundApps is deny_interactive at create for the inbound apps in ui_apps, the half of boundUIApps
// that runs when deny_ui_apps has not already stripped them all: a service port can serve a shell, so an
// inbound app under a no-shell profile would make the wall advisory. It drops the inbound apps whole and
// keeps the rest, audited as a drop unless dryRun, like deny_ui_apps.
func (s *Server) boundInboundApps(ctx context.Context, r *http.Request, spec *types.RunPolicySpec, ceiling governanceCeiling, dryRun bool) []string {
	if !s.inboundAppsDenied(r, *spec, ceiling) {
		return nil
	}
	var dropped []string
	kept := make([]types.UIApp, 0, len(spec.UIApps))
	for _, a := range spec.UIApps {
		if a.Inbound {
			dropped = append(dropped, fmt.Sprintf("%s:%d", a.Name, a.Port))
			continue
		}
		kept = append(kept, a)
	}
	spec.UIApps = kept
	if !dryRun {
		s.recordRefusal(ctx, r, authz.Drop(authz.ReasonGovernanceUnit, "runs.ui_apps", dropped))
	}
	return []string{fmt.Sprintf("dropped %d inbound ui_app(s) denied by governance profile %q, which denies interactive sessions: %s",
		len(dropped), ceiling.Unit.Name, strings.Join(dropped, ","))}
}

// inboundAppsDenied is the one predicate for deny_interactive binding this run's inbound ui_apps, read by
// boundInboundApps and applicationUIAppsRefusal alike, as uiAppsDenied is for deny_ui_apps.
func (s *Server) inboundAppsDenied(r *http.Request, spec types.RunPolicySpec, ceiling governanceCeiling) bool {
	return ceiling.Unit != nil && ceiling.Limits.DenyInteractive && !s.runUngoverned(r.Context()) &&
		slices.ContainsFunc(spec.UIApps, func(a types.UIApp) bool { return a.Inbound })
}

// desktopAppsDeniedWarning is the create and preflight sentence for a run that keeps a desktop app under a profile
// that denies interactive sessions: every door that opens a desktop refuses it there (refuseInteractiveAttach), so
// the run is warned, not changed, and a limit lifted later reaches it as any door's limit does.
const desktopAppsDeniedWarning = "The governance profile %q denies interactive sessions, so this run's desktop will not open: %s."

// desktopAppsDeniedWarnings is that sentence for spec's desktop apps (types.UIApp.IsDesktop) under ceiling, or nil. It
// binds whoever inboundAppsDenied binds, and reads the spec after the inbound drop, so an app already dropped is not named.
func (s *Server) desktopAppsDeniedWarnings(r *http.Request, spec types.RunPolicySpec, ceiling governanceCeiling) []string {
	if ceiling.Unit == nil || !ceiling.Limits.DenyInteractive || s.runUngoverned(r.Context()) {
		return nil
	}
	var names []string
	for _, a := range spec.UIApps {
		if a.IsDesktop() {
			names = append(names, a.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return []string{fmt.Sprintf(desktopAppsDeniedWarning, ceiling.Unit.Name, strings.Join(names, ", "))}
}

// uiAppsDenied is the one predicate for deny_ui_apps binding this run's ui_apps: boundUIApps strips by it and an
// application's create refusal reads it, so the two cannot disagree. It binds whoever the ceiling's limits bind.
func (s *Server) uiAppsDenied(r *http.Request, spec types.RunPolicySpec, ceiling governanceCeiling) bool {
	return ceiling.Unit != nil && ceiling.Limits.DenyUIApps && len(spec.UIApps) > 0 && !s.runUngoverned(r.Context())
}

// applicationUIAppsDeniedMsg, applicationUIAppsNotAllowedMsg and applicationInboundDeniedMsg are the three sentences of
// the refusal below, one reason: a person has to tell a profile that denies every UI app, an allowed-apps list that
// lacks theirs and a profile that denies interactive sessions to an inbound app apart.
const (
	applicationUIAppsDeniedMsg     = "This profile does not allow UI apps, so an application can't declare one."
	applicationUIAppsNotAllowedMsg = "This profile's list of allowed apps does not include the app this application declares, so it can't be created."
	applicationInboundDeniedMsg    = "This profile does not allow interactive sessions, so an application can't declare an inbound app."
)

// applicationUIAppsRefusal refuses a shape-application run that would be created without the app it declared:
// the run is an application only through that app. It is either deny_ui_apps stripping the app, or the ceiling's
// allowed-apps list having stripped it already (boundRunUserSpec), which leaves the resolved spec with none.
// resolveRunPolicy calls it for create and for preflight alike, on the policy as resolved, before boundUIApps drops
// anything. Other shapes keep the strip-and-warn behaviour. It keys on what the request declared
// (applicationServer, or a stored policy_id whose apps storedPolicyApplicationRefusal has checked), never on the
// resolved spec alone: a background application that declares no app still inherits the ceiling's, and denying
// that one strips nothing the person asked for.
func (s *Server) applicationUIAppsRefusal(r *http.Request, req createRunRequest, spec types.RunPolicySpec, ceiling governanceCeiling) *runRefusal {
	if req.Shape != client.RunShapeApplication || !(applicationServer(req) || applicationOnStoredPolicy(req)) {
		return nil
	}
	declared, _ := requestPolicyRules(req)
	if declared == nil { // a stored policy_id declares what it resolved to
		declared = &spec
	}
	switch {
	case s.uiAppsDenied(r, spec, ceiling):
		return runError(http.StatusUnprocessableEntity, reasonRunApplicationUIAppsDenied, applicationUIAppsDeniedMsg)
	case s.inboundAppsDenied(r, *declared, ceiling): // an inherited inbound app is boundInboundApps' to strip
		return runError(http.StatusUnprocessableEntity, reasonRunApplicationUIAppsDenied, applicationInboundDeniedMsg)
	case len(spec.UIApps) == 0: // declared, and none left without deny_ui_apps: the ceiling's allowed list took it
		return runError(http.StatusUnprocessableEntity, reasonRunApplicationUIAppsDenied, applicationUIAppsNotAllowedMsg)
	}
	return nil
}
