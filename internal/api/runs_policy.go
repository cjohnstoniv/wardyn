// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// Pagination defaults for the public list endpoints. defaultListLimit is what an
// unparameterised caller (every existing SDK/CLI/UI list call) gets; maxListLimit
// hard-caps a client-supplied ?limit so a long-lived daemon's /runs, the Fleet
// view, and the compose healthcheck can never pull down an unbounded payload
// . A ?limit of 0 or above the max clamps to the max — never to
// "unbounded", which only internal store callers get.
const (
	defaultListLimit = 200
	maxListLimit     = 1000
)

// parseListPage reads ?limit=&offset= into a store.Page. An absent ?limit uses
// defaultLimit (each endpoint supplies its own — the list endpoints use
// defaultListLimit, the audit trail keeps its historical caps); a present one is
// hard-capped at maxListLimit. It writes a 400 and returns ok=false on a
// malformed value; callers must return immediately when ok is false.
func parseListPage(w http.ResponseWriter, r *http.Request, defaultLimit int) (store.Page, bool) {
	limit := defaultLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeErrorReason(w, http.StatusBadRequest, reasonInvalidLimitParam, "invalid limit")
			return store.Page{}, false
		}
		limit = n
	}
	if limit <= 0 || limit > maxListLimit {
		limit = maxListLimit
	}
	offset := 0
	if v := r.URL.Query().Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeErrorReason(w, http.StatusBadRequest, reasonInvalidOffsetParam, "invalid offset")
			return store.Page{}, false
		}
		offset = n
	}
	return store.Page{Limit: limit, Offset: offset}, true
}

// pageWindow returns items[offset : offset+limit] (clamped) and whether the full
// slice extended past that window. It is the fetch-all fallback path (test fakes
// and the approvals lister, which is not a store.Pager) — the store already
// applies LIMIT/OFFSET on the pager path.
func pageWindow[T any](items []T, offset, limit int) ([]T, bool) {
	if offset >= len(items) {
		return []T{}, false
	}
	end := offset + limit
	if end >= len(items) {
		return items[offset:], false
	}
	return items[offset:end], true
}

// pagedItems fetches one page of a list via pageFn (DB-side window, when the
// store implements the scoped pager) or allFn (fetch-all + in-Go window via
// pageWindow), returning the page and whether a further page exists. This is
// servePage's fetch half, factored out for callers (#657: /secrets,
// /integrations, /me/capabilities) whose response wraps the list in a larger
// JSON object rather than serving it as the bare page servePage writes.
func pagedItems[T any](page store.Page, pageFn func(store.Page) ([]T, error), allFn func() ([]T, error)) ([]T, bool, error) {
	if pageFn != nil {
		got, err := pageFn(store.Page{Limit: page.Limit + 1, Offset: page.Offset, Newest: page.Newest})
		if err != nil {
			return nil, false, err
		}
		truncated := len(got) > page.Limit
		if truncated {
			got = got[:page.Limit]
		}
		return got, truncated, nil
	}
	got, err := allFn()
	if err != nil {
		return nil, false, err
	}
	items, truncated := pageWindow(got, page.Offset, page.Limit)
	return items, truncated, nil
}

// servePage writes one page of a list endpoint. When pageFn is non-nil (the
// store implements store.Pager — production PG) it fetches page.Limit+1 rows at
// the DB so truncation is exact and the payload is bounded there; otherwise it
// falls back to allFn (fetch-all) + in-Go windowing for test doubles and the
// approvals lister, which is not a store.Pager. X-Wardyn-Truncated is set when a
// further page exists.
// r is carried for ONE reason: the 5xx path writes through writeServerError, so
// the driver text an unreachable store puts in err goes to the log (with the
// method and path an operator needs) instead of into the body of a read a
// MEMBER can reach — this one helper is the paged chokepoint for /runs,
// /approvals, /audit, /policies and /workspaces alike.
//
// Which is exactly why the message is the route-NEUTRAL "list" and not
// "list runs": five different nouns page through here, and telling a member
// whose workspace list failed that listing RUNS broke is a sentence about a
// route they did not call. A caller that wants a noun in its 500 owns its own
// writeServerError at its own site.
func servePage[T any](w http.ResponseWriter, r *http.Request, page store.Page, pageFn func(store.Page) ([]T, error), allFn func() ([]T, error)) {
	items, truncated, err := pagedItems(page, pageFn, allFn)
	if err != nil {
		writeServerError(w, r, "list", err)
		return
	}
	if truncated {
		w.Header().Set("X-Wardyn-Truncated", "true")
	}
	writeJSON(w, http.StatusOK, items)
}

