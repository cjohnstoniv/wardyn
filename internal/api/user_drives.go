// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// User-drive CRUD (migration 0054): the admin-facing surface over
// user_drives + user_drive_grants — the storage an admin registers and the rows
// allocating one to a user, a group, or everyone.
//
// Modeled on governance.go, deliberately and almost line for line: one read
// that shows the whole picture, small validated writes, an audit event per
// write, and the ON DELETE RESTRICT surfaced as a 409. The two tables answer
// the same shape of question about the same subject vocabulary, so a reader who
// has understood one has understood this one — and the two cannot drift on the
// thing that matters, which is what "who" means.
//
// Two things are specific to this table, and neither is optional:
//
//  1. The env ceiling. A host_path drive's host_root is authored HERE, in the
//     database, and then bound into OTHER PEOPLE's sandboxes. So the write
//     boundary composes two checks: types.ValidateUserDrive for the row's shape
//     and runner.UserDriveHostRootCheck for the deployment's operator/MDM-set
//     ceiling over it. A deployment that sets no roots can author no host_path
//     drive at all — an admin cannot widen the ceiling from inside the product.
//
//  2. A new grant is enabled. The store writes UserDriveGrant.Enabled verbatim,
//     so a zero-valued grant is a PAUSED one. `enabled` therefore decodes as a
//     *bool defaulting true here, at the request boundary, which is the only
//     place that can tell "the client said false" from "the client said
//     nothing" — see userDriveGrantRequest.Enabled.
//
// Three routes stay super-only: the ones that write a host path (host_root) or
// a cluster storage class — creating, updating, and removing the drive itself.
// The other three — granting an allocation, revoking one, and previewing whose
// drive resolves — moved to securityOps in 0.8 (issue #168): none of the three
// names a host path. The list is securityOps too (0.10, issue #2827), READ-ONLY,
// with host_root and storage_class withheld from a security admin. The tier argument for each route is
// written at the mountUserDriveRoutes call that decides it (routes.go).
package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// mountUserDriveRoutes registers the /drives family — SEVEN routes split
// across two admin tiers. Three write a HOST PATH (host_root) or a cluster
// storage class and stay on operatorOnly (SUPER): creating, updating, and
// removing the drive itself. The list is on securityOps, with those two fields
// withheld from a caller who is not a super admin. The other three — granting an
// allocation, revoking one, and previewing whose drive resolves — sit on
// securityOps: a security admin already reaches drives through the
// DenyUserDrive door on a governance profile, and none of the three names a
// host path.
//
// The parameters are spelled `operatorOnly`/`securityOps` because those are
// the groups routes.go hands them and the tier each route sits on; which
// group a route lives in is decided at the call site, never by a parameter's
// name, and authz_test.go's chi.Walk matrix is what enforces the
// classification.
//
// Registered UNCONDITIONALLY, with no `if s.cfg.Store != nil` arm: a route that
// appears only on some deployments is a route the authorization matrix has to
// arrange for, and the every-conditional-route-mounted doctrine exists so it
// never has to.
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

// userDrivesResponse is GET /drives's body: the whole Drives screen in ONE
// call, the same "one read shows the picture" shape GET /governance takes.
//
// The two lists are separate rather than nested for the reason governance's
// are: a grant's whole meaning is WHICH drive it points at, and nesting drives
// under grants would duplicate a drive per allocation while hiding an
// un-allocated one entirely — which is exactly the state ("allocated to
// nobody") the admin surface has to be able to show.
//
// The two scalars are the DEPLOYMENT facts the console cannot derive and would
// otherwise guess at:
//
//   - HostRootsConfigured says whether a host_path drive can be authored on
//     this deployment AT ALL, so the backend picker can disable `host_path`
//     with the reason rather than offering an option whose every save 422s. It
//     is a BOOLEAN, never the roots themselves: the console needs to know that
//     a ceiling exists, not where the operator's filesystem is laid out.
//
//     It is not len(roots) > 0, and that was the bug it was named after. Three
//     configured values are DEAD ceilings — "/" (withinAnyRoot matches `real ==
//     root` or `real` under `root + "/"`, and no cleaned absolute path begins
//     "//", so a root of "/" matches nothing), a root under a denied bind
//     prefix (/dev/shm, /var/run/…, a relocated docker data-root), and a root
//     that does not resolve on this host. ParseUserDriveHostRoots warns about
//     the first two at boot, and every one of them still counted as
//     "configured": the console then OFFERED host_path and the save 422'd,
//     which is the exact outcome this field exists to prevent. Asked instead
//     through userDriveHostRootsUsableWithin, which is the write boundary's OWN
//     predicate rather than a second copy of the dead-root rules.
//
//   - RunnerTarget is which substrate this deployment dispatches to, so the
//     picker can offer the two backends that can actually mount here instead of
//     letting an admin author a k8s drive on a Docker install and learn about it
//     from a 400.
//
//   - Disabled is the ORG SWITCH (storage.user_drive.disabled on the providers
//     block), so the screen can say "this install offers no drives" ABOVE a
//     table it still renders: everything here is kept when the switch is off,
//     and nothing mounts. It is not the per-profile door — that one is a
//     member's, answered per principal on /me — and it is not derived from the
//     rows, which is exactly why the console cannot compute it.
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

