// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// User-drive CRUD: the admin-facing surface over user_drives + user_drive_grants, the storage an admin registers
// and the rows allocating one to a user, a group, or everyone. Modeled on governance.go, deliberately and almost line
// for line (one read for the whole picture, small validated writes, an audit event per write, ON DELETE RESTRICT as a
// 409), so the two cannot drift on what "who" means.
// Three routes stay super-only: the ones that write a host path (host_root) or a cluster storage class. Granting,
// revoking and previewing moved to securityOps (issue #168); the list is securityOps too (issue #2827), READ-ONLY,
// with host_root and storage_class withheld. The tier argument is written at the mountUserDriveRoutes call (routes.go).
// Two things are specific to this table:
//  1. The env ceiling. A host_path drive's host_root is authored HERE and then bound into OTHER PEOPLE's sandboxes, so
//     the write boundary adds runner.UserDriveHostRootCheck: a deployment that sets no roots can author no host_path drive.
//  2. A new grant is enabled. The store writes UserDriveGrant.Enabled verbatim, so a zero value is a PAUSED grant;
//     `enabled` decodes as a *bool defaulting true at the request boundary (userDriveGrantRequest.Enabled).
package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// mountUserDriveRoutes registers the /drives family: SEVEN routes split across two admin tiers. Creating,
// updating and removing the drive itself write a HOST PATH (host_root) or a cluster storage class and stay on
// operatorOnly (SUPER). The list is on securityOps with those two fields withheld from a caller who is not a super
// admin, and granting, revoking and previewing are securityOps too: none names a host path. The parameters are
// spelled `operatorOnly`/`securityOps` because those are the groups routes.go hands them, but which group a route
// lives in is decided at the call site, never by a parameter's name; authz_test.go's chi.Walk matrix enforces it.
// Registered UNCONDITIONALLY, with no `if s.cfg.Store != nil` arm: a conditionally mounted route is one the
// authorization matrix has to arrange for.
func (s *Server) mountUserDriveRoutes(operatorOnly, securityOps chi.Router) {
	securityOps.Get("/drives", s.handleGetUserDrives)
	operatorOnly.Post("/drives", s.handleCreateUserDrive)
	operatorOnly.Put("/drives/{id}", s.handleUpdateUserDrive)
	operatorOnly.Delete("/drives/{id}", s.handleDeleteUserDrive)
	securityOps.Post("/drives/grants", s.handleUpsertUserDriveGrant)
	securityOps.Delete("/drives/grants/{id}", s.handleDeleteUserDriveGrant)
	operatorOnly.Get("/drives/places", s.handleListDrivePlaces)
	operatorOnly.Put("/drives/{id}/place", s.handlePutDrivePlace)
	operatorOnly.Delete("/drives/{id}/place", s.handleDeleteDrivePlace)
	securityOps.Post("/drives/preview", s.handlePreviewUserDrive)
}

// GET /drives

// userDrivesResponse is GET /drives's body: the whole Drives screen in ONE call, as GET /governance does. The two
// lists are separate rather than nested: a grant's meaning is WHICH drive it points at, and nesting would duplicate
// a drive per allocation while hiding an un-allocated one. The two scalars are DEPLOYMENT facts the console cannot
// derive:
//   - HostRootsConfigured says whether a host_path drive can be authored here AT ALL, so the picker disables
//     `host_path` with the reason. A BOOLEAN, never the roots. It is not len(roots) > 0: a root of "/", a root
//     under a denied bind prefix and a root that does not resolve are DEAD ceilings that still counted as
//     "configured", so the console offered host_path and the save 422'd. It asks userDriveHostRootsUsableWithin,
//     the write boundary's OWN predicate.
//   - RunnerTarget is which substrate this deployment dispatches to, so the picker offers only backends that mount here.
//   - Disabled is the ORG SWITCH (storage.user_drive.disabled), so the screen can say "this install offers no drives"
//     above a table it still renders. Not the per-profile door, and not derivable from the rows.
type userDrivesResponse struct {
	Drives              []types.UserDriveListItem `json:"drives"`
	Grants              []types.UserDriveGrant    `json:"grants"`
	HostRootsConfigured bool                      `json:"host_roots_configured"`
	RunnerTarget        string                    `json:"runner_target"`
	Disabled            bool                      `json:"disabled"`
	// TeamDrives is the deployment's storage.user_drive.team_drives switch, so
	// every reader of this answer can tell a team drive that shares one folder
	// from one that resolves per person. Always present: a client that cannot
	// find it knows the read failed, not that the switch is off. The security
	// admin's view carries it too; site config and /workspace-providers stay
	// operator-only.
	TeamDrives bool `json:"team_drives"`
	// GrantTotal is how many allocations EXIST, against the len(Grants) this
	// page carries. It costs nothing: every grant's drive_id is an FK to a
	// drive, so the per-drive counts already in Drives sum to it, and that read
	// is an index-only scan this request was making anyway. Always present, so a
	// client can tell "this is all of them" from "this is the first page"
	// without comparing against a limit it may not have sent.
	GrantTotal int `json:"grant_total"`
}

