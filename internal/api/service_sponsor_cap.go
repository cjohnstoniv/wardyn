// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The sponsor cap. A service identity with sponsor_cap reaches no more than the same request, made by any one
// of its current sponsors (its sponsor and each co-sponsor), would: its ceiling is met with the ceiling each
// sponsor's last sign-in derives, and each capability grant it holds must be one every sponsor holds too. The
// strictest sponsor bounds it, and a sponsor whose access cannot be read refuses it. A sponsor is read as a set
// of values (sponsorIdentity), never as the request's own identity, and what the sponsor's resolve would write
// is silenced, so no row names a sponsor as actor for a request the service made.

const (
	serviceSponsorUnresolvedMsg  = "This service identity is capped by its sponsor's access, and that access could not be read for this request: its sponsor must have signed in and be able to run in the same unit"
	serviceSponsorCapConflictMsg = "This service identity is capped by its sponsor's access, and nothing satisfies both its own governance profile and its sponsor's for this request: an administrator changes one of the two, or turns the cap off"
)

// errServiceSponsorUnresolved is a capped request whose sponsor's access could not be read. It never wraps the
// inner error, so the service is never given the sponsor's own "sign in again" sentence.
type errServiceSponsorUnresolved struct{ sponsor, cause string }

func (e *errServiceSponsorUnresolved) Error() string { return serviceSponsorUnresolvedMsg }

// errServiceSponsorCapConflict is a capped request where no value satisfies the service's profile and its
// sponsor's for a setting (field).
type errServiceSponsorCapConflict struct{ sponsor, field string }

func (e *errServiceSponsorCapConflict) Error() string { return serviceSponsorCapConflictMsg }

// The causes of errServiceSponsorUnresolved, as the audit row's cause names them.
const (
	sponsorCauseNoSSO              = "no_single_sign_on"
	sponsorCauseNoSignIn           = "no_sign_in"
	sponsorCauseSignInRefused      = "sign_in_refused"
	sponsorCauseGroupsStale        = string(authz.ReasonGroupsSnapshotStale)
	sponsorCauseNotAContext        = "not_a_context"
	sponsorCauseUserTypeUnknown    = string(authz.ReasonUserTypeUnknown)
	sponsorCauseProfileUnsatisfied = "sponsor_profile_unsatisfiable"
	sponsorCauseUnreadable         = "unreadable"
)

// sponsorIdentity is a service's sponsor as their last sign-in record derives them.
type sponsorIdentity struct {
	sub, email, role, userType string
	groups                     []string
	truncated                  bool
}

// sponsorContext is a context that resolves as id, under choice, writing no row. It is cancelled with ctx; the
// caller defers stop. It carries no value of the request but the context choice: the request's service marker
// would recurse into the cap, and its capability and ceiling memos would hand back the service's own answers.
func sponsorContext(ctx context.Context, id sponsorIdentity, choice contextChoice) (context.Context, func()) {
	base, cancel := context.WithCancel(context.Background())
	stopAfter := context.AfterFunc(ctx, cancel)
	base = withHumanIdentity(base, id.sub, id.email, id.role, id.userType, id.groups, id.truncated)
	base = withContextChoice(base, choice)
	base = withDisplayRead(base)
	return base, func() { stopAfter(); cancel() }
}

// signInRecordReader is the store that keeps each person's last sign-in with its roles claim.
type signInRecordReader interface {
	GetSignInRecord(ctx context.Context, principal string) (store.SignInRecord, error)
}

var _ signInRecordReader = store.PG{}

