// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The runners management routes (0.9). Revoking a runner is the revoke door's, not this file's.
//
//	GET /runners, /runners/{id}, /runners/tokens, /runners/settings   security (admin or security_admin)
//	DELETE /runners/tokens/{id}                                        security
//	PUT /runners/settings                                              admin (SUPER)
//	PUT, DELETE /runners/{id}/drain                                   admin (SUPER): drain or undrain (runner_drain.go)
//	GET /me/runners, /me/runners/{id}                                  the caller's own runners only
//	GET /me/runners/{id}/folders                                       a folder-only runner's folders (run_computer_folder.go)
//	PUT /me/runners/{id}                                               the runner's owner (runner_limits.go)
func (s *Server) mountRunnerInventoryRoutes(r, operatorOnly, securityOps chi.Router) {
	securityOps.Get("/runners", s.handleListRunners)
	securityOps.Get("/runners/tokens", s.handleListRunnerTokens)
	securityOps.Delete("/runners/tokens/{id}", s.handleRevokeRunnerToken)
	securityOps.Get("/runners/settings", s.handleGetRunnerSettings)
	operatorOnly.Put("/runners/settings", s.handlePutRunnerSettings)
	operatorOnly.Put("/runners/{id}/drain", s.handlePutRunnerDrain)
	operatorOnly.Delete("/runners/{id}/drain", s.handleDeleteRunnerDrain)
	securityOps.Get("/runners/{id}", s.handleGetRunner)
	r.Get("/me/runners", s.handleListMyRunners)
	r.Get("/me/runners/{id}", s.handleGetMyRunner)
	r.Get("/me/runners/{id}/folders", s.handleListMyRunnerFolders)
	r.Put("/me/runners/{id}", s.handleUpdateMyRunner)
}

func (s *Server) runnerInventoryStore(w http.ResponseWriter) (store.RunnerInventoryStore, bool) {
	rs, ok := s.cfg.Store.(store.RunnerInventoryStore)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonRunnerRegistrationUnavailable, "runner inventory requires the Postgres store backend")
	}
	return rs, ok
}

// runnerHeldHere reports whether this replica's hub holds the runner's live session, admitted to READY: the
// answer for work only the holder does.
func (s *Server) runnerHeldHere(id uuid.UUID) bool {
	f := s.runnerStreams.heldHere
	return f != nil && f(id)
}

// hubHeldHere is runnerHeldHere's answer: the hub's own.
func (s *Server) hubHeldHere(id uuid.UUID) bool {
	st, ok := s.cfg.Store.(store.RunnerStore)
	return ok && s.runnerHub(st).Online(id)
}

// runnerOnline is the hub's live answer, false whenever it cannot be asked: a runner is never
// shown online on a guess.
func (s *Server) runnerOnline(id uuid.UUID) bool {
	return s.cfg.RunnerOnline != nil && s.cfg.RunnerOnline(id)
}

// runnerLapsed reports an unclaimed runner past its wait: it no longer exists for any reader,
// whether or not the sweeper has deleted its row yet.
func runnerLapsed(row types.Runner, now time.Time) bool {
	return row.State == types.RunnerUnclaimed && !row.CreatedAt.After(now.Add(-types.RunnerUnclaimedTTL))
}