// handleGetUserDrives returns the whole drives picture: every drive, and a BOUNDED page of the allocations.
// securityOps (routes.go), with host fields withheld from a caller who is not a super admin.
// ListUserDrives is an index-only scan and stays whole. The GRANT list grows with HEADCOUNT (two subjects per
// person, no index serving its ORDER BY), so unbounded it sorted every allocation on every load of one admin screen
// (a 5.5 MB external merge and a ~15 MB body at 50,000 allocations). The default is maxListLimit, NOT
// defaultListLimit, so a deployment with 1,000 allocations or fewer gets a byte-identical answer; past that the page
// is capped and says so. A smaller ?limit is honoured, a larger one clamps. GrantTotal is free: every grant's
// drive_id is an FK, so the per-drive counts sum to the grants that exist; X-Wardyn-Truncated is the header
// servePage sets.
func (s *Server) handleGetUserDrives(w http.ResponseWriter, r *http.Request) {
	page, ok := parseListPage(w, r, maxListLimit)
	if !ok {
		return
	}
	// The org switch is read, not assumed open, and a site-config read that fails
	// is a 500 rather than a `false`: "drives are on" is an affirmative claim, and
	// serving it for a read that could not answer would draw the whole admin
	// screen as if the switch were on for a deployment where every write 422s.
	provider, err := s.userDriveProvider(r.Context())
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return
	}
	drives, err := s.cfg.Store.ListUserDrives(r.Context())
	if err != nil {
		writeServerError(w, r, "list user drives", err)
		return
	}
	drives = adminDrivesOnly(drives)
	total := 0
	for i := range drives {
		total += drives[i].GrantCount
		drives[i].SingleHost = drives[i].TeamSingleHost()
		drives[i].PlacementEligible = types.PlacementEligible(drives[i].Backend)
		drives[i].MountsFrom = s.driveMountsFrom(r.Context(), drives[i].UserDrive)
	}

	var grants []types.UserDriveGrant
	var truncated bool
	if pg, isPager := s.cfg.Store.(store.Pager); isPager {
		// The overfetch servePage uses: one row past the window proves a next
		// page exists without a second query. OFFSET is already applied by the
		// SQL, so the window here starts at 0.
		got, gerr := pg.ListUserDriveGrantsPage(r.Context(), store.Page{Limit: page.Limit + 1, Offset: page.Offset})
		if gerr != nil {
			writeServerError(w, r, "list user drive grants", gerr)
			return
		}
		grants, truncated = pageWindow(got, 0, page.Limit)
	} else {
		// A store that is not a Pager is a test double — production is PG, which
		// is. Windowed in Go so every caller sees ONE contract either way.
		got, gerr := s.cfg.Store.ListUserDriveGrants(r.Context())
		if gerr != nil {
			writeServerError(w, r, "list user drive grants", gerr)
			return
		}
		grants, truncated = pageWindow(got, page.Offset, page.Limit)
	}
	if truncated {
		w.Header().Set("X-Wardyn-Truncated", "true")
	}
	resp := userDrivesResponse{
		Drives:              drives,
		Grants:              grants,
		HostRootsConfigured: s.userDriveHostRootsUsableWithin(r.Context()),
		RunnerTarget:        s.cfg.RunnerTarget,
		Disabled:            provider.Disabled,
		TeamDrives:          provider.TeamDrives,
		GrantTotal:          total,
	}
	// "Never the host" is the line between the two admin tiers: anyone but a
	// super admin gets the allow-listed projection, built by name into fresh
	// values (user_drives_security_view.go).
	if !s.isOperator(r.Context()) {
		resp = securityAdminDrivesView(resp)
	}
	writeJSON(w, http.StatusOK, resp)
}