// resolveSponsorIdentity reads the sponsor as their last sign-in record derives them, as a queued start and
// GET /people read a person. Every failure is an *errServiceSponsorUnresolved.
func (s *Server) resolveSponsorIdentity(ctx context.Context, sponsor string) (sponsorIdentity, error) {
	fail := func(cause string) (sponsorIdentity, error) {
		return sponsorIdentity{}, &errServiceSponsorUnresolved{sponsor: sponsor, cause: cause}
	}
	unreadable := func(what string, err error) (sponsorIdentity, error) {
		slog.ErrorContext(ctx, "api: "+what, slog.Any("err", err))
		return fail(sponsorCauseUnreadable)
	}
	if s.cfg.OIDC == nil {
		return fail(sponsorCauseNoSSO)
	}
	rs, ok := s.cfg.Store.(signInRecordReader)
	if !ok {
		return fail(sponsorCauseUnreadable)
	}
	rec, err := rs.GetSignInRecord(ctx, sponsor)
	if errors.Is(err, store.ErrNotFound) {
		return fail(sponsorCauseNoSignIn)
	}
	if err != nil {
		return unreadable("read the sponsor's sign-in record", err)
	}
	// The sign-in that wrote the record was admitted under the email rules of its day: what the callback would
	// refuse of the same sign-in now gives the sponsor no authority. A record that kept no positive
	// email_verified (one from before it was kept) fails a verified-email requirement until the sponsor signs in
	// again.
	var verified *bool
	if rec.EmailVerified {
		yes := true
		verified = &yes
	}
	if s.cfg.OIDC.EmailGate(rec.Email, verified) != "" {
		return fail(sponsorCauseSignInRefused)
	}
	rows, err := s.cfg.Store.ListRoleMappings(ctx)
	if err != nil {
		return unreadable("read the role mappings for the sponsor", err)
	}
	userTypes, err := s.cfg.Store.ListUserTypes(ctx)
	if err != nil {
		return unreadable("read the user types for the sponsor", err)
	}
	// The roles claim is read as the sign-in kept it: the groups cap can push a role out of the group list. A
	// record from before the claim was kept has none (nil), which derives from the groups alone, as it did.
	d := s.cfg.OIDC.PreviewRoleAgainst(toOIDCRoleMappings(rows), userTypes, rec.Roles, rec.Groups, rec.Email)
	if !d.OK() {
		return fail(sponsorCauseSignInRefused)
	}
	role := d.Role
	if rec.Truncated && roleIsTheDefault(d) {
		// A group the snapshot lacks may map the sponsor lower: a default admin is not taken for one.
		role = oidc.RoleUser
	}
	return sponsorIdentity{sub: sponsor, email: rec.Email, role: role, userType: d.UserType,
		groups: rec.Groups, truncated: rec.Truncated}, nil
}

// sponsorResolveError is the typed refusal for an error from the sponsor's own resolve.
func sponsorResolveError(ctx context.Context, sponsor string, err error) error {
	var notYours *errWorkspaceUnitNotYours
	cause := sponsorCauseUnreadable
	switch {
	case errors.Is(err, errGroupsSnapshotStale):
		cause = sponsorCauseGroupsStale
	case errors.Is(err, errUserTypeUnknown):
		cause = sponsorCauseUserTypeUnknown
	case errors.Is(err, errUnitNotAContext), errors.As(err, &notYours):
		cause = sponsorCauseNotAContext
	default:
		if _, ok := isOverlayUnsatisfiable(err); ok {
			cause = sponsorCauseProfileUnsatisfied
		} else {
			slog.ErrorContext(ctx, "api: resolve the sponsor's ceiling", slog.Any("err", err))
		}
	}
	return &errServiceSponsorUnresolved{sponsor: sponsor, cause: cause}
}