// runnerView is the row as a reader sees it. admin is the administrators' view: the owner is named
// and the fingerprint is whole. On an owner's own route an unclaimed runner's fingerprint is
// abbreviated, so the console cannot be the place it is copied from into the claim. The runner's caps are read
// once, under ctx, for every field that shows them; a failed read leaves only this runner's fields empty.
func (s *Server) runnerView(ctx context.Context, row types.Runner, used types.RunnerTally, admin bool) types.RunnerView {
	caps, capsOK := s.runnerCapsWithin(ctx, row.ID)
	v := types.RunnerView{
		ID: row.ID, Name: row.Name, State: row.State, MintedBy: row.MintedBy,
		Online:         row.State == types.RunnerClaimed && s.runnerOnline(row.ID),
		KeyFingerprint: row.KeyFingerprint, Version: row.Version, CreatedAt: row.CreatedAt,
		ClaimedAt: row.ClaimedAt, LastSeenAt: row.LastSeenAt, RevokedAt: row.RevokedAt,
		RevokedBy: row.RevokedBy, RevokeReason: row.RevokeReason,
		PostureSource: row.PostureSource, Kind: types.RunnerKindSelfHosted, Limits: row.Limits, Usage: s.selfHostedUsage(row, used, caps, capsOK),
		MachineName: row.MachineName, Arch: row.Arch, OwnerKind: row.OwnerKind, TrustClass: row.TrustClass,
	}
	if admin {
		v.Owner, v.TrustSetBy, v.TrustSetAt = row.Owner, row.TrustSetBy, row.TrustSetAt
	} else if row.State == types.RunnerUnclaimed {
		v.KeyFingerprint, v.KeyFingerprintAbbreviated = abbreviateFingerprint(row.KeyFingerprint)
	}
	if row.State == types.RunnerUnclaimed {
		expires := row.CreatedAt.Add(types.RunnerUnclaimedTTL)
		v.ClaimExpiresAt = &expires
	}
	if row.PostureReportedAt != nil {
		posture := row.Posture
		v.Posture, v.PostureReportedAt = &posture, row.PostureReportedAt
	}
	if row.State == types.RunnerClaimed {
		v.Capacity, v.Classes, v.AllowedRoots = reportedCaps(caps, capsOK)
		v.Folders = capsOK && caps.Folders
		v.MacOSVM = macOSVMView(caps, capsOK)
		v.NetworkPolicy, v.NetworkPolicyCheckedAt = runnerNetPolView(caps, capsOK, s.cfg.Now())
	}
	return v
}

// macOSVMView is the macos_vm object of the runner's last caps event, re-encoded without Refusal;
// nil when the runner has not reported one. Refusal is the runner's own sentence, kept for
// placement: the console reads Reason and the numbers beside it and words them itself.
func macOSVMView(caps runnerwire.Caps, ok bool) json.RawMessage {
	if !ok || caps.MacOSVM == nil {
		return nil
	}
	view := *caps.MacOSVM
	view.Refusal = ""
	b, err := json.Marshal(view)
	if err != nil {
		return nil
	}
	return b
}

// runnerNetPolView is the NetworkPolicy verdict and check time of one caps read, as runnerNetPolCheck takes
// them; empty and nil when ok is false or the caps carry none to take. A check time it dropped as ahead of
// this server's clock leaves the verdict with no time.
func runnerNetPolView(caps runnerwire.Caps, ok bool, now time.Time) (string, *time.Time) {
	if !ok {
		return "", nil
	}
	check, taken := runnerNetPolCheck(caps, now)
	if !taken {
		return "", nil
	}
	if check.At.IsZero() {
		return check.Verdict, nil
	}
	return check.Verdict, &check.At
}

// runnerLastCaps is the runner's last caps event as this process holds it, read like runnerReportedCaps.
func (s *Server) runnerLastCaps(id uuid.UUID) (runnerwire.Caps, bool) {
	return s.runnerCapsWithin(context.Background(), id)
}

// runnerCapsWithin is runnerLastCaps with a read from the replica holding the session also ended by ctx.
func (s *Server) runnerCapsWithin(ctx context.Context, id uuid.UUID) (runnerwire.Caps, bool) {
	s.runnerStreams.subsMu.Lock()
	ep, ok := s.runnerStreams.subs[id]
	s.runnerStreams.subsMu.Unlock()
	if !ok {
		return runnerwire.Caps{}, false
	}
	return ep.sub.CapsContext(ctx)
}

// runnerReportedCaps is the runner's last caps event as this process holds it. It reads the endpoint
// map and never creates one (runnerEndpoint would): a runner that has not connected here reports nothing.
func (s *Server) runnerReportedCaps(id uuid.UUID) (*types.RunnerCapacity, []types.ConfinementClass, []string) {
	return reportedCaps(s.runnerLastCaps(id))
}

// reportedCaps is the capacity, classes and roots of one caps read; nothing when ok is false.
func reportedCaps(caps runnerwire.Caps, ok bool) (*types.RunnerCapacity, []types.ConfinementClass, []string) {
	if !ok {
		return nil, nil, nil
	}
	var capacity *types.RunnerCapacity
	if caps.CPUMillisMax > 0 && caps.MemoryMiBMax > 0 {
		capacity = &types.RunnerCapacity{CPUMillisMax: caps.CPUMillisMax, MemoryMiBMax: caps.MemoryMiBMax}
	}
	return capacity, slices.Clone(caps.Support.Classes), slices.Clone(caps.AllowedRoots)
}

const (
	fingerprintHead = 8
	fingerprintTail = 4
)