// handleListRuns returns runs in reverse creation order, paginated by
// ?limit=&offset= (see parseListPage). A member sees only runs they created, and
// those of the service identities they sponsor (store.RunsByCreatorPager); an admin — and a security admin — sees every run.
//
// isSecurityOperator, not isOperator: an approval or an audit line names a run
// id, and a tier that can decide the one but cannot see the other is doing
// incident response through a keyhole. LISTING a run is not REACHING it: the
// attach lanes (ticket, UI gateway, SSH gateway) all still require
// oidc.RoleAdmin, so this widens visibility and nothing else.
func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	// #1197 L1a: any opt-in landing-page param (view/owner/status/
	// ended_within/ended_after/include_killed/workspace/q) branches to the filtered path
	// below; NONE present keeps this function's pre-#1197 body byte-identical
	// (runs_list_filter.go's own doc), so every existing caller that sends no
	// such param — the Recordings pager, the CLI, the SDK, `wardyn run --wait` —
	// is unaffected.
	if hasRunsListFilterParams(r.URL.Query()) {
		s.handleListRunsFiltered(w, r, page)
		return
	}
	if !s.isSecurityOperator(r.Context()) {
		creatorPager, capable := s.cfg.Store.(store.RunsByCreatorPager)
		if !capable {
			// Fail CLOSED (never fall back to the unscoped admin listing below —
			// that would serve every run to a member): a store that cannot scope
			// by creator cannot safely answer this request at all.
			writeErrorReason(w, http.StatusInternalServerError, reasonListingUnscopedBackend, "run listing is not scoped for members on this store backend")
			return
		}
		principal := principalFromRequest(r)
		// A sponsor also reads the runs of the service identities they sponsor (F3), on the filtered path
		// too (runs_list_filter.go). A store that cannot widen the list, and a portal's delegated token,
		// list the caller's own runs only: never more.
		// The console path is unscoped by unit (nil scope). An issuer portal's list is limited, in SQL before
		// the page limit, to the units under its pin (portal_pin.go).
		pin, refused := s.portalPinOf(r.Context())
		if refused.write(s, w, r) {
			return
		}
		scope := pin.scope()
		listByCreator := func(ctx context.Context, who string, p store.Page) ([]types.AgentRun, error) {
			return creatorPager.ListRunsPageByCreator(ctx, who, p, scope)
		}
		if sp, ok := s.cfg.Store.(store.RunsByCreatorOrSponsorPager); ok && !delegatedRequest(r.Context()) {
			listByCreator = sp.ListRunsPageByCreatorOrSponsor
		}
		servePage(w, r, page, func(p store.Page) ([]types.AgentRun, error) {
			runs, err := listByCreator(r.Context(), principal, p)
			if err != nil {
				return nil, err
			}
			s.projectRecordingMeta(r, runs)
			s.projectStatusDetailFor(r, runs)
			s.projectRunnerFacts(r, runs)
			redactRunRepos(runs)
			projectPauseState(runs)
			return runs, nil
		}, nil)
		return
	}
	var pageFn func(store.Page) ([]types.AgentRun, error)
	if pg, ok := s.cfg.Store.(store.Pager); ok {
		pageFn = func(p store.Page) ([]types.AgentRun, error) {
			runs, err := pg.ListRunsPage(r.Context(), p)
			if err != nil {
				return nil, err
			}
			s.projectRecordingMeta(r, runs)
			s.projectStatusDetailFor(r, runs)
			s.projectRunnerFacts(r, runs)
			redactRunRepos(runs)
			projectPauseState(runs)
			return runs, nil
		}
	}
	servePage(w, r, page, pageFn, func() ([]types.AgentRun, error) {
		runs, err := s.cfg.Store.ListRuns(r.Context())
		if err != nil {
			return nil, err
		}
		s.projectRecordingMeta(r, runs)
		s.projectStatusDetailFor(r, runs)
		s.projectRunnerFacts(r, runs)
		redactRunRepos(runs)
		projectPauseState(runs)
		return runs, nil
	})
}

