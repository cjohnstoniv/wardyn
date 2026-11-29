// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// scimStatusListCap caps each list GET /scim/status returns: the card is a glance, and a
	// backlog past this is read in Audit.
	scimStatusListCap = 200
	// scimStatusAuditScan is how many of the newest audit rows are read for the token slot and for the
	// purges that listed drives.
	scimStatusAuditScan = 200
)

// scimStatus is GET /scim/status: the state of leaver deprovisioning for the console's SCIM card.
// Names, steps and errors only; never a token, a digest, or a record's content.
type scimStatus struct {
	// Configured is whether wardynd mounts the SCIM routes. When false every other field is empty.
	Configured bool `json:"configured"`
	// LastTokenSlot is the bearer slot of the newest SCIM user write or group member removal that names one
	// ("primary" or "next") in the last 365 days, or "" before the first one. It is the latest update only: another
	// provisioning job may use the other slot.
	LastTokenSlot string `json:"last_token_slot"`
	// PurgeAfterSeconds is WARDYN_SCIM_PURGE_AFTER; zero means only a DELETE purges.
	PurgeAfterSeconds int64 `json:"purge_after_seconds"`
	// KeepWorkspaces is WARDYN_SCIM_LEAVER_WORKSPACES set to keep.
	KeepWorkspaces bool                    `json:"keep_workspaces"`
	Deactivated    []scimStatusDeactivated `json:"deactivated"`
	Pending        []scimStatusPending     `json:"pending"`
	Drives         []scimStatusDrive       `json:"drives"`
}

type scimStatusDeactivated struct {
	Person        string     `json:"person"`
	DeactivatedAt time.Time  `json:"deactivated_at"`
	PurgeAfter    *time.Time `json:"purge_after,omitempty"`
}

type scimStatusPending struct {
	Person    string `json:"person"`
	Step      string `json:"step"`
	LastError string `json:"last_error"`
}

type scimStatusDrive struct {
	Person   string    `json:"person"`
	Drive    string    `json:"drive"`
	PurgedAt time.Time `json:"purged_at"`
}

// mountSCIMStatusRoute mounts the read on securityOps: the security admins who run leavers must see a
// stuck deprovisioning, and the read returns names, steps and errors, never a credential.
func (s *Server) mountSCIMStatusRoute(securityOps chi.Router) {
	securityOps.Get("/scim/status", s.handleSCIMStatus)
}

