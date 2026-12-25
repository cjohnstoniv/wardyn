// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// sources.go — the tier-1 SOURCE LIBRARY endpoints: a repo/dir configured
// once (its own requirements contract, its own scan) and attached to many
// workspaces. Reads are humanOrAdmin like the workspace list; writes are
// operatorOnly and audited, the exact posture of the workspaces block.

// mountLibraryRoutes registers the tier-1 source library and tier-2 base-image catalog endpoints: a repo/dir configured
// once (its own contract + scan, attached to many workspaces) and the shared registry/custom/byo images ("recommended" is
// derived per workspace, never a row).
//
// There is no PUT /sources/{id} or GET /base-images/{id} (gone, not stubbed): a source's contract is authored by re-POSTing
// its identity to POST /sources, which APPLIES the new requirements body. Reads AND writes are operatorOnly: a Source
// carries Locator (a local_dir's host path) and `secret:<name>` / `egress:<host>` requirement NAMES, and a BaseImageEntry
// the internal registry host and bootstrap URLs: topology and credential-REF disclosure. Nothing member-facing consumes either.
// The base-image routes sit on securityOps because a security admin registers, checks again and deletes PREWRAPPED images;
// each handler refuses them every other kind (mayWriteBaseImageKind), and their list carries prewrapped rows only, so the
// operator's registry coordinate stays withheld. A service identity's POST /base-images is servicePrewrappedDoor's: it never
// reaches the security tier's gate or handleCreateBaseImage.
func (s *Server) mountLibraryRoutes(r chi.Router, operatorOnly, securityOps chi.Router) {
	operatorOnly.Get("/sources", s.handleListSources)
	operatorOnly.Post("/sources", s.handleCreateSource)
	operatorOnly.Get("/sources/{id}", s.handleGetSource)
	operatorOnly.Post("/sources/{id}/scan", s.handleScanSource)
	operatorOnly.Delete("/sources/{id}", s.handleDeleteSource)
	securityOps.Get("/base-images", s.handleListBaseImages)
	r.With(s.servicePrewrappedDoor, s.requireSecurityOperator).Post("/base-images", s.handleCreateBaseImage)
	securityOps.Post("/base-images/{id}/check", s.handleCheckBaseImage)
	securityOps.Delete("/base-images/{id}", s.handleDeleteBaseImage)
}

// canonicalSourceIdentity normalizes the identity triple the library dedupes
// on. The store stores what it is given, so EVERY write path must come
// through here or "/home/me/payments" and "/home/me/payments/" become two
// library entries with two contracts.
func canonicalSourceIdentity(kind types.SourceKind, locator, ref string) (string, string) {
	locator = strings.TrimSpace(locator)
	switch kind {
	case types.SourceLocalDir:
		if locator != "/" {
			locator = strings.TrimRight(locator, "/")
		}
		return locator, ""
	case types.SourceRepo:
		return canonicalRepoLocator(locator), strings.TrimSpace(ref)
	}
	return locator, strings.TrimSpace(ref)
}

// canonicalRepoLocator lowercases ONLY the scheme+host of a repo locator,
// leaving the path verbatim: a case-sensitive forge needs the operator's clone
// path preserved exactly as authored, while scheme/host is case-insensitive —
// so "https://Git.Corp.Example/MyGroup/MyRepo.git" dedupes with the lowercase
// spelling but hydrate serves "MyGroup/MyRepo.git" back. A bare "<org>/<name>"
// GitHub slug has no host and passes through unchanged.
//
// It is STRING SURGERY, not a url.Parse/String round trip: the round trip
// re-escapes a path holding a raw non-ASCII character wholesale ("é" to %C3%A9,
// then "(" to %28 too), a second spelling of the same repository that
// repoLocatorPathSafe refuses for an Azure DevOps name. The path's one spelling
// is canonicalRepoAddress's, which the doors apply before this.
func canonicalRepoLocator(locator string) string {
	if i := strings.Index(locator, "://"); i >= 0 {
		end := len(locator)
		if j := strings.IndexByte(locator[i+3:], '/'); j >= 0 {
			end = i + 3 + j
		}
		host := max(i+3, strings.LastIndexByte(locator[:end], '@')+1)
		return strings.ToLower(locator[:i+3]) + locator[i+3:host] + strings.ToLower(locator[host:end]) + locator[end:]
	}
	// scp-form user@host:path (no scheme) — lowercase only the host between
	// '@' and the following ':'.
	if at := strings.IndexByte(locator, '@'); at >= 0 {
		rest := locator[at+1:]
		if colon := strings.IndexByte(rest, ':'); colon >= 0 {
			return locator[:at+1] + strings.ToLower(rest[:colon]) + rest[colon:]
		}
	}
	// Bare "<org>/<name>" GitHub slug: repoCloneURL already resolves this
	// whole alias family (any case, with or without a trailing ".git") to one
	// github.com clone URL, and gitBrokerKeyFromSlug canonicalizes it the same
	// lowercased, ".git"-stripped way once it gets there — so dedupe on the
	// identical key here instead of letting two spellings of one repo mint two
	// library entries.
	if repoCloneURL(locator) != "" {
		return strings.ToLower(strings.TrimSuffix(locator, ".git"))
	}
	return locator
}