// handleGetRun returns one run by id. Owner, admin or the sponsor of the service
// identity that created it (ownsRunOrSponsorOrAdmin): a member reading a run they
// did not create gets the same 404 a missing run would.
func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	run, ok := s.getRunForAccess(w, r, id, s.ownsRunOrSponsorOrAdmin)
	if !ok {
		return
	}
	// Same server-side projection handleListRuns applies per page —
	// a single run's own detail read must agree with what the list showed.
	// The recording fields are always filled here: a default read that said
	// has_recording false for a stored recording read as a lost one (#3705).
	stored := run // the window's prep check reads the stored status_detail, which the projection blanks
	runs := []types.AgentRun{run}
	s.fillRecordingMeta(r.Context(), runs)
	s.projectStatusDetailFor(r, runs)
	s.projectQueueLimit(r, &runs[0]) // this route alone: a list, even of one row, never pays for it
	s.projectRunnerFacts(r, runs)
	redactRunRepos(runs)
	run = runs[0]
	run.PolicyReadback = s.runPolicyReadback(r.Context(), run.ID)
	// A local run's runner was named by projectRunnerFacts; a remote-hosted runner's name is read here.
	if run.RunnerName == "" {
		run.RunnerName = s.runnerNameOf(r.Context(), run)
	}
	// ui_apps is a READ-ONLY denormalization of the run's EFFECTIVE policy onto
	// the run payload — the console's UI-apps lane needs it, and the run row
	// cannot answer it (agent_runs carries policy_id only, and an inline or
	// default policy has no row to fetch). Resolved from the same
	// run.policy.resolve envelope the UI gateway itself trusts. A store
	// failure is logged and the field omitted rather than failing the whole run
	// read: every other field is already loaded and correct, and a missing
	// ui_apps renders the lane's "no apps declared" state, which is the
	// closed direction.
	apps, err := s.effectiveUIApps(r.Context(), id)
	if err != nil {
		slog.ErrorContext(r.Context(), "wardynd: effective ui_apps lookup failed", "run_id", id, "err", err)
	}
	providerName, providerDeleted := s.runModelProviderFacts(r.Context(), run)
	body := struct {
		types.AgentRun
		UIApps               []types.UIApp `json:"ui_apps,omitempty"`
		UserTypeName         string        `json:"user_type_name,omitempty"`
		ModelProviderName    string        `json:"model_provider_name,omitempty"`
		ModelProviderDeleted bool          `json:"model_provider_deleted,omitempty"`
		CreatedViaName       string        `json:"created_via_name,omitempty"`
		// RunnerPoolName is the name of the pool the run was admitted into, read at request time: a pool is
		// renamed, and a deleted one keeps its row.
		RunnerPoolName string `json:"runner_pool_name,omitempty"`
		// KeptUntil (#1320) is when an ended run's files are torn down. A
		// projection for display only, never a field of types.AgentRun.
		KeptUntil *time.Time `json:"kept_until,omitempty"`
		// Policy (deny-f2) is the policy the run was launched under and how to ask
		// for a change to it: the run's leaf profile, else the deployment's
		// policy_help, else absent. Read after getRunForInspectOrStop, so a hidden run
		// never reaches it.
		Policy *policyref.Ref `json:"policy,omitempty"`
		// Sync lists the wardyn-sync sessions open now (sync.open), from the
		// gateway's live per-run sync budget; always present, empty when none.
		Sync runSyncView `json:"sync"`
		// ComputerFolder is the run's folder from the person's computer, held by their runner, and
		// its passes (run_computer_folder.go); absent on every other run.
		ComputerFolder *computerFolderRunView `json:"computer_folder,omitempty"`
		// Agents (#1987) is every agent of a background run with several, the run's own
		// first, each with its own task; absent on every other run.
		Agents []runDetailAgent `json:"agents,omitempty"`
		// ModelAllowlists (#3374) is the model allowlist each local model provider handed the run's proxy at
		// its latest dispatch, {provider id: models}: what the run is held to, whatever the provider lists now.
		ModelAllowlists map[string][]string `json:"model_allowlists,omitempty"`
		// AllowedModels is the governed allowed-models list the run's proxy was handed at dispatch and the
		// profile that set it (run_allowed_models.go); absent when no limit binds the run.
		AllowedModels *client.RunAllowedModels `json:"allowed_models,omitempty"`
		// MacOS is a macOS VM run's desktop as its Mac offers it (run_macos_view.go); absent on every other run.
		MacOS *runMacOSView `json:"macos,omitempty"`
		// BackgroundWatch is whether this caller may watch a running background macOS VM run's desktop, and
		// if not why (run_background_watch.go); absent on every other run. Beside macos, which an offline
		// runner leaves absent.
		BackgroundWatch *backgroundWatchView `json:"background_watch,omitempty"`
		// MacWindow is whether this caller may open a window onto a live macOS VM run on its own Mac, and if not
		// why (run_mac_window.go); absent on every other run.
		MacWindow *macWindowView `json:"mac_window,omitempty"`
		// LocalWindow is whether a window is open onto a live Linux VM run, for its owner (run_local_window.go).
		LocalWindow *localWindowView `json:"local_window,omitempty"`
		// MacOSPreparing is true while an interactive macOS VM run's setup (repo clone, harness setup) runs
		// (macOSPrepRunning); absent on every other run, and once it is done.
		MacOSPreparing bool `json:"macos_preparing,omitempty"`
		// MacOSDisk is where a macOS VM run's disk stands on its Mac at the run's end (run_macos_disk.go);
		// absent on every other run.
		MacOSDisk *runMacOSDiskView `json:"macos_disk,omitempty"`
		// WallPreset is the wall preset the run was launched with, never its spec (runWallPresetView).
		WallPreset *client.RunWallPreset `json:"wall_preset,omitempty"`
		// Machine is the kept machine the run kept or resumed, read now (run_kept_machine.go); absent on
		// every other run.
		Machine *runMachineView `json:"machine,omitempty"`
		// KeptCopyOut is true when this caller may copy work out of this kept run now (run_kept_copy_out.go): its
		// owner, on a Kubernetes runner that lost it to an outage, before its end. Absent on every other run.
		KeptCopyOut bool `json:"kept_copy_out,omitempty"`
		// DesktopWatermark is who is viewing and whether the organisation requires the watermark; a desktop run only.
		DesktopWatermark *desktopWatermarkView `json:"desktop_watermark,omitempty"`
		// AgentConfigLoad is each drive the run asked agent config of and what the sandbox reported (run_agent_config_status.go).
		AgentConfigLoad []client.RunAgentConfigLoad `json:"agent_config_load,omitempty"`
		// Adoption is an adopted run's pod: where it stands and what the platform's pod must carry (run_pod_adoption.go).
		// Never the ticket or its hash; absent on every other run.
		Adoption *client.RunAdoption `json:"adoption,omitempty"`
	}{
		AgentRun: run, UIApps: apps, UserTypeName: s.runUserTypeName(r, run.UserType),
		ModelProviderName: providerName, ModelProviderDeleted: providerDeleted,
		CreatedViaName:   s.runCreatedViaName(r.Context(), run),
		RunnerPoolName:   s.runPoolName(r.Context(), run),
		KeptUntil:        s.endedRunKeptUntil(run),
		Policy:           s.runPolicyRef(r.Context(), run),
		Sync:             s.runSyncViewFor(r.Context(), run.ID),
		ComputerFolder:   s.computerFolderRunView(r.Context(), run.ID),
		Agents:           s.runDetailAgents(r.Context(), run),
		ModelAllowlists:  s.runModelAllowlists(r.Context(), run.ID),
		AllowedModels:    s.runAllowedModels(r.Context(), run.ID),
		MacOS:            s.runMacOSView(run),
		BackgroundWatch:  s.backgroundWatchViewFor(r.Context(), run, principalFromRequest(r)),
		MacWindow:        s.macWindowViewFor(r.Context(), stored, s.macWindowAuthorityOf(r)),
		LocalWindow:      s.localWindowViewFor(r.Context(), stored, s.macWindowAuthorityOf(r)),
		MacOSPreparing:   macOSPrepRunning(stored),
		MacOSDisk:        s.runMacOSDiskView(r.Context(), run),
		WallPreset:       s.runWallPresetViewLabelled(r, run),
		Machine:          s.runMachineOf(r.Context(), run),
		KeptCopyOut:      s.keptCopyOutOpen(r.Context(), run, principalFromRequest(r)),
		DesktopWatermark: s.runDesktopWatermark(r, run),
		AgentConfigLoad:  s.runAgentConfigLoad(r.Context(), run.ID),
		Adoption:         s.runAdoptionOf(r.Context(), run),
	}
	// Last: every helper above reads the stored state, which stays RUNNING for a paused run.
	body.AgentRun.State = wireRunState(run)
	writeJSON(w, http.StatusOK, body)
}

