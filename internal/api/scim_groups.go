// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/scim"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The SCIM Groups routes: how an identity provider tells Wardyn a person left a group. A group created
// and a member added are stored and grant nothing; no authorisation decision reads them. A member
// removed is a mover: the person's sessions are cut and their API tokens whose group snapshot holds the
// group are revoked, recorded as a group_remove job in deprovision_jobs that the request answers 5xx
// until it is done.

func (s *Server) mountSCIMGroupRoutes(r chi.Router) {
	r.Get("/Groups", s.handleSCIMListGroups)
	r.Get("/Groups/{id}", s.handleSCIMGetGroup)
	r.Post("/Groups", s.handleSCIMCreateGroup)
	r.Patch("/Groups/{id}", s.handleSCIMPatchGroup)
	r.Delete("/Groups/{id}", s.handleSCIMDeleteGroup)
}

// scimGroupLoad loads the group a {id} path names.
func (s *Server) scimGroupLoad(w http.ResponseWriter, r *http.Request) (scimStore, store.ScimGroup, bool) {
	st, ok := s.scimStore(w)
	if !ok {
		return nil, store.ScimGroup{}, false
	}
	notFound := scim.NewError(http.StatusNotFound, "", "no such group")
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeSCIMError(w, notFound)
		return nil, store.ScimGroup{}, false
	}
	g, err := st.GetScimGroup(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeSCIMError(w, notFound)
		return nil, store.ScimGroup{}, false
	}
	if err != nil {
		s.scimServerError(w, r, "read the group", err)
		return nil, store.ScimGroup{}, false
	}
	return st, g, true
}

// scimGroupResource renders a group as a SCIM Group, with the recorded members that are users of this endpoint's
// issuer and tenant: a member another issuer or tenant provisioned is left out of the answer, as ownMembers leaves it.
func (s *Server) scimGroupResource(ctx context.Context, st scimStore, g store.ScimGroup) (scim.Group, error) {
	ids, err := st.ScimGroupMembers(ctx, g.ID)
	if err != nil {
		return scim.Group{}, err
	}
	if ids, err = s.ownMembers(ctx, st, ids); err != nil {
		return scim.Group{}, err
	}
	return groupResource(g, ids), nil
}

// groupResource renders a group with the given member identity ids as a SCIM Group.
func groupResource(g store.ScimGroup, ids []uuid.UUID) scim.Group {
	members := make([]scim.Member, 0, len(ids))
	for _, id := range ids {
		members = append(members, scim.Member{Value: id.String()})
	}
	return scim.Group{
		Schemas: []string{scim.SchemaGroup}, ID: g.ID.String(), ExternalID: g.ExternalID, DisplayName: g.DisplayName,
		Members: members, Meta: &scim.Meta{ResourceType: "Group", Created: g.CreatedAt.UTC().Format(time.RFC3339)},
	}
}

func (s *Server) handleSCIMListGroups(w http.ResponseWriter, r *http.Request) {
	st, ok := s.scimStore(w)
	if !ok {
		return
	}
	raw := r.URL.Query().Get("filter")
	if strings.TrimSpace(raw) == "" {
		writeSCIMError(w, scim.NewError(http.StatusBadRequest, scim.TypeInvalidFilter,
			`a filter is required: displayName or externalId eq "value"`))
		return
	}
	f, perr := scim.ParseFilter(raw, store.SearchDisplayName, store.SearchExternalID)
	if perr != nil {
		writeSCIMError(w, perr)
		return
	}
	// One row past the cap is read, so an overflow is told from a list that is exactly full: the response never
	// claims the cap's worth of groups is the whole set a name selects.
	rows, err := st.SearchScimGroups(r.Context(), f.Attr, f.Value, scimListLimit+1)
	if err != nil {
		s.scimServerError(w, r, "search groups", err)
		return
	}
	if len(rows) > scimListLimit {
		writeSCIMError(w, scim.NewError(http.StatusBadRequest, scim.TypeTooMany,
			"the filter selects more than "+strconv.Itoa(scimListLimit)+" groups; narrow it, for example by externalId"))
		return
	}
	groups := make([]scim.Group, 0, len(rows))
	for _, row := range rows {
		g, err := s.scimGroupResource(r.Context(), st, row)
		if err != nil {
			s.scimServerError(w, r, "read the group", err)
			return
		}
		groups = append(groups, g)
	}
	writeSCIM(w, http.StatusOK, scim.NewListResponse(groups))
}