// validateSourceWrite checks a library source the way the workspace's own
// source validation always has — the same deny-list for a host path, the same
// slug/URL discipline for a repo — plus the contract grammar, with ONE
// narrowing: a source's contract may not carry integration:<id> keys.
// Integrations compose at the aggregate (tier 3, owner decision); the fold
// would pass them through unharmed, so relaxing later is this one branch.
func validateSourceWrite(src types.Source, adoServerHosts []string) string {
	switch src.Kind {
	case types.SourceLocalDir:
		if src.Locator == "" {
			return "locator (the host directory path) is required"
		}
		if err := runner.ValidateMountSource(src.Locator); err != nil {
			return "invalid path: " + err.Error()
		}
	case types.SourceRepo:
		if src.Locator == "" {
			return "locator (the repo slug or clone URL) is required"
		}
		if !repoFieldSafe(src.Locator) {
			return fmt.Sprintf(repoField400Charset, "locator")
		}
		// The ref's half of the same rule — see validateWorkspaceSource.
		if src.Ref != "" && !repoFieldSafe(src.Ref) {
			return fmt.Sprintf(repoField400Charset, "ref")
		}
		// The write-door half of the traversal guard: refused here as
		// a 400 regardless of provider mode, so a never-clonable locator cannot be
		// AUTHORED and sit in the library waiting for a provider row to widen.
		if repoURLHasUserinfo(src.Locator) {
			return repoURLUserinfo400 // ahead of the shape check, which names no reason of its own
		}
		if !repoLocatorPathSafe(src.Locator, adoServerHosts) {
			return fmt.Sprintf(repo400LocatorShape, "locator")
		}
		if repoCloneURL(src.Locator) == "" {
			return "locator is not a recognized repo slug or http(s) clone URL"
		}
	default:
		return `kind must be "local_dir" or "repo" (ephemeral scratch is a per-workspace row, not a library entry)`
	}
	// Checked AFTER kind/locator: Name derives from the locator when the
	// caller didn't set one (handleCreateSource), so an empty Name is a
	// SYMPTOM of a missing/invalid locator, not an independent error — put
	// the kind/locator checks first so a missing --locator reports itself,
	// not the misleading "name is required" a missing-locator request would
	// surface instead.
	if strings.TrimSpace(src.Name) == "" {
		return "name is required"
	}
	if len(src.Requirements) > maxWorkspaceRequirements {
		return fmt.Sprintf("too many requirements (max %d)", maxWorkspaceRequirements)
	}
	for _, key := range sortedKeys(src.Requirements) {
		if typ, _, ok := types.SplitRequirementKey(key); ok && typ == "integration" {
			return fmt.Sprintf("requirement %q: integrations compose at the workspace, not on a source — attach the source and require the integration there", key)
		}
		// WSPIPE-5: mirror FoldWorkspaceContract rule 4 at the write boundary.
		// The fold silently DROPS a write:<path> row whose path is not this
		// source's own Locator (a shared source may only claim write on
		// itself, never widen a sibling mount), so validating it here without
		// that check let an operator PUT a row that answers 200, shows up on
		// GET, and can never take effect — the build fails at run time with
		// nothing anywhere explaining why.
		if typ, path, ok := types.SplitRequirementKey(key); ok && typ == "write" && path != src.Locator {
			return fmt.Sprintf("requirement %q: a source's write: key must name its own locator (%q) — a shared source may only declare write on itself; declare a sibling path on the attaching workspace's own contract instead", key, src.Locator)
		}
		if msg := validateWorkspaceRequirement(key, src.Requirements[key]); msg != "" {
			return msg
		}
	}
	return ""
}