// the org switch and the deployment's drive ceiling

// The two ORG-level refusals every drive write meets,
// in one block so the post-sitting swap is a one-file diff and the tests assert
// through the constants (the string gate, §9.3).
const (
	// driveDisabledMsg is storage.user_drive.disabled: a 422 in the
	// REFUSED_BACKEND family and never a 403, because nobody was denied by a
	// profile — this install offers no drives at all.
	driveDisabledMsg = "Drives are disabled for this deployment"
	// driveCeilingMsg is storage.user_drive.max_size_mib at the WRITE boundary.
	// A 422 for decodeUserDriveRequest's own reason: the request is well-formed
	// and it is the DEPLOYMENT that cannot accept it.
	driveCeilingMsg = "size_mib %d exceeds this deployment's drive ceiling (%d MiB)"
	// driveRefusedBackendMsg is REFUSED_BACKEND's frozen shape, whose
	// parenthesised half is where the reason goes — the canon says the switch's
	// sentence is this template's {reason} for a run carrying `drive.enabled`, so
	// it is composed from two constants in this block rather than written out at
	// the refusal site, and the M2 swap stays a one-file diff.
	driveRefusedBackendMsg = "This deployment cannot mount your drive (%s)"
)

// userDriveProvider is the org's storage.user_drive block — the switch and the
// ceiling — or the zero value, which is exactly today's behaviour (no switch, no
// ceiling) for every install that has authored no providers.
//
// ONE READER for all four sites (this GET, the two write boundaries and the
// launch path), so the switch cannot be answered one way at a write and another
// at a mount. A build with no store holds no site config and therefore no
// provider policy — the same short-circuit every drive seam keeps for the ~30
// nil-store doubles in this package.
func (s *Server) userDriveProvider(ctx context.Context) (types.UserDriveProvider, error) {
	if s.cfg.Store == nil {
		return types.UserDriveProvider{}, nil
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return types.UserDriveProvider{}, err
	}
	if sc.WorkspaceProviders == nil || sc.WorkspaceProviders.Storage == nil ||
		sc.WorkspaceProviders.Storage.UserDrive == nil {
		return types.UserDriveProvider{}, nil
	}
	return *sc.WorkspaceProviders.Storage.UserDrive, nil
}

// userDriveWriteRefusal is the ORG SWITCH and then the PROVIDER CEILING, in that order, for an admin write carrying
// sizeMiB. It returns the status and message the caller answers with, or (0, "") when the write may proceed.
// The switch is first because with drives off there is nothing for a ceiling to bound. The per-profile
// DenyUserDrive door is not asked: it is a MEMBER's door, keyed on a principal these routes do not have. A zero
// ceiling is no ceiling, and a zero size is "unset" on a drive row and a grant override, so neither can be refused
// by a comparison. A 422, never a 400: the body is well-formed and the deployment has nowhere to put it. The
// CEILING is the PROVIDER's only: a grant naming a group or everyone has no single principal, so the
// per-principal governance ceiling is clamped at resolve (newResolvedDrive). Three distinct causes keep their own
// reason: a site-config read failure, the org switch (driveRefusalDrivesDisabled, shared with the launch door),
// and the ceiling itself.
func (s *Server) userDriveWriteRefusal(ctx context.Context, sizeMiB int) (status int, reason, msg string) {
	provider, err := s.userDriveProvider(ctx)
	if err != nil {
		return http.StatusInternalServerError, reasonUserDriveCeilingUnavailable, loggedMsg(ctx, "get site config", err)
	}
	if provider.Disabled {
		return http.StatusUnprocessableEntity, driveRefusalDrivesDisabled, driveDisabledMsg
	}
	if provider.MaxSizeMiB > 0 && sizeMiB > provider.MaxSizeMiB {
		return http.StatusUnprocessableEntity, reasonUserDriveSizeRefused, fmt.Sprintf(driveCeilingMsg, sizeMiB, provider.MaxSizeMiB)
	}
	return 0, "", ""
}