func (s *Server) handleSCIMGetGroup(w http.ResponseWriter, r *http.Request) {
	st, g, ok := s.scimGroupLoad(w, r)
	if !ok {
		return
	}
	s.writeSCIMGroup(w, r, st, g, http.StatusOK)
}

func (s *Server) writeSCIMGroup(w http.ResponseWriter, r *http.Request, st scimStore, g store.ScimGroup, status int) {
	res, err := s.scimGroupResource(r.Context(), st, g)
	if err != nil {
		s.scimServerError(w, r, "read the group", err)
		return
	}
	writeSCIM(w, status, res)
}

// answerSCIMGroupChange answers a group change that has committed: the group as stored, or, when its members
// cannot be read back, 204 No Content, which SCIM allows for a PATCH. A 5xx would tell the identity provider the
// change failed and send it to retry one that happened.
func (s *Server) answerSCIMGroupChange(w http.ResponseWriter, r *http.Request, st scimStore, g store.ScimGroup) {
	res, err := s.scimGroupResource(r.Context(), st, g)
	if err != nil {
		slog.WarnContext(r.Context(), "api: scim: a group change committed but its members could not be read back; answering 204", slog.String("group", g.ID.String()), slog.Any("err", err))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeSCIM(w, http.StatusOK, res)
}

// memberIdentities are the identity ids a members value names. A SCIM member's value is the id Wardyn
// returned for the user; a value that is not one names nobody Wardyn knows.
func memberIdentities(ms []scim.Member) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(ms))
	for _, m := range ms {
		if id, err := uuid.Parse(strings.TrimSpace(m.Value)); err == nil && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// ownIdentity reads an identity and says whether it is a user of this SCIM endpoint's issuer and tenant. An
// absent one and one of another issuer or tenant are both "not mine", with no error.
func (s *Server) ownIdentity(ctx context.Context, st scimStore, id uuid.UUID) (store.PrincipalIdentity, bool, error) {
	ident, err := st.GetIdentity(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return ident, false, nil
	}
	if err != nil {
		return ident, false, err
	}
	return ident, s.scimOwns(ident), nil
}

// ownMembers keeps the identity ids that name a user of this SCIM endpoint's issuer and tenant. An id
// of another issuer or tenant is treated as an id nobody holds: dropped, with no error.
func (s *Server) ownMembers(ctx context.Context, st scimStore, ids []uuid.UUID) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		_, mine, err := s.ownIdentity(ctx, st, id)
		if err != nil {
			return nil, err
		}
		if mine {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *Server) handleSCIMCreateGroup(w http.ResponseWriter, r *http.Request) {
	st, ok := s.scimStore(w)
	if !ok {
		return
	}
	body, ok := readSCIMBody(w, r)
	if !ok {
		return
	}
	in, perr := scim.ParseGroup(body)
	if perr != nil {
		writeSCIMError(w, perr)
		return
	}
	ctx := r.Context()
	now := s.cfg.Now().UTC()
	// The members are read before anything is written, and the group and its members commit together: a
	// failure at either step leaves no group, so the identity provider's retry with the same externalId is
	// not a conflict. A 409 is only a group that really exists.
	own, err := s.ownMembers(ctx, st, memberIdentities(in.Members))
	if err != nil {
		s.scimServerError(w, r, "create the group", err)
		return
	}
	g, members, err := st.CreateScimGroupWithMembers(ctx, in.ExternalID, in.DisplayName, own, now)
	if errors.Is(err, store.ErrScimGroupExists) {
		writeSCIMError(w, scim.NewError(http.StatusConflict, "uniqueness", "a group with this externalId already exists"))
		return
	}
	if err != nil {
		s.scimServerError(w, r, "create the group", err)
		return
	}
	// The answer is what the create's own transaction recorded: a read of the members after the commit could
	// fail, and the identity provider's retry would then meet a 409 for a group that exists.
	writeSCIM(w, http.StatusCreated, groupResource(g, members))
}

func (s *Server) handleSCIMPatchGroup(w http.ResponseWriter, r *http.Request) {
	st, g, ok := s.scimGroupLoad(w, r)
	if !ok {
		return
	}
	body, ok := readSCIMBody(w, r)
	if !ok {
		return
	}
	ops, perr := scim.ParsePatch(body)
	if perr != nil {
		writeSCIMError(w, perr.Error)
		return
	}
	ctx := r.Context()
	slot := scimSlot(ctx)
	// The whole request is read before any of it is applied, except that removals are never held back
	// by a refusal: a refused externalId change answers 400 after the members have been removed, and
	// adds no one and renames nothing.
	externalIDRefused := false
	displayName := ""
	for _, op := range ops {
		if v, _ := op.Value.(string); op.Kind != scim.OpRemove {
			switch op.Attr {
			case scim.AttrDisplayName:
				displayName = v
			case scim.AttrExternalID:
				externalIDRefused = externalIDRefused || !strings.EqualFold(strings.TrimSpace(v), strings.TrimSpace(g.ExternalID))
			}
		}
	}
	var errs []error
	gone := false
memberOps:
	for _, op := range ops {
		if op.Attr != scim.AttrMembers {
			continue
		}
		members, _ := op.Value.([]scim.Member)
		switch op.Kind {
		case scim.OpAdd:
			if externalIDRefused {
				continue // the request is refused: it adds no one, and renames nothing below
			}
			own, err := s.ownMembers(ctx, st, memberIdentities(members))
			if err == nil {
				err = st.AddScimGroupMembers(ctx, g.ID, own, s.cfg.Now().UTC())
			}
			if errors.Is(err, store.ErrNotFound) {
				// A deletion committed after the group was read: nobody is added, the rest is the deletion's,
				// and the request is refused below, after any earlier failure.
				gone = true
				break memberOps
			}
			if err != nil {
				errs = append(errs, err)
			}
		case scim.OpRemove:
			ids := memberIdentities(members)
			if members == nil {
				var err error
				if ids, err = st.GroupRemovalIdentities(ctx, g.ID); err != nil {
					errs = append(errs, err)
				}
			}
			errs = append(errs, s.removeGroupMembers(ctx, st, g, ids, slot, false, false))
		}
	}
	if err := errors.Join(errs...); err != nil {
		s.scimServerError(w, r, "update the group", err)
		return
	}
	// An earlier operation that failed answers 5xx first: a removal's ledger stays pending, and the 404 would tell the
	// identity provider the request was settled.
	if gone {
		writeSCIMError(w, scim.NewError(http.StatusNotFound, "", "no such group"))
		return
	}
	if externalIDRefused {
		writeSCIMError(w, scim.NewError(http.StatusBadRequest, scim.TypeInvalidValue, "externalId cannot change on a group"))
		return
	}
	if displayName != "" {
		if err := st.RenameScimGroup(ctx, g.ID, displayName); err != nil {
			s.scimServerError(w, r, "rename the group", err)
			return
		}
		g.DisplayName = displayName
	}
	s.answerSCIMGroupChange(w, r, st, g)
}

// scimGroupDeletePasses bounds a group DELETE's cut-then-delete passes: each pass cuts the members a pass before it
// could not see (added meanwhile), and the delete commits only on a pass that leaves none.
const scimGroupDeletePasses = 3

func (s *Server) handleSCIMDeleteGroup(w http.ResponseWriter, r *http.Request) {
	st, g, ok := s.scimGroupLoad(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	slot := scimSlot(ctx)
	// Every membership the delete removes is cut first, another issuer's or tenant's person included, and the group
	// row goes only on a pass that leaves nothing owed (store.DeleteScimGroup refuses otherwise): nobody keeps access
	// through the group once the delete commits. A member added after a pass's listing makes the delete refuse, and
	// the next pass cuts them. Only the group's own delete may find it already gone; a not-found from a removal is a
	// step that failed, and the 5xx lets the identity provider retry it.
	var err error
	for range scimGroupDeletePasses {
		var ids []uuid.UUID
		if ids, err = st.GroupRemovalIdentities(ctx, g.ID); err == nil {
			err = s.removeGroupMembers(ctx, st, g, ids, slot, false, true)
		}
		if err != nil {
			break
		}
		if err = st.DeleteScimGroup(ctx, g.ID); errors.Is(err, store.ErrNotFound) {
			err = nil
		}
		if !errors.Is(err, store.ErrGroupRemovalOwed) {
			break
		}
	}
	if errors.Is(err, store.ErrGroupRemovalOwed) {
		err = fmt.Errorf("%w: %w", errDeprovisionIncomplete, err)
	}
	if err != nil {
		s.scimServerError(w, r, "delete the group", err)
		return
	}
	// The cuts are recorded. A removal whose audit row is still owed is finished here before the 204; one that
	// fails stays pending, and the 5xx says so. The sweeper finishes it later, another issuer's or tenant's member's
	// included, since the group is gone (PendingGroupRemovals).
	ids, err := st.GroupRemovalIdentities(ctx, g.ID)
	if err == nil {
		err = s.removeGroupMembers(ctx, st, g, ids, slot, true, true)
	}
	if err != nil {
		s.scimServerError(w, r, "delete the group", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// groupRemovalIdentity is the identity removeGroupMember acts on, and false for nobody it removes: an absent
// identity (ownIdentity answers the zero identity with no error), or one of another issuer or tenant unless anyIssuer.
func (s *Server) groupRemovalIdentity(ctx context.Context, st scimStore, identityID uuid.UUID, anyIssuer bool) (store.PrincipalIdentity, bool, error) {
	ident, mine, err := s.ownIdentity(ctx, st, identityID)
	if err != nil {
		return ident, false, err
	}
	return ident, mine || (anyIssuer && ident.ID == identityID), nil
}

// removeGroupMembers removes each identity from the group as a mover (resume as removeGroupMember takes
// it). Every one is attempted whether or not another failed; the joined error wraps errDeprovisionIncomplete.
// anyIssuer is removeGroupMember's.
func (s *Server) removeGroupMembers(ctx context.Context, st scimStore, g store.ScimGroup, ids []uuid.UUID, slot string, resume, anyIssuer bool) error {
	var errs []error
	for _, id := range ids {
		if err := s.removeGroupMember(ctx, st, g, id, slot, resume, anyIssuer); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	slog.WarnContext(ctx, "api: a group removal step failed and stays pending", slog.String("group", g.ID.String()), slog.Any("err", errors.Join(errs...)))
	return fmt.Errorf("%w: %w", errDeprovisionIncomplete, errors.Join(errs...))
}

// A group removal is three steps, each idempotent and recorded in deprovision_jobs: the person's browser sessions
// cut, their own API tokens that the group's removal can affect revoked, and the scim.group.member_remove row written
// once both are done.
//
// The sessions are cut without touching the person's other credentials (oidc.CutSessions), so a token whose group
// snapshot does not hold the group keeps working. A token is revoked when its snapshot holds the group's external id
// (lower-cased and trimmed, never the display name) or when it cannot say, because the snapshot was truncated or
// never recorded. Only the removed person's tokens are looked at: for a bound person, a token whose principal is one
// of their forms, never another principal's under a shared email, and no session is cut under an email another
// principal holds (leaverForms.shared).
func (s *Server) removeGroupMember(ctx context.Context, st scimStore, g store.ScimGroup, identityID uuid.UUID, slot string, resume, anyIssuer bool) error {
	ctx = withActor(ctx, types.ActorSystem, scimActor)
	// An absent identity is nobody to remove. One of another issuer or tenant is removed only by a group delete
	// (anyIssuer): the delete is the one step that drops their membership, and their own endpoint never sees it go.
	// For every other caller nothing is started, resumed, cut, revoked or audited for them, a pending ledger row
	// they already hold is left as it is, and the sweeper does not select it while the group exists
	// (PendingGroupRemovals lists only this endpoint's own people then).
	ident, ok, err := s.groupRemovalIdentity(ctx, st, identityID, anyIssuer)
	if err != nil || !ok {
		return err
	}
	if resume {
		// The sweeper's recovery of a removal it selected earlier: it only goes on with a pending ledger, and drops
		// the candidate when the person has been added back since.
		if ok, err := st.ResumeGroupRemoval(ctx, g.ID, identityID); err != nil || !ok {
			return err
		}
	} else if err := st.StartGroupRemoval(ctx, g.ID, identityID); err != nil {
		return err
	}
	all, err := st.ListDeprovisionJobs(ctx, identityID, store.JobKindGroupRemove)
	if err != nil {
		return err
	}
	jobs := slices.DeleteFunc(all, func(j store.DeprovisionJob) bool { return j.Target != g.ID.String() })
	pending := func(step string) bool {
		j, ok := jobByKey(jobs, step, g.ID.String())
		return ok && !j.Done
	}
	// A completion names the row this removal read (store.JobKey.ID). The person added back and removed again
	// opens a newer removal that replaces the rows, and this one's completion then lands on nothing
	// (store.ErrSuperseded) rather than marking the newer removal's step done before its sweep has run.
	finish := func(step string, runErr error, detail map[string]int) error {
		j, _ := jobByKey(jobs, step, g.ID.String())
		key := store.JobKey{Step: step, Target: g.ID.String(), ID: j.ID}
		if runErr != nil {
			return errors.Join(runErr, st.FailDeprovisionJob(ctx, identityID, store.JobKindGroupRemove, key, runErr))
		}
		return st.FinishDeprovisionJob(ctx, identityID, store.JobKindGroupRemove, key, detail)
	}
	// The owed rows are durable on the ledger, so a drain that cannot finish never holds the removal.
	if err := s.drainRefusalAudits(ctx, s.scimOrigin(), st, ident, store.JobKindGroupRemove, jobs); err != nil {
		slog.WarnContext(ctx, "api: an owed refusal row was not written and stays owed", slog.String("identity", identityID.String()), slog.Any("err", err))
	}
	forms, err := s.leaverForms(ctx, st, ident)
	if forms.refusal != "" {
		// Nothing is cut or revoked while the person's forms do not resolve. The removal stays pending with the
		// reason on its first unfinished step, for the provider's retry or the sweeper.
		i := slices.IndexFunc(store.GroupRemovalSteps, pending)
		if i < 0 {
			return nil
		}
		j, _ := jobByKey(jobs, store.GroupRemovalSteps[i], g.ID.String())
		owed, refused := s.refuseDeprovision(ctx, s.scimOrigin(), ident, store.JobKindGroupRemove, forms.refusal, err, j.LastError == forms.refusal)
		marker := errors.New(forms.refusal)
		if owed != "" {
			if oweErr := oweRefusalAudit(ctx, st, identityID, store.JobKindGroupRemove, store.JobKey{Step: owed, Target: g.ID.String()}); oweErr != nil {
				// The step's last error is what makes a retry treat the refusal as recorded; with nothing owing the
				// row it must not say so, or the row is lost.
				refused, marker = errors.Join(refused, oweErr), fmt.Errorf("%s (audit row not yet owed)", forms.refusal)
			}
		}
		return errors.Join(refused, finish(store.GroupRemovalSteps[i], marker, nil))
	}
	if err != nil {
		return err
	}

	var errs []error
	if pending(store.GroupStepSessions) {
		var cutErr error
		cuts := forms.cutTargets()
		for _, t := range cuts {
			cutErr = errors.Join(cutErr, oidc.CutSessions(ctx, s.cfg.SessionRevocations, t))
		}
		errs = append(errs, finish(store.GroupStepSessions, cutErr, map[string]int{"sessions_cut": len(cuts)}))
	}
	// A newer removal replaced this one's rows: it cuts, revokes and writes its own row, so this one stops.
	if superseded(ctx, errors.Join(errs...), identityID, slog.String("group", g.ID.String())) {
		return nil
	}
	if pending(store.GroupStepTokens) {
		revoked, revokeErr := 0, error(nil)
		match := groupSnapshotMatch(g.ExternalID)
		if ident.Principal != "" {
			snapshot := match
			match = func(t types.APIToken) bool { return forms.owns(t) && snapshot(t) }
		}
		for _, t := range forms.targets {
			n, err := s.revokeAPITokensMatching(ctx, t, match)
			revoked += n
			revokeErr = errors.Join(revokeErr, err)
		}
		errs = append(errs, finish(store.GroupStepTokens, revokeErr, map[string]int{"tokens_revoked": revoked}))
	}
	if err := errors.Join(errs...); err != nil || !pending(store.GroupStepAudit) {
		return unlessSuperseded(ctx, err, identityID, slog.String("group", g.ID.String()))
	}
	latest, err := st.ListDeprovisionJobs(ctx, identityID, store.JobKindGroupRemove)
	if err != nil {
		return err
	}
	// The row counts this removal's own steps only: rows a newer removal put in their place are its to count.
	was, _ := jobByKey(jobs, store.GroupStepAudit, g.ID.String())
	if cur, _ := jobByKey(latest, store.GroupStepAudit, g.ID.String()); cur.ID != was.ID {
		return nil
	}
	counts := map[string]int{}
	for _, j := range latest {
		if j.Target == g.ID.String() {
			for k, v := range j.Detail {
				counts[k] += v
			}
		}
	}
	ev := s.auditEvent(nil, types.ActorSystem, scimActor, "scim.group.member_remove", identityID.String(), "success", mustJSON(map[string]any{
		"slot": slot, "group": g.ID.String(), "group_external_id": g.ExternalID,
		"sessions_cut": counts["sessions_cut"], "tokens_revoked": counts["tokens_revoked"],
	}))
	return unlessSuperseded(ctx, finish(store.GroupStepAudit, s.recordAuditStrict(ctx, ev), nil), identityID, slog.String("group", g.ID.String()))
}

// superseded says whether err holds store.ErrSuperseded: a newer removal or suspension replaced the one this
// work was bound to and does the work itself, so this one stops and answers nil. err can join a real failure
// with that refusal, and the nil answer drops it, so err is logged with the identity and attrs.
func superseded(ctx context.Context, err error, identity uuid.UUID, attrs ...slog.Attr) bool {
	if !errors.Is(err, store.ErrSuperseded) {
		return false
	}
	attrs = append(attrs, slog.String("identity", identity.String()), slog.Any("err", err))
	slog.LogAttrs(ctx, slog.LevelWarn, "api: leaver work stopped for a newer occurrence; its errors are not in the answer", attrs...)
	return true
}

// unlessSuperseded is err, or nil when it is superseded (which logs it).
func unlessSuperseded(ctx context.Context, err error, identity uuid.UUID, attrs ...slog.Attr) error {
	if superseded(ctx, err, identity, attrs...) {
		return nil
	}
	return err
}

// groupSnapshotMatch selects the tokens a removal from the group with this external id affects: those
// whose login-time group snapshot holds it, and those whose snapshot cannot prove it absent (truncated,
// or never recorded; apiTokenSnapshotAnswerable). With no external id (a group deleted before the sweeper
// finished its removal) no snapshot can prove the group absent, so every token matches.
func groupSnapshotMatch(externalID string) func(types.APIToken) bool {
	want := strings.ToLower(strings.TrimSpace(externalID))
	return func(t types.APIToken) bool {
		return want == "" || !apiTokenSnapshotAnswerable(t) ||
			slices.ContainsFunc(t.Groups, func(g string) bool { return strings.ToLower(strings.TrimSpace(g)) == want })
	}
}