// sourceRequest is the POST/PUT body. POST is an UPSERT by identity — the
// library's whole point is that the same dir/repo configured twice is one
// entry — so a re-POST of an existing identity returns the existing row (200,
// not 201) rather than a conflict. A type ALIAS (not a hand-maintained copy)
// of the public SDK's client.SourceRequest — the alias discipline the other
// request DTOs already follow (dto_alias_test.go pins it at compile time).
type sourceRequest = client.SourceRequest

// handleListSources returns the whole library.
//
//	GET /api/v1/sources
func (s *Server) handleListSources(w http.ResponseWriter, r *http.Request) {
	list, err := s.cfg.Store.ListSources(r.Context())
	if err != nil {
		writeServerError(w, r, "list sources", err)
		return
	}
	redactSourceRepoURLs(list)
	writeJSON(w, http.StatusOK, map[string]any{"sources": list})
}

// handleCreateSource upserts a library source by identity. Re-POSTing an
// identity already in the library is not merely a no-op read of the existing
// row: a non-nil req.Requirements is APPLIED to it (WSPIPE-8) — the only way
// to author a source's own contract from any shipped surface (console, CLI,
// or a script driving the SDK directly), now that there is no separate PUT
// route for it (DEADCODE-1). Without this, UpsertSource's ON CONFLICT clause
// only ever bumps updated_at, so a bootstrap script's re-run with a NEW
// contract silently kept the OLD one and still audited "success".
//
//	POST /api/v1/sources
func (s *Server) handleCreateSource(w http.ResponseWriter, r *http.Request) {
	var req sourceRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	ado, adoErr := s.adoHostsLoader(r.Context()).forAddresses(req.Locator)
	if req.Kind == types.SourceRepo {
		req.Locator = canonicalRepoAddress(strings.TrimSpace(req.Locator), ado)
	}
	locator, ref := canonicalSourceIdentity(req.Kind, req.Locator, req.Ref)
	// explicitName is captured BEFORE the lastPathSegment default below fills
	// req.Name in — the identity-hit branch needs to tell "the operator typed
	// a name" from "nothing was typed" (mirrored from
	// handleCreateBaseImage): once req.Name has its default, an omitted name
	// is indistinguishable from one that happens to equal the locator's tail.
	explicitName := strings.TrimSpace(req.Name)
	if req.Name == "" {
		req.Name = lastPathSegment(locator, ado)
	}
	src := types.Source{
		ID: uuid.New(), Kind: req.Kind, Locator: locator, Ref: ref, Name: strings.TrimSpace(req.Name),
		Requirements: req.Requirements, Status: types.WorkspacePendingScan,
		CreatedAt: s.cfg.Now().UTC(), UpdatedAt: s.cfg.Now().UTC(),
	}
	if msg := validateSourceWrite(src, ado); msg != "" {
		writeErrorReason(w, http.StatusBadRequest, repoURLMsgReason(msg, reasonSourceWriteInvalid), storeNamedLocatorRefusal(msg, "locator", src.Locator, adoErr))
		return
	}
	// Provider admission on the LIBRARY door, not only the workspace one. This is
	// the other way a repo locator is onboarded: a source added here clones
	// through the scan launcher, and attaching it to a workspace re-enters the
	// workspace door (upsertAndAttach). Refusing at CREATE, while the caller can
	// still fix the locator, beats refusing at the first scan of a row the
	// library already accepted. A local_dir source names no repository.
	if src.Kind == types.SourceRepo && s.admitRepoSources(w, r, src.Locator) {
		return
	}
	created, err := s.cfg.Store.UpsertSource(r.Context(), src)
	if err != nil {
		writeServerError(w, r, "upsert source", err)
		return
	}
	status := http.StatusCreated
	if created.ID != src.ID {
		status = http.StatusOK // identity already in the library — that IS the feature
		// An identity hit is the ONLY re-add/edit route
		// (no separate PUT /sources/{id} — see this file's DEADCODE-1
		// comment), so it must apply BOTH an explicitly-typed rename AND a
		// requirements edit, never just the latter. UpdateSourceConfig
		// replaces name+requirements together, so a field the caller did
		// NOT set here falls back to the stored row's current value rather
		// than being silently cleared.
		if explicitName != "" || req.Requirements != nil {
			name := created.Name
			if explicitName != "" {
				name = explicitName
			}
			reqs := req.Requirements
			if reqs == nil {
				reqs = created.Requirements
			}
			updated, uerr := s.cfg.Store.UpdateSourceConfig(r.Context(), created.ID, name, reqs)
			if uerr != nil {
				writeServerError(w, r, "apply name/requirements to existing source", uerr)
				return
			}
			created = updated
		}
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"source.write", created.ID.String(), "success", mustJSON(map[string]any{
			"kind": string(created.Kind), "locator": redactRepoURL(created.Locator), "ref": created.Ref,
		})))
	// The legacy-host grace on the LIBRARY door too: admission admitted it
	// on sufferance and audited that, and this is the other surface an admin
	// onboards a repository through. Gated on the same kind the admission call is
	// — a local_dir locator names no host to grace.
	var warnings []string
	if src.Kind == types.SourceRepo {
		warnings = s.legacyHostAdmissionWarnings(r.Context(), created.Locator)
	}
	writeJSON(w, status, sourceResponse{Source: created, Warnings: warnings})
}