// drive writes

// userDriveRequest is the POST/PUT body. ID/CreatedAt/UpdatedAt/CreatedBy are
// never accepted from the wire: the id comes from the path (PUT) or the server
// (POST), and provenance is always server-assigned — the same rule
// governanceUnitRequest states. An ALIAS of the public SDK's
// client.DriveRequest, not a hand-maintained copy — the alias discipline the
// other request DTOs already follow (dto_alias_test.go pins it at compile
// time); the full field documentation lives there.
type userDriveRequest = client.DriveRequest

// decodeUserDriveRequest decodes, normalizes and validates a drive write body, returning the HTTP status and
// message the caller answers with (0, "" on success), the validated row and the version the body says was reviewed
// (nil when it names none). Four gates in order:
//  1. Strict decoding (decodeStrictMsg, which also carries the 1 MiB body cap): an unknown field is a typo that must
//     not silently widen behaviour. readCappedBody is NOT used: raw bytes would lose DisallowUnknownFields.
//  2. types.ValidateUserDrive, the row's SHAPE including the backend-vs-RunnerTarget match: a 400, because it is a
//     statement about the request that no deployment state can make true.
//  3. The ENV CEILING over host_root: a 422, because the request is well-formed and the DEPLOYMENT cannot accept
//     it (denyUserRunQuota's distinction: a 400 says "you wrote this wrong", a 422 "nothing here to write it into").
//  4. NESTING against the other stored host_path roots (driveHostRootNesting): a 422 as in 3, and LAST because it
//     is the only gate that reads the database, so a malformed row is refused without a store round-trip.
func (s *Server) decodeUserDriveRequest(w http.ResponseWriter, r *http.Request, id uuid.UUID) (d types.UserDrive, expected *time.Time, code int, reason, msg string) {
	var req userDriveRequest
	if msg := decodeStrictMsg(w, r, &req); msg != "" {
		return types.UserDrive{}, nil, http.StatusBadRequest, "", msg
	}
	d = types.UserDrive{
		ID:           id,
		Name:         req.Name,
		Backend:      req.Backend,
		HostRoot:     req.HostRoot,
		StorageClass: req.StorageClass,
		HomeTemplate: req.HomeTemplate,
		SizeMiB:      req.SizeMiB,
		Writable:     req.Writable,
		Reclaim:      req.Reclaim,
		Team:         req.Team,
		CreatedBy:    principalFromRequest(r),
		AltBackend:   req.AltBackend,
		AltHostRoot:  req.AltHostRoot,
		AltRunnerID:  req.AltRunnerID,
	}
	if err := types.ValidateUserDrive(&d, s.driveWriteTarget(r.Context(), d.Backend)); err != nil {
		return types.UserDrive{}, nil, http.StatusBadRequest, "", "invalid drive: " + err.Error()
	}
	if code, msg := s.driveSecondPlaceRefusal(r.Context(), &d); msg != "" {
		return types.UserDrive{}, nil, code, "", msg
	}
	if code, reason, msg := s.drivePlaceEditRefusal(r.Context(), d); msg != "" {
		return types.UserDrive{}, nil, code, reason, msg
	}
	// The org switch and the deployment ceiling, in the same arm as the env
	// host_root ceiling below and for the same reason — both are facts about the
	// DEPLOYMENT, so both are 422s. Before the host_path gates, because they apply
	// to every backend and neither costs a store read the switch has already
	// settled.
	// Its own reason survives to the wire: the three causes have three remedies.
	if code, reason, msg := s.userDriveWriteRefusal(r.Context(), d.SizeMiB); msg != "" {
		return types.UserDrive{}, nil, code, reason, msg
	}
	if code, reason, msg := s.driveTeamWriteRefusal(r.Context(), d); msg != "" {
		return types.UserDrive{}, nil, code, reason, msg
	}
	if d.Backend == types.DriveBackendHostPath {
		// Bounded: the same ceiling rules, asked inside driveShareProbe,
		// so a blackholed share answers with a decided 503 instead of holding
		// the request — and a kernel thread — for as long as the mount takes.
		if err := s.userDriveHostRootCheckBounded(r.Context())(d.HostRoot); err != nil {
			code, msg := driveRootCeilingRefusal(d.HostRoot, err)
			return types.UserDrive{}, nil, code, serverFaultReason(code, reasonUserDriveCeilingUnavailable), msg
		}
		if code, msg := s.driveHostRootNesting(r, d); msg != "" {
			return types.UserDrive{}, nil, code, serverFaultReason(code, reasonUserDriveRehomeListUnavailable), msg
		}
	}
	return d, req.ExpectedUpdatedAt, 0, "", ""
}