// handleGetUserDrives returns the whole drives picture: every drive, and a
// BOUNDED page of the allocations. securityOps (routes.go), with host fields
// withheld from a caller who is not a super admin.
//
// The two reads have different costs and only one needed fixing. ListUserDrives
// is an index-only scan over user_drive_grants_drive_id_idx and stays whole —
// there are as many drives as an admin chose to register, and any correct
// per-drive count has to touch those index entries anyway. The GRANT list is
// the one that grows with HEADCOUNT: one row per subject, two subjects per
// person, and an ORDER BY with no index to serve it, so unbounded it sorted
// every allocation in the deployment on every load of one admin screen —
// measured at 50,000 allocations as a 5.5 MB on-disk external merge and a ~15 MB
// body. Bounded, the same query is a top-N heapsort in 301 kB.
//
// The default is maxListLimit, NOT defaultListLimit, and the difference is
// whether this change can take rows away from anyone. A deployment with 1,000
// allocations or fewer gets a byte-identical answer to the one it got before;
// past that the page is capped and says so, where the old behaviour shipped
// 50,000 rows into a table the browser renders unvirtualised. A smaller ?limit
// is honoured, a larger one clamps — the same rule every other list obeys.
//
// GrantTotal is free rather than a second COUNT: every grant's drive_id is an FK
// to a drive, so the per-drive counts in Drives sum to the number of grants that
// exist, and X-Wardyn-Truncated is the same header servePage sets, so a client
// that already understands one paged list understands this one.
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

// userDriveWriteRefusal is the ORG SWITCH and then the PROVIDER CEILING, in that
// order, for an admin write carrying sizeMiB. It returns the status and message
// the caller answers with, or (0, "") when the write may proceed.
//
// The switch is first because the two answer different questions and only one of
// them is about the number: with drives off there is nothing for a ceiling to
// bound. The per-profile DenyUserDrive door is not asked here at all — it is a
// MEMBER's door, keyed on a principal these routes do not have.
//
// A zero ceiling is no ceiling, and a zero size is "unset" on both a drive row
// and a grant override (the fold in newResolvedDrive), so neither can be refused
// by a comparison.
//
// A 422, never a 400: the body is well-formed and it is the deployment that has
// nowhere to put it — decodeUserDriveRequest's own gate rule. And the CEILING is
// the PROVIDER's only: a grant naming a group or everyone has no single
// principal, so the per-principal governance ceiling cannot be resolved here at
// all (it is clamped at resolve, newResolvedDrive).
// Three distinct causes (#656 slice 2 review round: they used to share one
// reason, user_drive_size_refused) — a site-config read failure, the org
// switch (shares driveRefusalDrivesDisabled with the launch-time door: same
// cause), and the ceiling itself.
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