// handleGetSource returns one library source.
//
//	GET /api/v1/sources/{id}
func (s *Server) handleGetSource(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "source")
	if !ok {
		return
	}
	src, err := s.cfg.Store.GetSource(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusNotFound, reasonSourceNotFound, "no such source")
		return
	}
	if err != nil {
		writeServerError(w, r, "get source", err)
		return
	}
	src.Locator = redactRepoURL(src.Locator)
	writeJSON(w, http.StatusOK, src)
}

// deleteSourceResponse is handleDeleteSource's 200 body: the workspaces the
// delete detached the source from (empty when it wasn't attached to any).
// Force silently narrows those workspaces down to their remaining
// sources — nothing 422s, so this is the operator's only visibility into
// which workspaces just lost a mount; a bare 204 gave them none.
type deleteSourceResponse struct {
	DetachedFrom []string `json:"detached_from"`
}

// handleDeleteSource removes a library source — LOUDLY refusing while
// workspaces attach it: in-use is a 409 naming every attaching workspace;
// ?force=1 is the explicit detach-everywhere escape. Forcing does NOT make a
// workspace's next run fail (the mount gate has no check for a vanished
// source), so DetachedFrom is the only signal the operator gets: the names the
// store's detach changed, in the delete's own transaction, so a workspace that
// attached after the listing below is named too. The in-use gate and the delete
// are ONE atomic statement in the store (DeleteSource); WorkspacesAttaching only
// names who's attached for the 409 body, so a concurrent attach can never slip
// through.
//
//	DELETE /api/v1/sources/{id}[?force=1]
func (s *Server) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "source")
	if !ok {
		return
	}
	force := r.URL.Query().Get("force") == "1"
	names, err := s.cfg.Store.WorkspacesAttaching(r.Context(), id)
	if err != nil {
		writeServerError(w, r, "check source use", err)
		return
	}
	detached, err := s.cfg.Store.DeleteSource(r.Context(), id, force)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			if force {
				// STORE-1: force still refuses when detaching would leave a
				// workspace with ZERO attachments (the store's own error names
				// which ones) — never the "pass ?force=1" hint, force is
				// already set.
				writeErrorReason(w, http.StatusConflict, reasonSourceDeleteConflict, err.Error())
				return
			}
			hint := "detach them first, or pass ?force=1 to detach everywhere and delete"
			if empty, err := s.workspacesLeftEmpty(r.Context(), id); err != nil {
				hint = "detach them first. ?force=1 detaches everywhere and deletes, but is refused while a workspace has no other source"
			} else if len(empty) > 0 {
				hint = fmt.Sprintf("?force=1 is refused while this is the only source of: %s. Give each another source first", strings.Join(empty, ", "))
			}
			writeErrorReason(w, http.StatusConflict, reasonSourceInUse, fmt.Sprintf(
				"source is attached by %d workspace(s): %s — %s", len(names), strings.Join(names, ", "), hint))
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErrorReason(w, http.StatusNotFound, reasonSourceNotFound, "no such source")
			return
		}
		writeServerError(w, r, "delete source", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"source.delete", id.String(), "success", mustJSON(map[string]any{
			"detached_from": detached, "forced": force,
		})))
	writeJSON(w, http.StatusOK, deleteSourceResponse{DetachedFrom: detached})
}