// writeUserDrive is the shared body of POST and PUT: decode, validate against
// both the shape rules and the env ceiling, refuse a silent re-homing, persist,
// audit, answer.
//
// The re-home guard runs LAST of the gates and needs no "is this a PUT" flag:
// it keys on whether the id already names a row with allocations, and
// handleCreateUserDrive mints a fresh uuid, so a create finds nothing and the
// guard is a single list read that returns immediately.
func (s *Server) writeUserDrive(w http.ResponseWriter, r *http.Request, id uuid.UUID, status int) {
	d, expected, code, reason, msg := s.decodeUserDriveRequest(w, r, id)
	if msg != "" {
		writeErrorReason(w, code, cmp.Or(reason, reasonUserDriveRequestInvalid), msg)
		return
	}
	code, reason, msg, rehome, refuseIfAllocated := s.driveRehomeGuard(r, d)
	if msg != "" {
		writeJSON(w, code, errorBody{Error: msg, Reason: reason, DriveUpdatedAt: rehome.seenAt})
		return
	}
	// The version the caller reviewed replaces the guard's own read, so the store holds the write to it under the
	// drive's row lock: a drive saved or deleted since that review is ErrDriveStale.
	if expected != nil {
		rehome.seenAt = *expected
	}
	ctx := store.WithUserDriveSeenAt(r.Context(), rehome.seenAt)
	if rehome.confirmed {
		ctx = store.WithUserDriveSeenGrants(ctx, rehome.grants, rehome.portals)
	}
	saved, err := s.cfg.Store.UpsertUserDrive(ctx, d, refuseIfAllocated)
	if portalDriveEditRefused(w, err) {
		return
	}
	// The three 409s are three because they have three remedies. All wrap store.ErrConflict, so the STATUS is
	// already right and the SENTENCE must differ: "a user drive named %q already exists" for a name that is free
	// sends an admin looking for a row that is not there. The two specific arms precede the UNIQUE(name) one because
	// both WRAP it; they are disjoint, so their relative order does not matter.
	// The race the guard below could not see is refused by the writing statement under the drive's row lock: the drive
	// looked unallocated when the gate read it and was allocated before the write landed. Re-sending is the whole
	// remedy, since the guard then meets the allocation on its own read.
	if errors.Is(err, store.ErrDriveAllocated) && rehome.confirmed {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveAllocatedConflict, "this drive's allocations changed while the move "+
			"was being confirmed, so it would no longer move the number you were told. Nothing was written. Send the change "+
			"again without the confirmation to see what moves now.")
		return
	}
	if errors.Is(err, store.ErrDriveAllocated) {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveAllocatedConflict, "somebody was allocated this drive while you were editing it, and this change "+
			"re-homes them: their next run would mount a different object and the one holding their work would be left "+
			"behind with nothing in Wardyn naming it. Nothing was written — send the same request again to see what moves.")
		return
	}
	if errors.Is(err, store.ErrDriveStale) {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveStale, "somebody changed this drive while you were saving it. "+
			"Nothing was written. Read the drive again, then make your change to what it holds now.")
		return
	}
	if errors.Is(err, store.ErrDriveKept) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDrivePlaceRefused, drivePlaceEditMsg(d))
		return
	}
	if errors.Is(err, store.ErrDriveSlugConflict) {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveSlugConflict, fmt.Sprintf("another user drive's name folds to the same storage-object name as %q; storage is addressed by the name with case and punctuation removed, so pick a name that differs by more than that", d.Name))
		return
	}
	if errors.Is(err, store.ErrDriveHomeNamespaceConflict) {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveHomeNamespaceConflict, fmt.Sprintf("another host_path drive on %q derives home directory names by a different rule; two shares over one host root must use the same home_template, or two members are allocated the same directory", d.HostRoot))
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveNameConflict, fmt.Sprintf("a user drive named %q already exists", d.Name))
		return
	}
	if err != nil {
		writeServerError(w, r, "write user drive", err)
		return
	}
	// The WHOLE ROW, minus nothing: a drive carries no secret (a share
	// credential is the operator's, held host-side and never by Wardyn — see
	// types.DriveBackendHostPath), and host_root is the single most audit-worthy
	// field on it, since it is the host tree this row just authorized binding
	// into other people's sandboxes.
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"drive.write", saved.ID.String(), "success", mustJSON(driveWriteAuditData(saved, rehome))))
	writeJSON(w, status, saved)
}