// cappedSponsors are the current sponsors of the service identity ctx's request was made by, its sponsor
// first, and whether its row has sponsor_cap. A request that is not a service's, a store without service
// identities and a row that is gone are not capped: a gone identity's token is refused before any resolve.
func (s *Server) cappedSponsors(ctx context.Context) (sponsors []string, capped bool, err error) {
	name, _, ok := serviceIdentityFromContext(ctx)
	if !ok {
		return nil, false, nil
	}
	if _, has := s.cfg.Store.(store.ServiceIdentityStore); !has {
		return nil, false, nil
	}
	si, err := s.serviceRecord(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !si.SponsorCap {
		return nil, false, nil
	}
	return si.Sponsors(), true, nil
}

// recordSponsorCapRefusal records the cap's refusal on the request's own ctx, so the actor is the service (or,
// at a revive, whoever revives), and names the sponsor who blocked it. It records nothing for a read that only
// displays.
func (s *Server) recordSponsorCapRefusal(ctx context.Context, err error) {
	if isDisplayRead(ctx) {
		return
	}
	var unresolved *errServiceSponsorUnresolved
	var conflict *errServiceSponsorCapConflict
	switch {
	case errors.As(err, &unresolved):
		s.recordRefusal(ctx, nil, authz.Deny(authz.ReasonServiceSponsorUnresolved, "governance.ceiling", serviceSponsorUnresolvedMsg).With("cause", unresolved.cause).With(audit.SponsorBlockingKey, unresolved.sponsor))
	case errors.As(err, &conflict):
		s.recordRefusal(ctx, nil, authz.Deny(authz.ReasonServiceSponsorCapConflict, "governance.ceiling", serviceSponsorCapConflictMsg).With("field", conflict.field).With(audit.SponsorBlockingKey, conflict.sponsor))
	}
}

// sponsorChainCeiling is the ceiling below the boundary that sponsor's own request, under choice, would get.
func (s *Server) sponsorChainCeiling(ctx context.Context, id sponsorIdentity, choice contextChoice) (governanceCeiling, error) {
	sctx, stop := sponsorContext(ctx, id, choice)
	defer stop()
	sc, err := s.resolveChainCeiling(sctx)
	if err != nil {
		return governanceCeiling{}, sponsorResolveError(ctx, id.sub, err)
	}
	return sc, nil
}

// sponsorCapCeiling meets c, a request's ceiling below the boundary, with every sponsor's in turn when the
// request is a capped service identity's: the result is what the strictest of them allows. The first sponsor
// whose meet fails refuses the request; the refusal is recorded here, once for the request and choice the
// ceiling memo answers for. Two sponsors narrowing the same knob warn once.
func (s *Server) sponsorCapCeiling(ctx context.Context, c governanceCeiling) (governanceCeiling, error) {
	sponsors, capped, err := s.cappedSponsors(ctx)
	if err != nil || !capped {
		return c, err
	}
	out := c
	for _, p := range sponsors {
		if out, err = s.meetSponsorCeiling(ctx, p, out); err != nil {
			s.recordSponsorCapRefusal(ctx, err)
			return c, err
		}
	}
	out.Warnings = withoutRepeatedCapWarnings(out.Warnings)
	return out, nil
}

// withoutRepeatedCapWarnings is w with each sponsor cap warning (the text meetSponsorCeiling adds for a knob it
// narrowed) kept only where it is first seen. Every other warning stays as it was, a repeated one included. w
// itself is returned when nothing repeats.
func withoutRepeatedCapWarnings(w []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(w))
	for _, x := range w {
		if strings.HasPrefix(x, "the sponsor cap narrowed ") {
			if seen[x] {
				continue
			}
			seen[x] = true
		}
		out = append(out, x)
	}
	if len(out) == len(w) {
		return w
	}
	return out
}