// workspacesLeftEmpty names the workspaces whose only attachment is source id: the ones the store's forced delete
// refuses over.
func (s *Server) workspacesLeftEmpty(ctx context.Context, id uuid.UUID) ([]string, error) {
	wss, err := s.cfg.Store.ListWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ws := range wss {
		other := slices.ContainsFunc(ws.Attachments, func(a types.WorkspaceAttachment) bool { return a.SourceID == nil || *a.SourceID != id })
		if len(ws.Attachments) > 0 && !other {
			out = append(out, ws.Name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// lastPathSegment names a source from its locator when the caller didn't:
// the trailing path/slug segment, or the locator itself when there is none. An
// Azure DevOps repository is named by its decoded name — "Card Auth
// (v2).Service", never "Card%20Auth%20(v2).Service".
func lastPathSegment(locator string, adoServerHosts []string) string {
	if locator == "" {
		return locator
	}
	base := path.Base(locator)
	if _, ado := adoscope.CanonicalRepoURL(locator, adoServerHosts); ado {
		if name, err := adoscope.UnescapeName(base); err == nil {
			return name
		}
	}
	return base
}

// overridesBySourceID indexes existing's per-source Overrides by source id —
// upsertAndAttach's carry-forward lookup (WSPIPE-7): a plain composition edit
// (e.g. a rename) that doesn't itself touch Overrides must not silently wipe
// a stance the operator set on an earlier PUT, since upsertAndAttach rebuilds
// every attachment from scratch on every call.
func overridesBySourceID(existing []types.WorkspaceAttachment) map[uuid.UUID]map[string]string {
	out := make(map[uuid.UUID]map[string]string, len(existing))
	for _, att := range existing {
		if att.SourceID != nil && att.Overrides != nil {
			out[*att.SourceID] = att.Overrides
		}
	}
	return out
}

// errPrewrappedNotRegistered: a workspace named a prewrapped image with no ready row.
var errPrewrappedNotRegistered = errors.New("this prewrapped image is not registered and checked ready: register it under Images first")

// errPrewrappedOtherSpelling is errPrewrappedNotRegistered for a prewrapped base whose digest is registered under
// another spelling: it must name the registered one.
var errPrewrappedOtherSpelling error = prewrappedSpellingError{}

type prewrappedSpellingError struct{}

func (prewrappedSpellingError) Error() string {
	return "this image's digest is registered as a prewrapped image under another spelling: name the spelling listed under Images"
}

func (prewrappedSpellingError) Unwrap() error { return errPrewrappedNotRegistered }

// upsertAndAttach turns a request's embedded sources + base image into the three-tier shape: each dir/repo upserts into
// the shared library (dedupe on canonical identity; an "already configured this" request lands on the existing entry,
// contract and all) and becomes an attachment carrying the request's per-attachment target/writable/overrides; ephemerals
// stay inline. A registry/custom/byo base image upserts into the catalog, a prewrapped one attaches its ready row
// (errPrewrappedNotRegistered otherwise); "recommended"/nil yields a nil id, NULL being the derived-build marker.
//
// existing is the workspace's CURRENT attachments (nil for a new workspace); its per-source Overrides carry forward by
// SourceID where the request sets none. Takes r, not a bare ctx, so a NEW library row is audited under the request's own
// actor: the workspace audit row names no host path.
func (s *Server) upsertAndAttach(r *http.Request, srcs []types.WorkspaceSource, baseImage *types.WorkspaceBaseImage, existing []types.WorkspaceAttachment) ([]types.WorkspaceAttachment, *uuid.UUID, error) {
	ctx := r.Context()
	now := s.cfg.Now().UTC()
	carried := overridesBySourceID(existing)
	ado := s.adoHostsLoader(ctx)
	atts := make([]types.WorkspaceAttachment, 0, len(srcs))
	for _, src := range srcs {
		switch src.Type {
		case types.WorkspaceSourceTypeEphemeral:
			atts = append(atts, types.WorkspaceAttachment{Ephemeral: true, Target: src.Target})
			continue
		case types.WorkspaceSourceTypeLocalDir, types.WorkspaceSourceTypeRepo:
		default:
			continue // decodeWorkspaceRequest already rejected anything else
		}
		kind := types.SourceKind(src.Type)
		locator := src.Path
		if kind == types.SourceRepo {
			locator = src.Source
		}
		locator, ref := canonicalSourceIdentity(kind, locator, src.Ref)
		newID := uuid.New()
		// Only the default display name: decodeWorkspaceRequest already refused an
		// address the read error left undecided.
		hosts, _ := ado.forAddresses(locator)
		row, err := s.cfg.Store.UpsertSource(ctx, types.Source{
			ID: newID, Kind: kind, Locator: locator, Ref: ref, RunnerID: src.RunnerID,
			Name: lastPathSegment(locator, hosts), Status: types.WorkspacePendingScan,
			CreatedAt: now, UpdatedAt: now,
		})
		if err != nil {
			return nil, nil, err
		}
		if row.ID == newID {
			// A genuinely NEW library row, not a hit on an existing identity —
			// audit it (WSPIPE-4), including the writable consent: it is the
			// operator's authorization for a sandboxed agent's changes to
			// persist to a HOST directory, so it belongs in the trail.
			s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
				"source.write", row.ID.String(), "success", mustJSON(map[string]any{
					"kind": string(row.Kind), "locator": redactRepoURL(row.Locator), "ref": row.Ref, "writable": src.Writable,
					"runner_id": row.RunnerID,
				})))
		}
		id := row.ID
		overrides := src.Overrides
		if overrides == nil {
			overrides = carried[id]
		}
		atts = append(atts, types.WorkspaceAttachment{
			SourceID: &id, Target: src.Target, Writable: src.Writable, Overrides: overrides,
		})
	}
	var baseImageID *uuid.UUID
	prewrapped, err := s.readyPrewrappedBase(ctx, baseImage)
	switch {
	case err != nil:
		return nil, nil, err
	case prewrapped != nil:
		baseImageID = &prewrapped.ID
	case baseImage != nil && baseImage.Kind != "" && baseImage.Kind != "recommended":
		row, err := s.cfg.Store.UpsertBaseImage(ctx, types.BaseImageEntry{
			ID: uuid.New(), Kind: baseImage.Kind, Name: lastPathSegment(baseImage.Image, nil),
			Image: baseImage.Image, Steps: baseImage.Steps,
			CreatedAt: now, UpdatedAt: now,
		})
		if err != nil {
			return nil, nil, err
		}
		id := row.ID
		baseImageID = &id
	}
	return atts, baseImageID, nil
}

// readyPrewrappedBase is the ready prewrapped row a workspace's base image attaches to, never one it
// creates: registration creates a prewrapped row and starts its check. A prewrapped base with no ready
// row is errPrewrappedNotRegistered. Any other explicit kind naming the exact ref of a ready prewrapped
// image attaches that row too, so the console's pinned-image field picks a registered image as is, and
// naming one that is not ready is errPrewrappedNotRegistered too, never an ordinary image.
//
// Only the exact spelling attaches. The workspace's base image is read back from the row it attaches to, and a
// launch's image grant is checked against that, so a row of another spelling of the same digest would hold the
// launch to a grant on a spelling the member never wrote. A prewrapped base naming only another spelling is
// errPrewrappedOtherSpelling. A pinned image of another kind keeps its own row, and every launch door still finds
// the prewrapped row of its repository and digest (prewrappedRunImage): a ready one runs, one not ready fails.
func (s *Server) readyPrewrappedBase(ctx context.Context, b *types.WorkspaceBaseImage) (*types.BaseImageEntry, error) {
	if b == nil || b.Kind == "" || b.Kind == "recommended" {
		return nil, nil
	}
	if b.Kind != types.BaseImageKindPrewrapped && !prewrappedPinned(b.Image) {
		return nil, nil
	}
	row, err := s.cfg.Store.GetBaseImageByRef(ctx, types.BaseImageKindPrewrapped, b.Image)
	if err == nil && row.Image != b.Image {
		if b.Kind == types.BaseImageKindPrewrapped {
			return nil, errPrewrappedOtherSpelling
		}
		err = store.ErrNotFound
	}
	ready := err == nil && row.Check != nil && row.Check.Status == types.BaseImageCheckReady
	switch {
	case ready:
		return &row, nil
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return nil, err
	case err == nil || b.Kind == types.BaseImageKindPrewrapped:
		return nil, errPrewrappedNotRegistered
	}
	return nil, nil
}