// handleCreateUserDrive mints a fresh id and writes a new drive (201). A name
// another drive already holds is a caller-fixable 409, never a raw driver
// error. operatorOnly (routes.go).
func (s *Server) handleCreateUserDrive(w http.ResponseWriter, r *http.Request) {
	s.writeUserDrive(w, r, uuid.New(), http.StatusCreated)
}

// handleUpdateUserDrive replaces the drive at {id} (200), rename included —
// renaming has to work, because ON DELETE RESTRICT makes delete-and-recreate
// impossible for a drive that is actually allocated. A PUT naming an id no row
// holds creates it there, which is what PUT means and what UpsertUserDrive's
// single statement does without an existence read. operatorOnly (routes.go).
//
// An IDENTITY-AFFECTING change on an ALLOCATED drive answers 409 unless the
// request says it means it — see driveRehomeGuard, which holds the argument.
func (s *Server) handleUpdateUserDrive(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "user drive")
	if !ok || s.refuseMemberOwned(w, r, id) {
		return
	}
	s.writeUserDrive(w, r, id, http.StatusOK)
}

// driveIdentityFields lists the identity-affecting differences between a stored drive and the one a PUT would
// replace it with, in a stable order. The name is compared through the fold, not raw (driveSlug collapses case and
// punctuation), so a cosmetic edit that re-homes nobody is not refused. The five columns are the ones every allocated
// person's STORAGE OBJECT is derived from (types.DriveObjectName): changing one points every allocation at a DIFFERENT
// object at once and leaves the old ones behind with nothing in the product naming them.
//   - backend: a host_path -> docker_volume flip moves everyone onto a fresh, empty volume.
//   - home_template: sub -> hash re-derives every home; the old objects are findable only by the wardyn.drive label.
//   - host_root: the same home names, bound against a different tree.
//   - name: both minted object names carry the drive slug, so a rename re-homes, UNLESS the drive is on
//     object_scheme "id" (driveNameMovesTheObject asks DriveObjectName).
//   - object_scheme: the other half of the name; see driveObjectSchemeMoves for why it is compared differently.
func driveIdentityFields(before, after types.UserDrive) []string {
	var out []string
	for _, f := range []struct {
		name, old, updated string
		moved              bool
	}{
		{"backend", string(before.Backend), string(after.Backend), before.Backend != after.Backend},
		{"home_template", string(before.HomeTemplate), string(after.HomeTemplate), before.HomeTemplate != after.HomeTemplate},
		{"host_root", before.HostRoot, after.HostRoot, before.HostRoot != after.HostRoot},
		{"name", before.Name, after.Name, driveNameMovesTheObject(before.Name, after.Name, before.ObjectScheme)},
		{"object_scheme", string(before.ObjectScheme), string(after.ObjectScheme), driveObjectSchemeMoves(before.ObjectScheme, after.ObjectScheme)},
	} {
		if f.moved {
			out = append(out, fmt.Sprintf("%s %q → %q", f.name, f.old, f.updated))
		}
	}
	return out
}