// endedRunKeptUntil is when a run its own end stopped, and kept, is torn down:
// only a RUNNING run still marked ended, under a grace that keeps files at all.
// A run that was stopped at its end, killed, revived or lost to a reboot has no
// such date, and the grace itself is never sent. The date is keptUntil's, the
// one the run.ended row records.
func (s *Server) endedRunKeptUntil(run types.AgentRun) *time.Time {
	if run.State != types.RunRunning || run.LostReason != types.LostEnded || run.LostAt == nil || s.cfg.EndedRunGrace <= 0 {
		return nil
	}
	until, ok := s.keptUntil(run)
	if !ok {
		return nil
	}
	return &until
}

// runModelProviderFacts names the model provider a run chose and says whether
// it is gone (#996), so the run page never guesses "(removed)" from a list the
// viewer may not be able to see: the setup status lists only what the viewer's
// own agents use. The row freezes the id alone, so:
//
//   - the provider is still in the site config: its live name, deleted=false;
//   - it is not: deleted=true, with the name the run.create snapshot froze
//     (empty when that row carries none, and the page then shows the id);
//   - the site config could not be read: nothing, so nothing is claimed.
func (s *Server) runModelProviderFacts(ctx context.Context, run types.AgentRun) (name string, deleted bool) {
	if run.ModelProviderID == "" || s.cfg.Store == nil {
		return "", false
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		slog.WarnContext(ctx, "api: could not read the site config for the run's model provider", "run_id", run.ID, "error", err)
		return "", false
	}
	if p, ok := modelProviderByID(sc.ModelProviders, run.ModelProviderID); ok {
		return p.Name, false
	}
	events, err := s.cfg.Store.QueryAuditEvents(ctx, run.ID, effectivePolicyAuditScan)
	if err != nil {
		return "", true
	}
	for _, ev := range events {
		if canonicalAction(ev.Action) != "run.create" || ev.Outcome != "success" {
			continue
		}
		var data struct {
			ModelProvider struct {
				Name string `json:"name"`
			} `json:"model_provider"`
		}
		if json.Unmarshal(ev.Data, &data) == nil && data.ModelProvider.Name != "" {
			return data.ModelProvider.Name, true
		}
	}
	return "", true
}

// runUserTypeName is the display name of the type a run was launched as, for
// the run page's "Ran as {type}". It rides the run read because GET /user-types
// is securityOps: a user-tier caller (or an admin in the user view) reading
// their own run could not resolve the id themselves. Empty for a run with no
// type, or a type since deleted — the page then shows nothing, never the id.
func (s *Server) runUserTypeName(r *http.Request, id string) string {
	if id == "" || s.cfg.Store == nil {
		return ""
	}
	t, err := s.cfg.Store.GetUserType(r.Context(), id)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.WarnContext(r.Context(), "api: could not read the run's user type", "user_type", id, "error", err)
		}
		return ""
	}
	return t.Name
}

// runCreatedViaName is the display name of the portal that launched a run, for
// the run page's "Launched via {portal}" (#1234). It rides the run read because
// the portal registry's list route is security-operator only, so a member
// reading their own run could not resolve created_via themselves. A revoked
// portal is a soft delete, so its name still resolves. Empty for a run nobody
// delegated, a portal the registry no longer holds, or a registry that cannot
// be read; the page then says "Launched via a portal". Only the name leaves
// the registry row.
func (s *Server) runCreatedViaName(ctx context.Context, run types.AgentRun) string {
	if run.CreatedVia == nil {
		return ""
	}
	ds, ok := s.cfg.Store.(store.DelegateStore)
	if !ok {
		return ""
	}
	list, err := ds.ListDelegates(ctx)
	if err != nil {
		slog.WarnContext(ctx, "api: could not read the portal registry for the run's created_via", "run_id", run.ID, "error", err)
		return ""
	}
	for _, d := range list {
		if d.ID == *run.CreatedVia {
			return d.Name
		}
	}
	return ""
}

// effectivePolicyAuditScan bounds how many of a run's earliest audit events are
// scanned for its run.create row, and, on a store without filtered reads, for
// its policy rows (runEffectivePolicy). Dispatch writes those before the
// sandbox exists, so they are among a run's first events; the bound keeps a
// long-lived run's audit tail out of the query.
const effectivePolicyAuditScan = 200

// effectiveUIApps returns the ui_apps of the run's EFFECTIVE policy — the
// authorization envelope dispatch recorded as run.policy.resolve
// (runs_dispatch.go; canonicalAction also accepts a run dispatched before
// 0.8, run.policy.effective — audit_legacy.go), which is the ONLY post-hoc
// source of a run's real spec: agent_runs.policy_id has no spec column,
// run_policies.spec is overwritten in place, and an inline/default policy has
// no stored row at all. Resolving through policy_id instead would hand a run
// created with an INLINE policy the DEFAULT policy's apps — a widening this
// must never do.
//
// A revived run's apps are its current policy generation's (runEffectivePolicy).
// A run with no such event (never dispatched, or the audit store unavailable)
// yields no apps, so every caller fails closed on it.
func (s *Server) effectiveUIApps(ctx context.Context, runID uuid.UUID) ([]types.UIApp, error) {
	envelope, _, _, err := s.runEffectivePolicy(ctx, runID)
	if err != nil {
		return nil, err
	}
	return envelope.UIApps, nil
}