// meetSponsorCeiling is c narrowed to what sponsor's own request would get, or narrower: push_rules.hold_unattended
// is "refuse" unless the sponsor's ceiling holds (composer.OverlayOf). An ungoverned sponsor (an admin while admin
// runs are not governed) bounds nothing, so c stands.
func (s *Server) meetSponsorCeiling(ctx context.Context, sponsor string, c governanceCeiling) (governanceCeiling, error) {
	id, err := s.resolveSponsorIdentity(ctx, sponsor)
	if err != nil {
		return c, err
	}
	sc, err := s.sponsorChainCeiling(ctx, id, contextChoiceFrom(ctx))
	if err != nil {
		return c, err
	}
	// A run is capped at the earlier end of the two contexts' elevations, whatever the policies say: the
	// sponsor's temporary membership ends what the service may do on its behalf.
	c.ContextExpiresAt = earlierExpiry(c.ContextExpiresAt, sc.ContextExpiresAt)
	if sc.Operator || c.Operator {
		return c, nil
	}
	service := composer.Authority{Ceiling: c.Spec, Limits: c.Limits}
	res, _, err := composer.ApplyOverlay(service, composer.OverlayOf(composer.Authority{Ceiling: sc.Spec, Limits: sc.Limits}))
	if err == nil {
		if msg := governanceLimitsRefusal(res.Limits); msg != "" {
			err = &composer.OverlayError{Reason: composer.ReasonOverlayUnsatisfiable, Field: "limits", Detail: msg}
		}
	}
	if err != nil {
		field := "limits"
		var oe *composer.OverlayError
		if errors.As(err, &oe) {
			field = oe.Field
		}
		return c, &errServiceSponsorCapConflict{sponsor: sponsor, field: field}
	}
	// The meet passes the overlay's grants through, so the result's are the ones both sides hold.
	res.Ceiling.EligibleGrants = grantsBothHold(c.Spec.EligibleGrants, sc.Spec.EligibleGrants)
	// The meet's result stands whether or not a knob below names it: a limit only the sponsor tightens (an exec
	// denial, a numeric maximum) is in res.Limits and must reach the request's checks.
	changes := boundaryChanges(c.Spec, res.Ceiling, c.Limits, res.Limits)
	// Going from unset to refuse narrows what a stored policy may choose, so it still puts a unit-less service in
	// the Default unit below. Its warning and provenance are left out only because neither side named a push rule.
	reported := slices.DeleteFunc(slices.Clone(changes), func(ch boundaryChange) bool {
		return ch.Knob == "push_rules" && refuseOnlyPush(c.Spec.PushRules) && refuseOnlyPush(res.Ceiling.PushRules)
	})
	knobs := make(map[string]policyref.Provenance, len(c.restrictionKnobs)+len(reported))
	for k, v := range c.restrictionKnobs {
		knobs[k] = v
	}
	c.Warnings = slices.Clone(c.Warnings)
	named := map[string]bool{}
	for _, ch := range reported {
		named[ch.Knob] = true
		c.Warnings = append(c.Warnings, "the sponsor cap narrowed "+ch.Knob)
		if !strings.HasPrefix(ch.Knob, "limits.") {
			knobs[ch.Knob] = policyref.Provenance{Layer: policyref.LayerSponsorCap}
		}
	}
	for _, knob := range limitsChanged(c.Limits, res.Limits) {
		if !named[knob] {
			c.Warnings = append(c.Warnings, "the sponsor cap narrowed "+knob)
		}
	}
	c.Spec, c.Limits, c.restrictionKnobs = res.Ceiling, res.Limits, knobs
	if c.Unit == nil && (len(changes) > 0 || len(limitsChanged(service.Limits, res.Limits)) > 0) {
		// A service with no unit of its own has no governed context, and every consumer of a limit reads it only
		// from one. The sponsor's bound puts it in the Default unit, as a restriction does (withRestrictions); the
		// sponsor's own unit is not attributed to it.
		def, err := s.resolveUnitByID(ctx, store.DefaultUnitID)
		if err != nil {
			slog.ErrorContext(ctx, "api: read the Default unit for a capped service", slog.Any("err", err))
			return c, &errServiceSponsorUnresolved{sponsor: sponsor, cause: sponsorCauseUnreadable}
		}
		c.Unit = def
	}
	return c, nil
}

// limitsChanged names, as "limits.<json name>", every field of the governance limits that differs between a and b.
func limitsChanged(a, b types.GovernanceLimits) []string {
	var out []string
	av, bv, t := reflect.ValueOf(a), reflect.ValueOf(b), reflect.TypeOf(a)
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name == "" || name == "-" {
			name = t.Field(i).Name
		}
		if !reflect.DeepEqual(av.Field(i).Interface(), bv.Field(i).Interface()) {
			out = append(out, "limits."+name)
		}
	}
	return out
}

// earlierExpiry is the earlier of two membership ends, where nil is no end.
func earlierExpiry(a, b *time.Time) *time.Time {
	switch {
	case a == nil:
		return b
	case b == nil, a.Before(*b):
		return a
	}
	return b
}