func abbreviateFingerprint(fp string) (string, bool) {
	if len(fp) <= fingerprintHead+fingerprintTail {
		return fp, false
	}
	return fp[:fingerprintHead] + "…" + fp[len(fp)-fingerprintTail:], true
}

// A runners page reads its rows' capabilities under one shared budget with a bounded number in flight, so
// holders that answer slowly cost the page at most the budget: past it a row keeps its stored fields and
// shows no reported ones.
var (
	runnerCapsPageBudget  = 5 * time.Second
	runnerCapsPageWorkers = 8
)

// runnerViewsOf renders rows in order under the page's capability budget.
func (s *Server) runnerViewsOf(ctx context.Context, rows []types.Runner, used map[string]types.RunnerTally, admin bool) []types.RunnerView {
	ctx, cancel := context.WithTimeout(ctx, runnerCapsPageBudget)
	defer cancel()
	out := make([]types.RunnerView, len(rows))
	slots := make(chan struct{}, max(1, runnerCapsPageWorkers))
	var wg sync.WaitGroup
	for i, row := range rows {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			// A panic in one row's read costs that row its reported fields, never the process.
			defer func() {
				if rec := recover(); rec != nil {
					slog.ErrorContext(ctx, "wardynd: runner view panicked", slog.String("runner_id", row.ID.String()), slog.Any("panic", rec))
					out[i] = types.RunnerView{ID: row.ID, Name: row.Name, State: row.State, MintedBy: row.MintedBy,
						Kind: types.RunnerKindSelfHosted, Version: row.Version, CreatedAt: row.CreatedAt, Limits: row.Limits}
				}
			}()
			out[i] = s.runnerView(ctx, row, used[row.ID.String()], admin)
		}()
	}
	wg.Wait()
	return out
}

// runnerViews is rows as views, each with its limits and usage.
func (s *Server) runnerViews(w http.ResponseWriter, r *http.Request, rs store.RunnerInventoryStore, rows []types.Runner, admin bool) ([]types.RunnerView, bool) {
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	used, err := rs.RunnerUsage(r.Context(), ids, nil, uuid.Nil)
	if err != nil {
		writeServerError(w, r, "read runner usage", err)
		return nil, false
	}
	pools, err := rs.RunnerPoolsOf(r.Context(), ids)
	if err != nil {
		writeServerError(w, r, "list runner pool memberships", err)
		return nil, false
	}
	labels, err := s.runnerLabelsOf(r.Context(), ids)
	if err != nil {
		writeServerError(w, r, "read runner labels", err)
		return nil, false
	}
	drains, err := s.runnerDrainsOf(r.Context(), ids)
	if err != nil {
		writeServerError(w, r, "read runner drains", err)
		return nil, false
	}
	out := s.runnerViewsOf(r.Context(), rows, used, admin)
	emails := map[string]string{}
	// A name is a courtesy: a failed lookup leaves the opaque subject, never fails the read.
	emailOf := func(principal string) string {
		email, seen := emails[principal]
		if !seen {
			email, _ = s.principalEmail(r.Context(), principal)
			emails[principal] = email
		}
		return email
	}
	for i, row := range rows {
		out[i].Pools = append([]types.RunnerPoolRef{}, pools[row.ID]...)
		applyRunnerLabels(&out[i], labels[row.ID], admin)
		if d := drains[row.ID]; d != nil {
			shown := *d
			if !admin {
				shown.CreatedBy = ""
			}
			out[i].Drain = &shown
		}
		if admin {
			continue
		}
		if row.MintedBy != "" && row.MintedBy != row.Owner {
			out[i].MintedByEmail = emailOf(row.MintedBy)
		}
		if row.RevokedBy != "" {
			out[i].RevokedByEmail = emailOf(row.RevokedBy)
		}
	}
	return out, true
}

// handleListRunners is GET /api/v1/runners?state=active|revoked|all&limit=&offset= (default active):
// every person's runners, the owner named, newest first. Active is unclaimed and claimed.
func (s *Server) handleListRunners(w http.ResponseWriter, r *http.Request) {
	rs, ok := s.runnerInventoryStore(w)
	if !ok {
		return
	}
	filter := types.RunnerFilter(r.URL.Query().Get("state"))
	switch filter {
	case "":
		filter = types.RunnerFilterActive
	case types.RunnerFilterActive, types.RunnerFilterRevoked, types.RunnerFilterAll:
	default:
		writeErrorReason(w, http.StatusBadRequest, reasonRunnerFilterInvalid, "state must be active, revoked or all")
		return
	}
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	rows, truncated, err := pagedItems(page, func(p store.Page) ([]types.Runner, error) {
		return rs.ListRunnersPage(r.Context(), filter, s.cfg.Now().UTC(), p)
	}, nil)
	if err != nil {
		writeServerError(w, r, "list runners", err)
		return
	}
	views, ok := s.runnerViews(w, r, rs, rows, true)
	if !ok {
		return
	}
	if truncated {
		w.Header().Set("X-Wardyn-Truncated", "true")
	}
	writeJSON(w, http.StatusOK, views)
}