// driveRehomeConfirm is the query value that means "yes, re-home them":
// `PUT /drives/{id}?confirm=rehome`.
//
// A query parameter rather than a body field, and the choice is not cosmetic.
// A PUT's body is the drive ROW, and decodeStrict refuses unknown fields in it
// precisely so a typo cannot be stored — while a confirmation is not a column,
// it is a property of this one request. In the body it would be carried back by
// every client that GETs a drive and PUTs it again, which is the one shape a
// confirmation must never have; and it would force DisallowUnknownFields to
// tolerate a key that is not part of the resource, weakening the write boundary
// for the sake of a flag.
const driveRehomeConfirm = "rehome"

// driveRehomeGuard refuses an identity-affecting PUT on a drive that already has ALLOCATIONS, unless the request
// carries ?confirm=rehome. It returns (0, "") when the write may proceed, and rehomed=true when it proceeded BECAUSE
// the caller confirmed: the one bit `drive.write` needs to tell a cosmetic edit from one that moved somebody's storage.
// A door, not a warning: UpsertUserDrive writes every column in place, so a PUT changing `home_template` on a drive
// with forty grants used to re-home forty people silently and orphan their work; the 409 matches handleDeleteUserDrive's
// ON DELETE RESTRICT. A confirmation, not a refusal: delete-and-recreate is closed to an admin while the FK RESTRICTs,
// so the gate names WHAT changes and HOW MANY allocations it moves. An unallocated drive meets nothing.
// The read is ListUserDrives (the row AND its grant count at once), kept separate from driveHostRootNesting's: a gate
// that takes its rows as an argument fails closed only while every caller remembers to read them. A read that FAILS
// is a 500, never "no grants". The read-to-write gap is closed in the store: refuseIfAllocated carries the decision
// into the writing statement, which applies the write only while the drive is still unallocated
// (store.ErrDriveAllocated, under a row lock). The RULE stays here; only the precondition travels. Every answer here is
// about the row this read saw, so seenAt travels too and the store refuses the write once that row has changed
// (store.ErrDriveStale): an edit that moves nothing must not put back a root another edit has just moved away from. A
// confirmed move carries its allocation counts as well (store.WithUserDriveSeenGrants).
func (s *Server) driveRehomeGuard(r *http.Request, d types.UserDrive) (code int, reason, msg string, rehome driveRehome, refuseIfAllocated bool) {
	drives, err := s.cfg.Store.ListUserDrives(r.Context())
	if err != nil {
		return http.StatusInternalServerError, reasonUserDriveRehomeListUnavailable, loggedMsg(r.Context(), "list user drives", err), driveRehome{}, false
	}
	var before *types.UserDriveListItem
	for i := range drives {
		if drives[i].ID == d.ID {
			before = &drives[i]
			break
		}
	}
	// A PUT that CREATES (an id no row holds) re-homes nobody: no grant can point
	// at a drive that does not exist yet (the FK), so there is nothing for the
	// precondition to assert either.
	if before == nil {
		return 0, "", "", driveRehome{}, false
	}
	seen := driveRehome{seenAt: before.UpdatedAt}
	if before.Team != d.Team {
		code, reason, msg := driveTeamFlipRefusal(before.GrantCount)
		return code, reason, msg, seen, msg == ""
	}
	changes := driveIdentityFields(before.UserDrive, d)
	if len(changes) == 0 {
		return 0, "", "", seen, false
	}
	// Nothing is allocated as of this read — so the write proceeds, GUARDED on
	// that still being true when it lands. This is the arm the race lived in.
	if before.GrantCount == 0 {
		return 0, "", "", seen, true
	}
	// Only the allocations whose storage object really changes are re-homed. A portal's folder is named by the portal
	// and the drive ids alone, so of the five fields only a backend change (a Docker volume becoming a claim) moves
	// it; every other allocation is named by all five. An edit that moves none is acknowledged without a claim of a
	// move, still guarded against a person's allocation arriving before the write lands.
	moved, changes := driveRehomedAllocations(*before, d, changes)
	if moved == 0 {
		return 0, "", "", seen, true
	}
	// Confirmed, and the audit row has to say so: `drive.write` covers a
	// cosmetic edit and one that moved every allocated member's storage, and
	// without this flag an auditor cannot tell them apart after the fact.
	if r.URL.Query().Get("confirm") == driveRehomeConfirm {
		// The refusal this confirmation overrode named both facts; the audit row
		// now carries them, so the log can answer which objects were orphaned.
		return 0, "", "", driveRehome{seenAt: before.UpdatedAt, confirmed: true, fields: changes, subjects: moved,
			grants: before.GrantCount, portals: before.PortalGrantCount}, false
	}
	them := "it"
	if moved > 1 {
		them = "them"
	}
	// Names an action its reader can take: what changes, how many allocations
	// move, and how to confirm. The console's drive editor shows this text as the
	// body of its re-home dialog, whose destructive button re-sends the save with
	// ?confirm=rehome (drive-editor.tsx).
	return http.StatusConflict, reasonUserDriveRehomeInvalid, fmt.Sprintf(
		"this drive is allocated to %s and this change re-homes %s: %s. Every allocated person's storage object is derived from "+
			"these fields, so their next run mounts a different object and the one holding their work is left behind with nothing "+
			"in Wardyn naming it. To move them anyway, confirm in the console's drive editor or re-send as PUT /drives/{id}?confirm=%s.",
		pluralDriveSubjects(moved), them, strings.Join(changes, ", "), driveRehomeConfirm), seen, false
}