// grantsBothHold is the grants of a and b that the other side's grants dominate: what each side holds that the
// other holds at least as wide, each once.
func grantsBothHold(a, b []types.GrantSpec) []types.GrantSpec {
	var out []types.GrantSpec
	for _, pair := range [][2][]types.GrantSpec{{a, b}, {b, a}} {
		for _, g := range pair[0] {
			if governanceGrantWithinCeiling(g, pair[1]) != nil {
				continue
			}
			if !slices.ContainsFunc(out, func(x types.GrantSpec) bool { return x.Kind == g.Kind && bytes.Equal(x.Scope, g.Scope) }) {
				out = append(out, g)
			}
		}
	}
	return out
}

// sponsorDecide is the capability half of the cap: after the service's own batch allows a value, every
// sponsor's must too; the first that does not, or errs, answers. The batch reads the service's row and its
// sponsors once, on the first decide, and keeps the sponsors as values or the error; each decide builds a
// sponsor's context from its own ctx, so an earlier ctx that has ended cannot fail a later decide. A one-shot
// batch resolves again on each check.
func (b *capBatch) sponsorDecide(ctx context.Context, kind string, dir capDirection, value string) (bool, error) {
	if !b.sponsorRead {
		b.sponsorRead = true
		b.sponsorErr = b.readSponsors(ctx)
	}
	if b.sponsorErr != nil {
		return false, b.sponsorErr
	}
	for i := range b.sponsors {
		ok, err := b.sponsorDecideOne(ctx, i, kind, dir, value)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// sponsorDecideOne is the i-th sponsor's batch's answer, in that sponsor's context.
func (b *capBatch) sponsorDecideOne(ctx context.Context, i int, kind string, dir capDirection, value string) (bool, error) {
	sctx, stop := sponsorContext(ctx, b.sponsorIDs[i], contextChoiceFrom(ctx))
	defer stop()
	return b.sponsors[i].decide(sctx, kind, dir, value)
}

// readSponsors is sponsorDecide's first-use read. It builds each sponsor's batch from that sponsor's context,
// never the service's ctx: newCapBatch snapshots whether the caller is ungoverned, and an admin sponsor's batch
// would otherwise read the service's answer. The first sponsor who cannot be read is recorded and kept.
func (b *capBatch) readSponsors(ctx context.Context) error {
	sponsors, capped, err := b.s.cappedSponsors(ctx)
	if err != nil || !capped {
		return err
	}
	for _, p := range sponsors {
		id, err := b.s.resolveSponsorIdentity(ctx, p)
		if err != nil {
			b.s.recordSponsorCapRefusal(ctx, err)
			return err
		}
		sctx, stop := sponsorContext(ctx, id, contextChoiceFrom(ctx))
		b.sponsorIDs, b.sponsors = append(b.sponsorIDs, id), append(b.sponsors, b.s.newCapBatch(sctx))
		stop()
	}
	return nil
}

// runContextChoice is the context choice that names the unit run was started in, none when it has none.
func runContextChoice(run types.AgentRun) contextChoice {
	if run.UnitID == nil {
		return contextChoice{}
	}
	return contextChoice{RunIn: *run.UnitID}
}

// sponsorCapRevive adds every current sponsor's current denies to a capped service identity's revive's owner
// ceiling: the run's captured profile as it stands now carries no sponsor, so the cap would otherwise not reach
// a revive. Any sponsor who cannot be read refuses the revive. It returns c unchanged for a run that is not a
// capped service's and a retired identity (the revive refuses it later), and an ungoverned sponsor adds nothing.
// It folds denies only, as the owner's own profile is folded at a revive: an allow list a sponsor's profile has
// is not re-checked here.
func (s *Server) sponsorCapRevive(ctx context.Context, run types.AgentRun, c ownerCeiling) (ownerCeiling, *reviveError) {
	name, ok := strings.CutPrefix(run.CreatedBy, types.ServicePrincipalPrefix)
	if !ok {
		return c, nil
	}
	if _, has := s.cfg.Store.(store.ServiceIdentityStore); !has {
		return c, nil
	}
	si, err := s.serviceRecord(ctx, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return c, nil
	case err != nil:
		return ownerCeiling{}, reviveRefused(http.StatusServiceUnavailable, reasonOwnerUnitUnreadable, loggedMsg(ctx, "read the service identity", err))
	case si.RetiredAt != nil || !si.SponsorCap:
		return c, nil
	}
	refuse := func(err error) (ownerCeiling, *reviveError) {
		s.recordSponsorCapRefusal(ctx, err)
		return ownerCeiling{}, reviveRefused(http.StatusForbidden, string(authz.ReasonServiceSponsorUnresolved), err.Error())
	}
	out := c
	for _, p := range si.Sponsors() {
		id, err := s.resolveSponsorIdentity(ctx, p)
		if err != nil {
			return refuse(err)
		}
		sc, err := s.sponsorChainCeiling(ctx, id, runContextChoice(run))
		if err != nil {
			return refuse(err)
		}
		if !sc.Operator {
			out = out.withSponsorDenies(sc)
		}
	}
	return out, nil
}

// withSponsorDenies folds a sponsor's ceiling's denies into c with the unions withRevivedRestrictions takes. It
// leaves restrictionIDs and profile as they are, and an empty allowed_macos_bases (which allows every base) out.
func (c ownerCeiling) withSponsorDenies(sc governanceCeiling) ownerCeiling {
	c.deny = append(slices.Clone(c.deny), sc.Spec.DeniedDomains...)
	c.denyPlacements = append(slices.Clone(c.denyPlacements), sc.Limits.DenyPlacements...)
	c.denyComponents = unionDenyIDs(c.denyComponents, sc.Limits.DenyComponents)
	c.denyModelProviders = unionDenyIDs(c.denyModelProviders, sc.Limits.DenyModelProviders)
	if len(sc.Limits.AllowedMacOSBases) > 0 {
		c.allowedMacOSBases = append(slices.Clone(c.allowedMacOSBases), sc.Limits.AllowedMacOSBases)
	}
	for _, n := range sc.Limits.RequiredImageSigners {
		if !slices.Contains(c.requiredImageSigners, n) {
			c.requiredImageSigners = append(slices.Clone(c.requiredImageSigners), n)
		}
	}
	// The sponsor's recording_output floor binds as at create (composer.OverlayOf): the stricter of the two.
	c.recordingOutput = c.recordingOutput.AtLeast(sc.Spec.RecordingOutput)
	return c
}

// sponsorCapAdmits is nil when person's access can be read as a request naming no unit would read it, and
// otherwise the *errServiceSponsorUnresolved that says why: whether they may sponsor a capped service identity.
// It records nothing; the caller does.
func (s *Server) sponsorCapAdmits(ctx context.Context, person string) error {
	id, err := s.resolveSponsorIdentity(ctx, person)
	if err != nil {
		return err
	}
	_, err = s.sponsorChainCeiling(ctx, id, contextChoice{})
	return err
}

// sponsorEgressHostAllowed is whether a capped service's sponsor is granted host for run, asked as the sponsor's
// batch decides it (an approval rule's own batch carries no service marker, so the decide hook never fires
// there). Any sponsor that cannot be read answers false, so the rule does not decide and the hold stays for a
// person.
func (s *Server) sponsorEgressHostAllowed(ctx context.Context, sponsor string, run types.AgentRun, host string) (bool, error) {
	id, err := s.resolveSponsorIdentity(ctx, sponsor)
	if err != nil {
		return false, nil // every cause: the rule does not decide (an unreadable one is logged by the resolve)
	}
	sctx, stop := sponsorContext(ctx, id, runContextChoice(run))
	defer stop()
	return s.newCapBatch(sctx).allowed(sctx, capEgressHost, host)
}

// refuseOnlyPush reports whether p sets no push rule but an unattended hold's refusal and the default hold: it
// pushes as no rules do.
func refuseOnlyPush(p *types.PushRulesSpec) bool {
	return p == nil || (!p.IsSet() && (p.HoldSeconds == 0 || p.HoldSeconds == composer.DefaultPushHoldSec) &&
		p.HoldUnattended != types.HoldUnattendedHold)
}