// latestPolicyResolve is the run's last decodable run.policy.resolve envelope among events, and when
// it was written: the policy dispatch recorded. It never reads a run.policy.generation row, whose
// policy applies only while agent_runs says that generation is current (runEffectivePolicy).
// dispatchRun writes one resolve per run, behind claimDispatch, so last-wins only keeps the read
// defined if a second ever lands. ok=false when there is none, and every caller fails closed on it.
func latestPolicyResolve(events []types.AuditEvent) (envelope effectivePolicyDatum, at time.Time, ok bool) {
	for _, ev := range events {
		if canonicalAction(ev.Action) != "run.policy.resolve" || len(ev.Data) == 0 {
			continue
		}
		var d effectivePolicyDatum
		if json.Unmarshal(ev.Data, &d) != nil {
			continue
		}
		envelope, at, ok = d, ev.Time, true
	}
	return envelope, at, ok
}

// resolvePolicy returns the spec + policy id to attach. When policyID is nil it
// returns the caller's own CEILING with a nil id (no stored row is involved).
//
// ceiling ARRIVES as a parameter rather than being resolved here, and that is
// the whole reason it exists: resolving it here would hand back
// Config.DefaultPolicy unconditionally — the DEPLOYMENT's ceiling, not
// necessarily this principal's. A member under a governance profile who
// authors no policy at all has to get THEIR ceiling, and "no policy authored"
// is the most-travelled create path there is, so leaving it on the site-wide
// spec would make the feature optional in practice. For an UNASSIGNED
// principal the ceiling IS DefaultPolicy, so this is byte-for-byte today for
// them.
//
// The stored branch is deliberately untouched here: a stored row is
// admin-authored content, and bounding it to the caller's ceiling needs the
// full member pipeline rather than a spec swap — that is resolveRunPolicy's
// job.
func (s *Server) resolvePolicy(ctx context.Context, policyID *uuid.UUID, ceiling governanceCeiling) (types.RunPolicySpec, *uuid.UUID, policyOrigin, error) {
	// Clone before handing the spec out. The ceiling is either cfg.DefaultPolicy
	// — a process-global shared by every run — or a freshly-read profile row; a
	// shallow struct copy of either still shares its slice backing arrays, so a
	// caller's `append` to AllowedDomains (unionAllowedDomains, the
	// SCM/workspace egress unions) wrote into the global's spare capacity — two
	// concurrent create-runs then raced the same element, one run's egress domain
	// replacing another's in the allowlist passed to its proxy sidecar, and any
	// in-place edit (e.g. the preflight dry-run's grant filter) leaked into every
	// subsequent run. Cloning at this single seam fixes every caller at once.
	if policyID == nil {
		spec := ceiling.Spec.Clone()
		clampStoredFileSize(&spec, "the governance profile ceiling")
		// A ceiling's azure_devops_capabilities is a bound, not a grant: handed
		// to a member as their spec it would replace the row's default_profile
		// with the widest list they may choose. Only a choice the member (or a
		// selected row) made is honoured. Its github_capabilities stays: nothing
		// on GitHub reads that list as a grant, so the run carrying it only
		// narrows the run (pushes withheld without code_write, the GitHub CLI
		// kept to the list), which is the profile's wall for the member.
		if !s.runUngoverned(ctx) {
			spec.AzureDevOpsCapabilities = nil
		}
		origin := policyOrigin{kind: policyKindDefault}
		if ceiling.Unit != nil {
			origin = policyOrigin{kind: policyKindUnit, name: ceiling.Unit.Name}
		}
		return spec, nil, origin, nil
	}
	p, err := s.cfg.Store.GetPolicy(ctx, *policyID)
	if err != nil {
		return types.RunPolicySpec{}, nil, policyOrigin{}, err
	}
	pid := p.ID
	spec := p.Spec.Clone()
	clampStoredFileSize(&spec, "stored policy "+p.ID.String())
	return spec, &pid, policyOrigin{kind: policyKindStored, name: p.Name, updatedAt: &p.UpdatedAt}, nil
}

// bestClass returns the strongest class a runner declares (slice is
// strongest-last per the Capabilities contract), or "" if none.
func bestClass(classes []types.ConfinementClass) types.ConfinementClass {
	best := types.ConfinementClass("")
	for _, c := range classes {
		if c.Rank() > best.Rank() {
			best = c
		}
	}
	return best
}

// strongestAdvertisedAtOrAbove is the DEFAULT confinement rule: the
// strongest advertised class that meets floor — MEMBERSHIP, not rank (a
// Kata-only host advertises [CC1, CC3], no CC2, so a rank check could pick a
// class the runner never declared). It reduces to bestClass over the
// membership-filtered subset rather than a second "strongest of a set"
// implementation.
//
// Falls back to floor UNCHANGED when nothing advertised meets it (including an
// empty/nil classes) — never "" — so a caller that follows this with its own
// runner-capability membership check (resolveEnforcedConfinement) still fails
// closed exactly as an unenforceable floor did before this rule existed,
// instead of silently dispatching an unenforceable class.
func strongestAdvertisedAtOrAbove(classes []types.ConfinementClass, floor types.ConfinementClass) types.ConfinementClass {
	var eligible []types.ConfinementClass
	for _, c := range classes {
		if confinementGE(c, floor) {
			eligible = append(eligible, c)
		}
	}
	if best := bestClass(eligible); best != "" {
		return best
	}
	return floor
}

// defaultBarrier is the class an untouched launch gets: the organisation's default when it is at or
// above the floor and offered, else today's rule (strongestAdvertisedAtOrAbove). offered is the set
// the run's placement can enforce, so a default the placement cannot honour never wins.
func defaultBarrier(offered []types.ConfinementClass, floor, org types.ConfinementClass) (types.ConfinementClass, runnerpool.BarrierDefaultSource) {
	if org != "" && confinementGE(org, floor) && slices.Contains(offered, org) {
		return org, runnerpool.BarrierDefaultOrganisation
	}
	return strongestAdvertisedAtOrAbove(offered, floor), runnerpool.BarrierDefaultServer
}