// handleGetRunner is GET /api/v1/runners/{id}, revoked included.
func (s *Server) handleGetRunner(w http.ResponseWriter, r *http.Request) {
	s.getRunnerView(w, r, "", true)
}

// myRunnerRevokedShown is how long a runner someone else revoked stays on its owner's list, so the
// owner learns it happened.
const myRunnerRevokedShown = 7 * 24 * time.Hour

// handleListMyRunners is GET /api/v1/me/runners?limit=&offset=: the caller's own unclaimed and claimed
// runners, and any a different person revoked in the last week, newest first. The page is
// defaultListLimit rows unless asked for more (at most maxListLimit); X-Wardyn-Truncated says another
// page exists.
func (s *Server) handleListMyRunners(w http.ResponseWriter, r *http.Request) {
	if !s.requireRunnersEnabled(w, r) {
		return
	}
	owner, ok := s.runnerOwnerForRead(w, r)
	if !ok {
		return
	}
	rs, ok := s.runnerInventoryStore(w)
	if !ok {
		return
	}
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	rows, truncated, err := pagedItems(page, func(p store.Page) ([]types.Runner, error) {
		return rs.ListVisibleRunnersByOwner(r.Context(), owner, s.cfg.Now().UTC(), myRunnerRevokedShown, p)
	}, nil)
	if err != nil {
		writeServerError(w, r, "list my runners", err)
		return
	}
	if views, ok := s.runnerViews(w, r, rs, rows, false); ok {
		if truncated {
			w.Header().Set("X-Wardyn-Truncated", "true")
		}
		writeJSON(w, http.StatusOK, views)
	}
}

// handleGetMyRunner is GET /api/v1/me/runners/{id}. Another person's runner, a revoked one and an
// absent id answer alike.
func (s *Server) handleGetMyRunner(w http.ResponseWriter, r *http.Request) {
	if !s.requireRunnersEnabled(w, r) {
		return
	}
	owner, ok := s.runnerOwnerForRead(w, r)
	if !ok {
		return
	}
	s.getRunnerView(w, r, owner, false)
}

// getRunnerView serves one runner, with its last offline summary and relay status. A non-empty owner
// confines it to that person's own live runners.
func (s *Server) getRunnerView(w http.ResponseWriter, r *http.Request, owner string, admin bool) {
	rs, ok := s.runnerInventoryStore(w)
	if !ok {
		return
	}
	id, ok := parseIDParam(w, r, "id", "runner")
	if !ok {
		return
	}
	row, err := rs.GetRunner(r.Context(), id)
	if err == nil && (runnerLapsed(row, s.cfg.Now().UTC()) || (!admin && (row.Owner != owner || row.State == types.RunnerRevoked))) {
		err = store.ErrNotFound
	}
	if notFoundIf(w, err, "runner", reasonRunnerNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "read runner", err)
		return
	}
	views, ok := s.runnerViews(w, r, rs, []types.Runner{row}, admin)
	if !ok {
		return
	}
	if hs, ok := s.cfg.Store.(runnerHealthStore); ok {
		views[0].OfflineSummary, views[0].RelayStatus, err = hs.RunnerHealth(r.Context(), id)
		if err != nil {
			writeServerError(w, r, "read runner health", err)
			return
		}
	}
	if ps, ok := s.cfg.Store.(parkedExitStore); ok {
		if views[0].ParkedExits, err = ps.ParkedRunnerExits(r.Context(), id); err != nil {
			writeServerError(w, r, "read parked runner exits", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, views[0])
}

// runnerOwnerForRead is the person whose own runners a /me read shows.
func (s *Server) runnerOwnerForRead(w http.ResponseWriter, r *http.Request) (string, bool) {
	return s.runnerSessionOwner(w, r, reasonRunnerSessionRequired, "sign in under your own account to see your runners")
}