func (s *Server) handleSCIMStatus(w http.ResponseWriter, r *http.Request) {
	out := scimStatus{Deactivated: []scimStatusDeactivated{}, Pending: []scimStatusPending{}, Drives: []scimStatusDrive{}}
	st, ok := s.cfg.Store.(scimStore)
	if !ok || s.cfg.SCIM == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	ctx := r.Context()
	out.Configured = true
	// The portal's synthetic issuer is never a SCIM issuer: whatever the setting says, this page lists no portal
	// person (they have /admin/portal-lifecycle/status).
	if strings.HasPrefix(s.cfg.SCIM.Issuer, types.PortalPersonPrefix) {
		writeJSON(w, http.StatusOK, out)
		return
	}
	// SweepSCIMPurge purges for any delay above zero, so one under a second reads as one second, never as 0.
	if d := s.cfg.SCIM.PurgeAfter; d > 0 {
		out.PurgeAfterSeconds = max(1, int64(d/time.Second))
	}
	out.KeepWorkspaces = s.cfg.SCIM.KeepWorkspaces

	labels := map[uuid.UUID]string{}
	label := func(id uuid.UUID) (string, error) {
		if l, ok := labels[id]; ok {
			return l, nil
		}
		ident, err := st.GetIdentity(ctx, id)
		if err != nil {
			return "", err
		}
		labels[id] = identityLabel(ident)
		return labels[id], nil
	}

	deactivated, err := st.ListDeactivatedIdentities(ctx, s.cfg.SCIM.Issuer, s.cfg.SCIM.Tenant, scimStatusListCap)
	if err != nil {
		writeServerError(w, r, "list deactivated identities", err)
		return
	}
	for _, ident := range deactivated {
		labels[ident.ID] = identityLabel(ident)
		out.Deactivated = append(out.Deactivated, scimStatusDeactivated{
			Person: labels[ident.ID], DeactivatedAt: ident.DeactivatedAt.UTC(), PurgeAfter: utcPtr(ident.PurgeAfter),
		})
	}

	failures, err := st.ListDeprovisionFailures(ctx, s.cfg.SCIM.Issuer, s.cfg.SCIM.Tenant, scimStatusListCap)
	if err != nil {
		writeServerError(w, r, "list deprovision failures", err)
		return
	}
	// A mover stays active, so their failed group removals are listed apart from the leavers'.
	groupFailures, err := st.GroupRemovalFailures(ctx, s.cfg.SCIM.Issuer, s.cfg.SCIM.Tenant, scimStatusListCap)
	if err != nil {
		writeServerError(w, r, "list group removal failures", err)
		return
	}
	failures = append(failures, groupFailures...)
	for _, f := range failures {
		person, err := label(f.IdentityID)
		if err != nil {
			writeServerError(w, r, "read an unfinished identity", err)
			return
		}
		out.Pending = append(out.Pending, scimStatusPending{Person: person, Step: f.Step, LastError: f.LastError})
	}

	if out.LastTokenSlot, err = s.scimLastTokenSlot(ctx); err != nil {
		writeServerError(w, r, "read the last SCIM token slot", err)
		return
	}
	if out.Drives, err = s.scimDrivesToReclaim(ctx, st, label); err != nil {
		writeServerError(w, r, "read the drives to reclaim", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// identityLabel is how the card names an identity: the SCIM user name, else the login email, else the
// bound principal, else the object id.
func identityLabel(i store.PrincipalIdentity) string {
	for _, v := range []string{i.ScimUserName, i.EmailLower, i.Principal, i.ObjectID} {
		if v != "" {
			return v
		}
	}
	return i.ID.String()
}

// scimAuditRows is the newest audit rows wardynd itself wrote as the SCIM caller that match f.
func (s *Server) scimAuditRows(ctx context.Context, f store.AuditFilter) ([]types.AuditEvent, error) {
	pager, ok := s.cfg.Store.(store.Pager)
	if !ok {
		return nil, nil
	}
	f.Origin, f.ActorType, f.Actor = store.AuditOriginOrganisation, types.ActorSystem, scimActor
	return pager.QueryAuditEventsFilteredPage(ctx, nil, f, store.Page{Limit: scimStatusAuditScan})
}

// scimLastTokenSlot is the bearer slot of the newest audit row that names one: a scim.user.* row or a group
// member removal, both of which record the slot of the request that caused them. One query reads the rows
// whose data names either bearer, newest first by audit sequence, so the scan limit applies only to rows that
// name a bearer and the sweeper's rows (which name the sweeper) can never crowd a real update out of it, and
// two rows with the same timestamp are told apart by the order they were written in.
// It reads the last 30 days first and the last 365 only when they hold no such row: the newest row is in the
// first window whenever it has one, so the answer is the same, and no read covers the whole table. Empty means no
// row of either window names a bearer.
func (s *Server) scimLastTokenSlot(ctx context.Context) (string, error) {
	slots := string(mustJSON([]map[string]string{{"slot": scimSlotPrimary}, {"slot": scimSlotNext}}))
	now := s.cfg.Now()
	for _, since := range []time.Time{now.Add(-scimSlotRecent), now.Add(-scimSlotHistory)} {
		rows, err := s.scimAuditRows(ctx, store.AuditFilter{ActionPrefix: "scim.", DataContainsAny: slots, Since: since})
		if err != nil {
			return "", err
		}
		for _, ev := range rows { // newest first
			if !strings.HasPrefix(ev.Action, "scim.user.") && ev.Action != "scim.group.member_remove" {
				continue
			}
			var d struct {
				Slot string `json:"slot"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && (d.Slot == scimSlotPrimary || d.Slot == scimSlotNext) {
				return d.Slot, nil
			}
		}
	}
	return "", nil
}

// scimSlotRecent is the window scimLastTokenSlot reads first.
const scimSlotRecent = 30 * 24 * time.Hour

// scimSlotHistory bounds scimLastTokenSlot's second read: a bearer last used before it reads as none.
const scimSlotHistory = 365 * 24 * time.Hour

// scimDrivesToReclaim is the drives the purges listed that still need their purged person's storage
// reclaimed, newest purge first. A purge lists a person's drives in its person.deprovision row and leaves
// them in place; a drive leaves the list when it is deleted or when a drive.reclaim succeeded for that
// person after the purge. A drive the person created leaves it when it is deleted, which is the only
// way: DELETE /drives/member/{id}.
func (s *Server) scimDrivesToReclaim(ctx context.Context, st scimStore, label func(uuid.UUID) (string, error)) ([]scimStatusDrive, error) {
	out := []scimStatusDrive{}
	// Another issuer's or tenant's purge is left out before the scan's limit, so it neither shows here nor
	// crowds this tenant's purges out.
	rows, err := s.scimAuditRows(ctx, store.AuditFilter{
		Action: "person.deprovision", DataContains: string(mustJSON(map[string]any{"kind": store.JobKindPurge})),
		TargetIdentityIssuer: s.cfg.SCIM.Issuer, TargetIdentityTenant: s.cfg.SCIM.Tenant,
	})
	if err != nil || len(rows) == 0 {
		return out, err
	}
	live, err := s.cfg.Store.ListUserDrives(ctx)
	if err != nil {
		return nil, err
	}
	for _, ev := range rows {
		var d struct {
			Drives         []string `json:"drives"`
			GrantedDrives  []string `json:"granted_drives"`
			MemberDriveIDs []string `json:"member_drive_ids"`
		}
		id, perr := uuid.Parse(ev.Target)
		if perr != nil || json.Unmarshal(ev.Data, &d) != nil {
			continue
		}
		// A row from before granted_drives was recorded lists granted names in drives alone.
		grantedNames := d.GrantedDrives
		if grantedNames == nil {
			grantedNames = d.Drives
		}
		granted, created := scimLiveDrives(live, grantedNames, d.MemberDriveIDs)
		if len(granted)+len(created) == 0 {
			continue
		}
		person, err := label(id)
		if err != nil {
			return nil, err
		}
		ident, err := st.GetIdentity(ctx, id)
		if err != nil {
			return nil, err
		}
		// A drive may have been granted under any form the person is known by (an object-id principal, an
		// alias address), so a reclaim under any of them frees it.
		forms, err := s.leaverForms(ctx, st, ident)
		if err != nil {
			return nil, err
		}
		subjects := nonEmptyForms(slices.Concat([]string{ident.EmailLower, ident.Principal}, forms.targets)...)
		freed, err := s.scimReclaimedAfter(ctx, ev.Time, granted, subjects)
		if err != nil {
			return nil, err
		}
		var listed []string
		for _, name := range granted {
			if !freed[name] {
				listed = append(listed, name)
				out = append(out, scimStatusDrive{Person: person, Drive: name, PurgedAt: ev.Time.UTC()})
			}
		}
		for _, name := range created {
			if !slices.Contains(listed, name) {
				out = append(out, scimStatusDrive{Person: person, Drive: name, PurgedAt: ev.Time.UTC()})
			}
		}
	}
	return out, nil
}

// scimLiveDrives is what one purge row lists that still exists: the admin drives among the granted names,
// and the member drives whose ids it recorded. A member drive is followed by id, since its name is unique
// only among its owner's.
func scimLiveDrives(live []types.UserDriveListItem, grantedNames, memberIDs []string) (granted, created []string) {
	for _, name := range grantedNames {
		if slices.ContainsFunc(live, func(l types.UserDriveListItem) bool { return l.OwnerSubject == "" && l.Name == name }) {
			granted = append(granted, name)
		}
	}
	for _, l := range live {
		if l.OwnerSubject != "" && slices.Contains(memberIDs, l.ID.String()) {
			created = append(created, l.Name)
		}
	}
	return granted, created
}

// scimReclaimedAfter is the drives among names that a successful drive.reclaim for a user grant under one of
// subjects freed after since. Not scimAuditRows: an operator wrote these, not the SCIM caller. It reads only the
// reclaims of those drives from since on, page by page until every name is freed or the rows run out, so no
// number of other reclaims, newer or of the same drive, can push a matching one out of the read. Each page
// continues past the previous page's last seq (store.AuditKeysetPager), an index range from the cursor, never a
// growing OFFSET that re-walks every row before it. A store without the keyset read frees nothing, and every
// live drive stays listed.
func (s *Server) scimReclaimedAfter(ctx context.Context, since time.Time, names, subjects []string) (map[string]bool, error) {
	freed := map[string]bool{}
	pager, ok := s.cfg.Store.(store.AuditKeysetPager)
	if !ok || len(names) == 0 {
		return freed, nil
	}
	alts := make([]map[string]string, 0, len(names))
	for _, name := range names {
		alts = append(alts, map[string]string{"drive": name, "subject_type": "user"})
	}
	f := store.AuditFilter{
		Action: "drive.reclaim", Outcome: "success", Origin: store.AuditOriginOrganisation, Since: since,
		DataContainsAny: string(mustJSON(alts)),
	}
	var after int64
	for {
		page, last, err := pager.QueryAuditEventsFilteredAfter(ctx, nil, f, after, scimStatusAuditScan)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if !freed[name] && scimReclaimedSince(page, since, name, subjects) {
				freed[name] = true
			}
		}
		if len(page) < scimStatusAuditScan || !slices.ContainsFunc(names, func(n string) bool { return !freed[n] }) {
			return freed, nil
		}
		after = last
	}
}

// scimReclaimedSince reports whether a successful drive.reclaim of drive for a user grant under one of the
// person's subjects is recorded after since.
func scimReclaimedSince(reclaims []types.AuditEvent, since time.Time, drive string, subjects []string) bool {
	return slices.ContainsFunc(reclaims, func(ev types.AuditEvent) bool {
		var d struct {
			Drive       string `json:"drive"`
			Subject     string `json:"subject"`
			SubjectType string `json:"subject_type"`
		}
		if !ev.Time.After(since) || json.Unmarshal(ev.Data, &d) != nil {
			return false
		}
		return d.SubjectType == "user" && d.Drive == drive && d.Subject != "" &&
			slices.ContainsFunc(subjects, func(sub string) bool { return strings.EqualFold(d.Subject, sub) })
	})
}