// classesOrNone renders an advertised confinement set for error messages, or
// "none" when the runner advertises no class.
func classesOrNone(classes []types.ConfinementClass) string {
	if len(classes) == 0 {
		return "none"
	}
	parts := make([]string, len(classes))
	for i, c := range classes {
		parts[i] = string(c)
	}
	return strings.Join(parts, ", ")
}

// agentImage resolves an agent name to its OCI image. images is consulted first
// (operator-provided map from WARDYN_AGENT_IMAGES); when the agent is absent or
// the map is nil, the ghcr convention image is used as fallback, keyed by the
// harness catalog's ImageKey when agent names a known harness (harness.go) or
// by the raw agent string otherwise — identical to the convention every agent
// used before the catalog existed, since every shipped row's ImageKey equals
// its ID.
func agentImage(agent string, images map[string]string) string {
	key := agent
	if def, ok := harnessByID(agent); ok && def.ImageKey != "" {
		key = def.ImageKey
	}
	return agentImageForKey(agent, key, images)
}

// agentImageForKey is agentImage with the convention key supplied by the caller
// instead of read from the catalog. The operator map still wins and is still
// keyed by agent NAME, so an operator who pins an agent pins it for every
// caller — only the ghcr FALLBACK differs.
//
// It exists for the container-login lane. The `claude-code` catalog row points
// its ImageKey at `base`, because agent-base is the image actually published
// (agent-claude-code is not) and because four production
// callers — source_scan, site_config_probe, workspace_run_image and setup —
// pass the literal "claude-code" when what they want is simply "the default
// general-purpose agent image". agent-base is correct for all of them.
//
// It is NOT correct for "Log in with Claude": deploy/images/base/Dockerfile:1
// is "the Wardyn agent image contract, with NO vendor CLI", so resolving that
// lane to agent-base would launch a box where `claude` is not on PATH and the
// login could never complete. That lane keeps the vendor-CLI key.
func agentImageForKey(agent, key string, images map[string]string) string {
	if ref, ok := images[agent]; ok {
		return ref
	}
	return "ghcr.io/cjohnstoniv/agent-" + key + ":" + agentImageTag(version.Version)
}

// agentImageTag picks the tag for a convention agent image: the daemon's OWN
// version (images are published per-semver, so a daemon pulls the agent built
// alongside it)
// rather than a floating ":latest" that a later release re-points under a
// version-pinned fleet's feet. ":latest" is the last resort only when the build
// carries no version string.
func agentImageTag(v string) string { return cmp.Or(v, "latest") }

// primaryWorkspacePath returns the run's first local host workspace mount source
// (the directory the agent operates in), or "" for a git-clone / ephemeral run.
func primaryWorkspacePath(spec types.RunPolicySpec) string {
	for _, m := range spec.WorkspaceMounts {
		if strings.TrimSpace(m.Source) != "" {
			return m.Source
		}
	}
	return ""
}

// resourceLimitsToRunner maps a policy's optional ResourceLimits onto the runner
// spec. A nil policy block (or a zero field) yields the zero value, which the
// docker driver fills with conservative platform defaults — so EVERY run is
// CPU/memory/PID capped even when a policy sets nothing.
func resourceLimitsToRunner(rl *types.ResourceLimits) runner.Resources {
	if rl == nil {
		return runner.Resources{}
	}
	return runner.Resources{
		CPUMillis: int64(rl.CPUMillis),
		MemoryMiB: int64(rl.MemoryMiB),
		PidsLimit: int64(rl.PidsLimit),
		DiskMiB:   int64(rl.DiskMiB),
	}
}

// adminTokenPrincipal is the actor recorded for an admin-bearer-token caller
// with no verified human identity (no LocalMode operator, no OIDC session). It
// is a NON-HUMAN, mechanism-named principal so the audit never implies a named
// person acted when only the shared token did.
const adminTokenPrincipal = "admin-token"

// principalFromRequest derives the actor name for an admin-gated action. It is
// the name half of actorFromRequest; callers that also record actor_type should
// prefer actorFromRequest so a token action is not mislabeled as human.
func principalFromRequest(r *http.Request) string {
	_, name := actorFromRequest(r)
	return name
}

// secretOwnerFromRequest derives the secret-store namespace (secretstore.
// Store.For's owner argument) for the caller of an admin-gated action: ""
// (the operator namespace) for an operator, else their own principal. This is
// the SAME rule handleCreateWorkspace stamps workspace ownership with
// (workspaces.go's owner := "" / isOperator branch) — generalized here so
// every owner-scoped write/resolve in this package uses one call, not a
// re-hand-rolled copy of the branch. Deliberately NOT bare
// principalFromRequest, which returns a non-"" name for an operator too
// (adminTokenPrincipal or a local-mode operator string) — an operator secret
// must land in the "" namespace regardless of which string identifies that
// particular operator caller.
//
// Deliberately isOperator: this is NAMESPACE ISOLATION, not an admin surface.
// A security admin owns their own secrets and their own workspaces like any
// other principal — dropping them into the shared operator namespace would
// hand them the deployer's credential material, which is precisely the reach
// the three-tier split withholds (internal/auth/oidc's RoleSecurityAdmin).
func (s *Server) secretOwnerFromRequest(r *http.Request) string {
	if s.isOperator(r.Context()) {
		return ""
	}
	return principalFromRequest(r)
}