// decodeUserDriveRequest decodes, normalizes and validates a drive write body,
// returning the HTTP status and message the caller answers with (0, "" on
// success) and the validated row.
//
// Four gates in order, and the order is the argument:
//
//  1. Strict decoding (decodeStrictMsg, which is also where the 1 MiB body cap
//     rides — an unknown field is a typo that must not silently widen
//     behaviour, the LoadPolicySpec discipline). readCappedBody is deliberately
//     NOT used: it hands back raw bytes, and unmarshalling those would lose
//     DisallowUnknownFields, which is the half of the cap that matters here.
//  2. types.ValidateUserDrive — the row's SHAPE, including the backend-vs-
//     RunnerTarget match, which is a 400 because it is a statement about the
//     request that no deployment state can make true.
//  3. The ENV CEILING over host_root — a 422, because the request is
//     well-formed and it is the DEPLOYMENT that cannot accept it. The
//     distinction is the one denyUserRunQuota draws: a 400 says "you wrote
//     this wrong", a 422 says "there is nothing here to write it into".
//  4. NESTING against the other stored host_path roots (driveHostRootNesting)
//     — a 422 for the same reason as 3, and LAST because it is the only gate
//     that reads the database: a row that is malformed or outside the ceiling
//     must be refused without a store round-trip.
func (s *Server) decodeUserDriveRequest(w http.ResponseWriter, r *http.Request, id uuid.UUID) (d types.UserDrive, code int, reason, msg string) {
	var req userDriveRequest
	if msg := decodeStrictMsg(w, r, &req); msg != "" {
		return types.UserDrive{}, http.StatusBadRequest, "", msg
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
		return types.UserDrive{}, http.StatusBadRequest, "", "invalid drive: " + err.Error()
	}
	if code, msg := s.driveSecondPlaceRefusal(r.Context(), &d); msg != "" {
		return types.UserDrive{}, code, "", msg
	}
	if code, reason, msg := s.drivePlaceEditRefusal(r.Context(), d); msg != "" {
		return types.UserDrive{}, code, reason, msg
	}
	// The org switch and the deployment ceiling, in the same arm as the env
	// host_root ceiling below and for the same reason — both are facts about the
	// DEPLOYMENT, so both are 422s. Before the host_path gates, because they apply
	// to every backend and neither costs a store read the switch has already
	// settled.
	// Its own reason survives to the wire: the three causes have three remedies.
	if code, reason, msg := s.userDriveWriteRefusal(r.Context(), d.SizeMiB); msg != "" {
		return types.UserDrive{}, code, reason, msg
	}
	if code, reason, msg := s.driveTeamWriteRefusal(r.Context(), d); msg != "" {
		return types.UserDrive{}, code, reason, msg
	}
	if d.Backend == types.DriveBackendHostPath {
		// Bounded: the same ceiling rules, asked inside driveShareProbe,
		// so a blackholed share answers with a decided 503 instead of holding
		// the request — and a kernel thread — for as long as the mount takes.
		if err := s.userDriveHostRootCheckBounded(r.Context())(d.HostRoot); err != nil {
			code, msg := driveRootCeilingRefusal(d.HostRoot, err)
			return types.UserDrive{}, code, serverFaultReason(code, reasonUserDriveCeilingUnavailable), msg
		}
		if code, msg := s.driveHostRootNesting(r, d); msg != "" {
			return types.UserDrive{}, code, serverFaultReason(code, reasonUserDriveRehomeListUnavailable), msg
		}
	}
	return d, 0, "", ""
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
	d, code, reason, msg := s.decodeUserDriveRequest(w, r, id)
	if msg != "" {
		writeErrorReason(w, code, cmp.Or(reason, reasonUserDriveRequestInvalid), msg)
		return
	}
	code, reason, msg, rehome, refuseIfAllocated := s.driveRehomeGuard(r, d)
	if msg != "" {
		writeErrorReason(w, code, reason, msg)
		return
	}
	saved, err := s.cfg.Store.UpsertUserDrive(r.Context(), d, refuseIfAllocated)
	if portalDriveEditRefused(w, err) {
		return
	}
	// The three 409s are three because they have three remedies. All
	// of them wrap store.ErrConflict, so the STATUS is already right and the
	// SENTENCE is what must differ: collapsing the two arms below into "a user
	// drive named %q already exists" would be wrong for a name that is free. An
	// admin told that goes looking for a row that is not there, which is a worse
	// outcome than a vague refusal: it is a confident wrong direction.
	//
	// Order: the two specific arms precede the UNIQUE(name) one because both
	// WRAP it. They are disjoint, so their order relative to each other does not
	// matter. store.ErrDriveHomeNamespaceConflict's own doc says it exists so
	// "the ONE caller that writes the sentence can tell this refusal apart"; this
	// is that caller.
	// The race the guard below could not see, refused by the writing statement
	// under the drive's row lock: the drive looked unallocated when the gate read
	// it and somebody was allocated it before the write landed. Re-sending is the
	// whole remedy — the guard then meets the allocation on its own read and says
	// what re-homing would cost, which is the sentence that was owed in the first
	// place.
	if errors.Is(err, store.ErrDriveAllocated) {
		writeErrorReason(w, http.StatusConflict, reasonUserDriveAllocatedConflict, "somebody was allocated this drive while you were editing it, and this change "+
			"re-homes them: their next run would mount a different object and the one holding their work would be left "+
			"behind with nothing in Wardyn naming it. Nothing was written — send the same request again to see what moves.")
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

// driveIdentityFields lists the identity-affecting differences between a stored
// drive and the one a PUT would replace it with.
//
// The five columns are the ones every allocated person's STORAGE OBJECT is
// derived from (types.DriveObjectName over the drive and the home its template
// yields). Changing one does not edit a drive: it points every allocation at a
// DIFFERENT object, all at once, and leaves the old ones behind with nothing in
// the product naming them.
//
//   - backend — a host_path → docker_volume flip moves everyone off their NAS
//     home onto a fresh, empty volume.
//   - home_template — sub → hash re-derives every home; the old objects survive
//     and are findable only by the wardyn.drive label.
//   - host_root — the same home names, bound against a different tree, from the
//     next run onward.
//   - name — BOTH minted object names carry the drive slug
//     (`wardyn-drive-<drive-slug>-<home>`), so a rename re-homes a Docker volume
//     exactly as it re-homes a Kubernetes claim — UNLESS the drive is on
//     object_scheme "id", where the name plays no part in the minted object at
//     all and a rename re-homes nobody (driveNameMovesTheObject asks
//     DriveObjectName, so it already knows this).
//   - object_scheme — the OTHER half of the same name (types.DriveObjectID
//     instead of the slug), so a claimed flip is exactly as identity-affecting
//     as a renamed slug would be. See driveObjectSchemeMoves for why this one
//     column is compared differently from the other four.
//
// The name is compared through the fold, not raw. driveSlug collapses case and
// punctuation, so "Corp NAS" and "  Corp   NAS! " are one slug and name one
// object: a raw comparison would refuse a cosmetic edit that re-homes nobody,
// and an admin refused for a typo fix learns to send ?confirm=rehome by reflex —
// which is how a confirmation stops meaning anything. The message still prints
// the names an admin typed, because that is what they need to see.
//
// Stable order, so the same edit reads the same way twice.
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

// driveRehomeGuard refuses an identity-affecting PUT on a drive that already has
// ALLOCATIONS, unless the request carries ?confirm=rehome. It returns (0, "")
// when the write may proceed, and rehomed=true when it proceeded BECAUSE the
// caller confirmed — the one bit `drive.write` needs to tell a cosmetic edit
// from one that moved somebody's storage.
//
// Why a door and not a warning. UpsertUserDrive writes every column in place, so
// before this gate a PUT changing `home_template` on a drive with forty grants
// answered 200 and re-homed forty people silently: their next run mounts a
// different object, the one holding their work is orphaned, and nothing in the
// product points at it any more. That is the class of act handleDeleteUserDrive
// already refuses to perform quietly (ON DELETE RESTRICT), and it earns the same
// status — a 409 is "the state of this resource makes that unsafe", which is
// exactly the claim.
//
// Why a confirmation and not a refusal. Re-homing is sometimes precisely what an
// admin means — a share re-mounted at a new root, a directory convention that
// changed — and delete-and-recreate is not open to them while the FK RESTRICTs.
// So the gate names both halves an admin needs in order to decide: WHAT changes,
// and HOW MANY allocations it moves.
//
// An unallocated drive meets nothing. With no grants nothing is re-homed, which
// is the state these fields are corrected in most often — a row authored a
// minute ago.
//
// One store read in this gate — not one on the write path. It is ListUserDrives
// because that read carries the existing row AND its grant count together, where
// a GetUserDrive plus a grant scan would be two reads for one question; but on a
// host_path write driveHostRootNesting has already listed, so that path costs
// two. Kept as two rather than threaded through both gates from writeUserDrive:
// a gate that takes its rows as an argument fails closed only while every caller
// remembers to read them, and these two run on different conditions (nesting on
// host_path alone, this one on every write). The cost is a handful of list reads
// across a deployment's lifetime, on the query the console already issues on
// every visit to the screen.
//
// A read that FAILS is a 500 and never "no grants": a list that could not answer
// cannot say a drive is unallocated, and treating it as unallocated is how a
// gate silently stops biting on exactly the deployment whose database is
// unhappy — the ordering rule driveHostRootNesting states for the same reason.
//
// The read-to-write gap is closed in the store, and the fourth return is how.
// A read followed by an UNCONDITIONAL UpsertUserDrive would leave a race: a
// grant created after the list and before the write would be re-homed
// silently. refuseIfAllocated carries the
// decision this gate makes on a read into the writing statement, which applies
// the write only while the drive is still unallocated and otherwise refuses it
// (store.ErrDriveAllocated) — asserted there under a row lock, because the
// predicate on its own would only narrow the window, not remove it. The
// RULE stays here, where the request that asked for it is; only the precondition
// travels. handleDeleteUserDrive's 409 is still enforced by a constraint rather
// than by a statement, and that remains the stronger of the two.
// Two distinct causes (#656 slice 2 review round: they used to share
// user_drive_rehome_invalid) — a store read failure, and the guard actually
// refusing an unconfirmed identity-field change on an allocated drive.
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
	if before.Team != d.Team {
		code, reason, msg := driveTeamFlipRefusal(before.GrantCount)
		return code, reason, msg, driveRehome{}, msg == ""
	}
	changes := driveIdentityFields(before.UserDrive, d)
	if len(changes) == 0 {
		return 0, "", "", driveRehome{}, false
	}
	// Nothing is allocated as of this read — so the write proceeds, GUARDED on
	// that still being true when it lands. This is the arm the race lived in.
	if before.GrantCount == 0 {
		return 0, "", "", driveRehome{}, true
	}
	// Only the allocations whose storage object really changes are re-homed. A portal's folder is named by the portal
	// and the drive ids alone, so of the five fields only a backend change (a Docker volume becoming a claim) moves
	// it; every other allocation is named by all five. An edit that moves none is acknowledged without a claim of a
	// move, still guarded against a person's allocation arriving before the write lands.
	moved, changes := driveRehomedAllocations(*before, d, changes)
	if moved == 0 {
		return 0, "", "", driveRehome{}, true
	}
	// Confirmed, and the audit row has to say so: `drive.write` covers a
	// cosmetic edit and one that moved every allocated member's storage, and
	// without this flag an auditor cannot tell them apart after the fact.
	if r.URL.Query().Get("confirm") == driveRehomeConfirm {
		// The refusal this confirmation overrode named both facts; the audit row
		// now carries them, so the log can answer which objects were orphaned.
		return 0, "", "", driveRehome{confirmed: true, fields: changes, subjects: moved}, false
	}
	them := "it"
	if moved > 1 {
		them = "them"
	}
	// Names an action its reader can take. The console has no confirm affordance
	// — updateDrive PUTs /drives/{id} with no query and the editor renders any
	// HttpError under SAVE_REFUSED_TITLE — so "re-send with ?confirm=rehome"
	// read, on the one screen that raises this, as a button an admin could not
	// find. It says what changes, how many allocations move, and that confirming
	// is an API act. The console affordance is a mock round's (CONSOLE-RULES
	// §12): a confirm dialog is new UI and new copy, and the frozen module has
	// neither.
	return http.StatusConflict, reasonUserDriveRehomeInvalid, fmt.Sprintf(
		"this drive is allocated to %s and this change re-homes %s: %s. Every allocated person's storage object is derived from "+
			"these fields, so their next run mounts a different object and the one holding their work is left behind with nothing "+
			"in Wardyn naming it. Confirming is an API action, not a console one: re-send as PUT /drives/{id}?confirm=%s.",
		pluralDriveSubjects(moved), them, strings.Join(changes, ", "), driveRehomeConfirm), driveRehome{}, false
}

// driveRehome is what the re-home guard decided, carried to the audit row: a
// CONFIRMED move, the identity fields it moved, and how many allocations went
// with them. The zero value is "this write re-homed nobody", and its two detail
// fields are nil/0 so mustJSON omits them — an auditor filters `drive.write` on
// their presence.
type driveRehome struct {
	confirmed bool
	fields    []string
	subjects  int
}

// handleDeleteUserDrive removes a drive (204), or 409 when it is still
// ALLOCATED.
//
// The 409 is the whole point of the FK's ON DELETE RESTRICT: cascading the
// grants away would silently un-allocate every person this drive named a
// directory for, leaving those directories on the share or the volume with
// nothing in the product pointing at them. Refusing makes the un-allocation a
// deliberate, separately-audited act (delete the grants first), which is also
// the offboarding step an operator's runbook wants recorded.
//
// The message carries no count, and must not grow one (the mock round's own
// ruling): the console's DELETE_RESTRICT_BODY is the client-side pre-fill and
// names the count the list it is looking at already shows. This body is what the
// RACE path renders — the client believed the count was zero — and a count read
// here would be a second, later number contradicting the one on screen, from a
// read the refusal does not need. operatorOnly (routes.go).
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