// driveRehome is what the re-home guard decided, carried to the audit row: a
// CONFIRMED move, the identity fields it moved, and how many allocations went
// with them. The zero value is "this write re-homed nobody", and its two detail
// fields are nil/0 so mustJSON omits them — an auditor filters `drive.write` on
// their presence. seenAt is the version of the row it decided on, zero when no
// row holds the id; grants and portals are the allocations a confirmed move was
// counted over, which the store holds the write to.
type driveRehome struct {
	seenAt    time.Time
	confirmed bool
	fields    []string
	subjects  int
	grants    int
	portals   int
}

// handleDeleteUserDrive removes a drive (204), or 409 when it is still ALLOCATED. The 409 is the whole point of the
// FK's ON DELETE RESTRICT: cascading the grants away would silently un-allocate every person this drive named a
// directory for, leaving those directories with nothing pointing at them. Refusing makes the un-allocation a
// deliberate, separately-audited act (delete the grants first). The message carries no count and must not grow one:
// the console's DELETE_RESTRICT_BODY is the client-side pre-fill and names the count the list it is looking at
// already shows, while this body renders on the RACE path, where a count read here would be a second, later number
// contradicting the one on screen. operatorOnly (routes.go).
func (s *Server) handleDeleteUserDrive(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "user drive")
	if !ok || s.refuseMemberOwned(w, r, id) {
		return
	}
	err := s.cfg.Store.DeleteUserDrive(r.Context(), id)
	if notFoundIf(w, err, "user drive", reasonUserDriveNotFound) {
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveStillAllocated, "this drive is still allocated — remove its allocations first "+
			"(deleting it while allocated would leave those subjects with a mount that names nothing)")
		return
	}
	if err != nil {
		writeServerError(w, r, "delete user drive", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"drive.delete", id.String(), "success", nil))
	w.WriteHeader(http.StatusNoContent)
}