// runIdentitySubject resolves the subject a RUN IDENTITY is minted with — the
// string that becomes claims.Sub and therefore selects the secret namespace
// every credential-bearing path resolves against: broker ownerOf(caller) ==
// caller.Sub (internal/broker/broker_mint_kinds.go, used by mintGitPAT and
// mintSSHKey), the injection sink's Secrets.For(claims.Sub)
// (internal/api/injection.go), and pg.Store.Get's
// `owned_by IN (”, $1) ORDER BY (owned_by = $1) DESC`
// (internal/secretstore/pg/pg.go) — where the attacker-chosen string IS the
// selector and the named owner's own row WINS over the operator's.
//
// It is deliberately NOT actorFromRequest's name. In LocalMode that name
// is the DEV-ONLY X-Wardyn-Principal header when one is present, and a header
// the caller writes must not choose whose stored secrets a run may mint. The
// header keeps its documented job — ATTRIBUTION: it still names run.CreatedBy,
// the sponsor claim and every audit actor — but the namespace comes from the
// principal humanOrAdminAuth INJECTED, which no request header can move.
//
// The "trusted single-dev machine" premise the header override rests on
// (actorFromRequest's case 1) is one this codebase already refuses to rely on
// elsewhere: approvals_second_human.go's requireSecondHuman answers 503 rather than compare
// two client-supplied operands precisely because Config.LocalTrustForwarder
// documents LocalMode as the compose/team topology too. The exposure this
// closes is a deployment whose secrets table already carries member-owned rows
// from an SSO-configured era (or a shared database) and is later served in
// LocalMode.
//
// ctx-keyed rather than request-keyed on purpose: it is the ONE chokepoint both
// mint sites reach — handleCreateRun (runs.go) and newStepRun
// (workspace_run.go), which is handed the request's context by every
// server-launched step/probe/login lane. Where the local principal is not on the
// context it returns actor unchanged, i.e. exactly today's behaviour: SSO and
// admin-token callers are unaffected, since actorFromRequest never honors the
// header for them.
func runIdentitySubject(ctx context.Context, actor string) string {
	if op := localPrincipalFromContext(ctx); op != "" {
		return op
	}
	return actor
}

// localSeat is local mode's one principal: every request, and so every run
// token, is attributed to it.
func (s *Server) localSeat() string {
	if s.cfg.LocalOperator != "" {
		return s.cfg.LocalOperator
	}
	return "local:operator"
}

// operatorOwnedRequest reports whether the request on ctx is the operator
// itself rather than a person: local mode's injected principal, or
// actorFromRequest's system actor that is not a device — the real admin token.
// It reads what authenticated the request, never a principal string, so an
// IdP sub spelled like the admin token is still a person. Run creation records
// it (AgentRun.OperatorOwned, identity.Claims.OperatorOwned).
func operatorOwnedRequest(ctx context.Context) bool {
	// Keyed on the service marker, never on the actor type: under D8's fallback form a service reads as
	// the system actor, and every service run would otherwise be operator-owned.
	if _, _, isService := serviceIdentityFromContext(ctx); isService {
		return false
	}
	if localPrincipalFromContext(ctx) != "" {
		return true
	}
	if _, isDevice := deviceFromContext(ctx); isDevice {
		return false
	}
	t, _ := actorFromRequest((&http.Request{}).WithContext(ctx))
	return t == types.ActorSystem
}

// grantReadOwner is the namespace a grant's stored secret is read from for a
// run whose identity subject is subject: that subject's (falling back to the
// operator's unless the grant is owner_only), except that an owner_only grant
// on an operator-owned run reads the operator's "" namespace, its own.
func grantReadOwner(subject string, ownerOnly, operatorOwned bool) string {
	if ownerOnly && operatorOwned {
		return ""
	}
	return subject
}

// actorTypeFromRequest is the actor-type half of actorFromRequest, for audit
// sites that already pass principalFromRequest(r) for the name. Pairing them as
// (actorTypeFromRequest(r), principalFromRequest(r)) records a bare admin-token
// caller as system, not a forged human, without threading a local through every
// handler.
func actorTypeFromRequest(r *http.Request) types.ActorType {
	t, _ := actorFromRequest(r)
	return t
}

// localPrincipalOverride reads the DEV-ONLY X-Wardyn-Principal override and
// returns it only when it is a value this package would let any other caller
// put in a row: trimmed, non-empty, at most maxCapabilityGrantFieldLen bytes and
// control-character-free — the identical pair access.go's canonicalRoleMapValue
// and apitokens.go's token name already apply. "" means "no usable override".
//
// Why a dev-only, local-mode-only header is still validated. Local mode trusts
// the caller to SAY who they are; that is the whole point of the override. It
// does not follow that the audit trail has to accept the bytes they say it in.
// This value becomes the ACTOR of append-only rows, and unbounded it wrote a
// 4096-byte name into every row a request produced, newlines, NULs and JSON
// metacharacters included — so the one field a later investigation reads first
// carried whatever a log reader, a SIEM's line splitter or a terminal makes of
// those bytes. Every other caller-supplied string that reaches a row in this
// package is capped and control-char-checked; this was the one that was not.
//
// It falls back rather than refusing, unlike its two siblings, because this is
// an ATTRIBUTION string and not an authorization input: nothing about the
// request's reach changes with it. A malformed header must not 400 a working
// local workflow — it must simply not become the actor, leaving the configured
// local operator, which is the honest answer for a machine that authenticates
// nobody.
func localPrincipalOverride(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("X-Wardyn-Principal"))
	if h == "" || len(h) > maxCapabilityGrantFieldLen || !controlCharFree(h) {
		return ""
	}
	return h
}

// actorFromRequest resolves the audit actor (type + name) for an admin-gated
// public-API action. Resolution order, strongest attribution first (invariant 4):
//
//  1. Local host mode — the operator injected by humanOrAdminAuth on the trusted
//     single-dev machine. Here (and ONLY here, off SSO) the X-Wardyn-Principal
//     DEV-ONLY override (docs/sdk.md) is honored, since the machine is trusted;
//     otherwise the configured operator (e.g. "local:alice") is used.
//  2. A verified OIDC SSO session (the IdP "sub"), published by humanOrAdminAuth.
//     A real human already won, so the X-Wardyn-Principal header is moot.
//  3. Admin bearer token, NO verified human. Attributed to a non-human
//     system actor ("admin-token").
//
// Security (human-attribution forgery): X-Wardyn-Principal is
// attacker-controllable and is documented as a DEV-ONLY override. It is
// therefore trusted ONLY in LocalMode (case 1). For a plain admin-token caller
// (case 3) the header is IGNORED: honoring it would let any WARDYN_ADMIN_TOKEN
// bearer forge a named human as decided_by / sub / sponsor in the append-only
// audit — recording that "alice@example.com approved" a credential that was in
// fact never human-gated (breaks invariant 4 per-run identity and invariant 6
// non-repudiation). A token action is recorded as system/admin-token, not human.
func actorFromRequest(r *http.Request) (types.ActorType, string) {
	return actorFromContext(r.Context(), localPrincipalOverride(r))
}

// actorFromContext is actorFromRequest's chain for a caller holding only a
// context. localOverride is the validated dev-only header value, "" for none.
func actorFromContext(ctx context.Context, localOverride string) (types.ActorType, string) {
	// An approval rule decides as itself, never the admin-token fallback its human-less context would read as.
	if d, ok := policyDeciderFrom(ctx); ok {
		return types.ActorSystem, policyActor(d)
	}
	// A device request is the device, never the admin-token fallback at the
	// bottom (which is what a context with no human would otherwise read as).
	if d, ok := deviceFromContext(ctx); ok {
		return types.ActorSystem, deviceActor(d.ID)
	}
	// Attach-ticket auth (ticketOrHumanAuth): the ticket carries the actor that
	// MINTED it through the normal authenticated surface — strongest available
	// attribution for a WS handshake that cannot carry a credential itself.
	if ta, ok := ticketActorFromContext(ctx); ok {
		return ta.actorType, ta.principal
	}
	// A service identity is its own actor, ahead of the human arm its published identity would match.
	if name, _, ok := serviceIdentityFromContext(ctx); ok {
		return serviceActorType, types.ServicePrincipalPrefix + name
	}
	if op := localPrincipalFromContext(ctx); op != "" {
		if localOverride != "" {
			return types.ActorHuman, localOverride
		}
		return types.ActorHuman, op
	}
	if sub := oidcHumanFromContext(ctx); sub != "" {
		return types.ActorHuman, sub
	}
	return types.ActorSystem, adminTokenPrincipal
}

// auditActorCtxKey carries the actor a caller resolved, for the credential
// helpers that run on a context rather than a request.
type auditActorCtxKey struct{}

type auditActor struct {
	actorType types.ActorType
	name      string
}

// withActor returns ctx carrying the actor that audit rows written from it name.
func withActor(ctx context.Context, actorType types.ActorType, name string) context.Context {
	return context.WithValue(ctx, auditActorCtxKey{}, auditActor{actorType: actorType, name: name})
}

// withRequestActor is withActor for the actor the request resolves to, so a
// helper that takes only a context audits the same actor the route does.
func withRequestActor(r *http.Request) context.Context {
	actorType, name := actorFromRequest(r)
	return withActor(r.Context(), actorType, name)
}

// auditActorFromContext is the actor for an audit row written from a context:
// the one attached by withActor, else what the context's own auth resolves to.
func auditActorFromContext(ctx context.Context) (types.ActorType, string) {
	if a, ok := ctx.Value(auditActorCtxKey{}).(auditActor); ok {
		return a.actorType, a.name
	}
	return actorFromContext(ctx, "")
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// withUnpublishedImageWarning appends an explanation when an agent needs a
// vendor CLI this project does not redistribute, and the operator has not
// supplied an image that carries one.
//
// claude-code's ImageKey points at `base` — agent-base IS published — so the
// pull succeeds and the sandbox comes up, but `claude` is not on PATH, because
// deploy/images/base/Dockerfile is "the agent image contract, with NO vendor
// CLI". Same root cause as an unpublished vendor image (we do not redistribute
// the CLI), a different thing for the operator to see, so warn about what they
// will actually hit.
//
// The trigger is the catalog's loginImageKey rather than a hardcoded agent name:
// a row carries one exactly when its harness needs a vendor CLI whose image we
// cannot publish, so a future row inherits this warning by construction instead
// of by someone remembering to widen an `if`.
//
// An explicit override means the operator supplied their own image; say nothing.
func withUnpublishedImageWarning(warnings []string, agent string, images map[string]string) []string {
	if _, explicit := images[agent]; explicit {
		return warnings
	}
	def, ok := harnessByID(agent)
	if !ok || def.Login == nil || def.Login.loginImageKey == "" {
		return warnings
	}
	return append(warnings, "Wardyn does not publish an agent-"+def.Login.loginImageKey+" image: it bundles a vendor CLI "+
		"which is not open-source and whose terms are not readable from the image. This run resolves to "+
		"agent-"+def.ImageKey+" instead, which carries the full agent-image contract but no vendor CLI — the sandbox will "+
		"start and the CLI will not be on PATH. Build the vendor image locally with `make agent-images` — you then install "+
		"that CLI under your own agreement with its vendor — or set WARDYN_AGENT_IMAGES to an image you built. "+
		"See deploy/images/THIRD-PARTY-TERMS.md")
}
