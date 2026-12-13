// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// List sources: an allowlist or denylist kept in a file outside Wardyn, fetched on a schedule and written into the
// knob of each target it is bound to (a unit, or the boundary). The routes are securityOps (routes.go). A write
// fetches and parses the list first, with no lock held, then is held for a second human or applied through the
// plan-and-commit path in egress_list_commit.go.

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	listSourceWriteAction   = "governance.list_source.write"
	listSourceDeleteAction  = "governance.list_source.delete"
	listSourceUnbindAction  = "governance.list_source.unbind"
	listSourceRefreshAction = "governance.list_source.refresh"

	defaultListRefreshS = 3600
	minListRefreshS     = 300
	maxListRefreshS     = 86400
)

// listSourceBody is a PUT /governance/list-sources/{name} body, and the definition a held change stores. It never
// carries a token.
type listSourceBody struct {
	Kind             string             `json:"kind"`
	Knob             string             `json:"knob"`
	URL              string             `json:"url,omitempty"`
	Repo             string             `json:"repo,omitempty"`
	ProviderRow      string             `json:"provider_row,omitempty"`
	Ref              string             `json:"ref,omitempty"`
	Path             string             `json:"path,omitempty"`
	CredentialID     *uuid.UUID         `json:"credential_id,omitempty"`
	RefreshIntervalS int                `json:"refresh_interval_s,omitempty"`
	Bindings         []types.ListTarget `json:"bindings"`
}

// listSourceChange is a held list-source change's payload. Body is nil for a delete.
type listSourceChange struct {
	Name string          `json:"name"`
	Body *listSourceBody `json:"body,omitempty"`
}

var githubRepoRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)

// normalizeListSourceBody checks a body on its own: the kind, the knob, the location, the interval and the
// bindings' shape. A refusal is 400 list_source_invalid. The bindings are judged against the units in plan.
func (s *Server) normalizeListSourceBody(b listSourceBody) (listSourceBody, error) {
	invalid := func(msg string) (listSourceBody, error) {
		return listSourceBody{}, writeRefusal(http.StatusBadRequest, reasonListSourceInvalid, "invalid list source: %s", msg)
	}
	if b.Knob != string(egresslist.KnobAllowed) && b.Knob != string(egresslist.KnobDenied) {
		return invalid(`knob: use "allowed_domains" or "denied_domains"`)
	}
	b, msg := s.listLocationRefusal(b)
	if msg != "" {
		return invalid(msg)
	}
	if b.CredentialID != nil && b.Kind != types.EgressListKindAzureDevOps {
		return invalid("credential_id: only an azure_devops source takes one")
	}
	if b.RefreshIntervalS == 0 {
		b.RefreshIntervalS = defaultListRefreshS
	}
	if b.RefreshIntervalS < minListRefreshS || b.RefreshIntervalS > maxListRefreshS {
		return invalid("refresh_interval_s: from 300 to 86400 seconds")
	}
	seen := map[string]bool{}
	for _, t := range b.Bindings {
		switch {
		case t.Kind == types.ListTargetBoundary && t.UnitID == nil:
		case t.Kind == types.ListTargetUnit && t.UnitID != nil && *t.UnitID != uuid.Nil:
		default:
			return invalid(`bindings: each is {"target": "boundary"} or {"target": "unit", "unit_id": <id>}`)
		}
		if seen[targetName(t)] {
			return invalid("bindings: a target is named twice")
		}
		seen[targetName(t)] = true
	}
	if b.Bindings == nil {
		b.Bindings = []types.ListTarget{}
	}
	return b, nil
}

// listLocationRefusal checks a body's kind and location, in normalizeListSourceBody's order, and returns the body
// with an https URL in its normal form, or the refusal's message.
func (s *Server) listLocationRefusal(b listSourceBody) (listSourceBody, string) {
	switch b.Kind {
	case types.EgressListKindHTTPS:
		if b.Repo != "" || b.ProviderRow != "" || b.Ref != "" || b.Path != "" {
			return b, "an https source takes url only"
		}
		u, err := egresslist.ValidateURL(b.URL)
		if err != nil {
			return b, "url: an https URL with a host and no userinfo, query or fragment"
		}
		b.URL = u.String()
	case types.EgressListKindGitHub:
		if b.URL != "" || b.ProviderRow != "" {
			return b, "a github source takes repo, ref and path only"
		}
		if !githubRepoRE.MatchString(b.Repo) {
			return b, `repo: "owner/name"`
		}
		if !listFilePathOK(b.Path) || (b.Ref != "" && !listRefOK(b.Ref)) {
			return b, "path or ref: a file path in the repository and an optional branch, tag or commit"
		}
		if _, ok := s.cfg.GitHubBranches.(listFileReader); !ok {
			return b, egresslist.ClassGitHubNotConfigured
		}
	case types.EgressListKindAzureDevOps:
		if b.URL != "" {
			return b, "an azure_devops source takes provider_row, repo, ref, path and credential_id"
		}
		if b.ProviderRow == "" || !controlCharFree(b.ProviderRow) || !strings.HasPrefix(b.Repo, "https://") || !controlCharFree(b.Repo) {
			return b, "provider_row and repo: the Azure DevOps provider row and the repository's https URL"
		}
		// The URL is shown and audited as it is written, so a name, password, token or query in it is refused,
		// and the refusal never repeats the URL.
		if _, err := egresslist.ValidateURL(b.Repo); err != nil {
			return b, "repo: the repository's https URL with no user name, password, query or fragment"
		}
		if !listFilePathOK(b.Path) || (b.Ref != "" && !listRefOK(b.Ref)) {
			return b, "path or ref: a file path in the repository and an optional branch"
		}
		if b.CredentialID == nil {
			return b, "credential_id: an azure_devops source names the credential version it reads with"
		}
	default:
		return b, `kind: use "https", "github" or "azure_devops"`
	}
	return b, ""
}

func listFilePathOK(p string) bool {
	if p == "" || len(p) > 1024 || strings.HasPrefix(p, "/") || !controlCharFree(p) {
		return false
	}
	return !slices.ContainsFunc(strings.Split(p, "/"), func(seg string) bool { return seg == "" || seg == "." || seg == ".." })
}

func listRefOK(ref string) bool {
	return len(ref) <= 255 && controlCharFree(ref) && !strings.ContainsAny(ref, " ~^:?*[\\")
}

// listSourceName checks the {name} path value: the approval-rule name shape.
func listSourceName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("name")
	if !approvalRuleNameRE.MatchString(name) {
		writeErrorReason(w, http.StatusBadRequest, reasonListSourceInvalid,
			"invalid list source: name: lower-case letters, digits and hyphens, starting with a letter or digit, at most 63")
		return "", false
	}
	return name, true
}

// listFileReader is what a github source reads its file through; the minter satisfies it (cfg.GitHubBranches).
type listFileReader interface {
	ReadFile(ctx context.Context, repo, ref, path string, maxBytes int) (broker.File, error)
}

// fetchListBody reads a source's file. The error is an *egresslist.Error: its class only. The fence is set for an
// azure_devops source, whose reads ListSourceFetch never stands in for.
func (s *Server) fetchListBody(ctx context.Context, name string, b listSourceBody) ([]byte, *listFence, error) {
	if b.Kind == types.EgressListKindAzureDevOps {
		return s.fetchADOBody(ctx, name, b)
	}
	raw, err := s.fetchPlainListBody(ctx, b)
	return raw, nil, err
}

func (s *Server) fetchPlainListBody(ctx context.Context, b listSourceBody) ([]byte, error) {
	if s.cfg.ListSourceFetch != nil {
		return s.cfg.ListSourceFetch(ctx, b.Kind, b.URL, b.Repo, b.Ref, b.Path)
	}
	switch b.Kind {
	case types.EgressListKindHTTPS:
		opts, err := s.listFetchOptions(ctx)
		if err != nil {
			return nil, &listStoreError{err}
		}
		return egresslist.FetchHTTPS(ctx, b.URL, opts)
	case types.EgressListKindGitHub:
		rd, ok := s.cfg.GitHubBranches.(listFileReader)
		if !ok || rd == nil {
			return nil, &egresslist.Error{Class: egresslist.ClassGitHubNotConfigured}
		}
		// The GitHub App's client is not built on the guarded transport, so its API host is checked against the
		// boundary's denied hosts here, before any token is minted. The fetch bound covers the mint too.
		opts, err := s.listFetchOptions(ctx)
		if err != nil {
			return nil, &listStoreError{err}
		}
		if err := egresslist.CheckHost(ctx, broker.GitHubAPIHost, 443, opts); err != nil {
			return nil, err
		}
		rctx, cancel := context.WithTimeout(ctx, egresslist.FetchTimeout)
		defer cancel()
		f, err := rd.ReadFile(rctx, b.Repo, b.Ref, b.Path, egresslist.MaxBodyBytes)
		switch {
		case errors.Is(err, secretstore.ErrNotFound):
			return nil, &egresslist.Error{Class: egresslist.ClassGitHubNotConfigured}
		case errors.Is(err, broker.ErrGitHubRefused):
			return nil, &egresslist.Error{Class: egresslist.ClassGitHubRefused}
		case errors.Is(err, broker.ErrGitHubAnswerTooLarge):
			return nil, &egresslist.Error{Class: egresslist.ClassFetchTooLarge}
		case err != nil:
			return nil, egresslist.Classify(err)
		case f.TooLarge:
			return nil, &egresslist.Error{Class: egresslist.ClassFetchTooLarge}
		}
		return []byte(f.Text), nil
	}
	return nil, &egresslist.Error{Class: egresslist.ClassFetchFailed}
}

// listFetchOptions is the guard's configuration: the daemon transport, the site config's internal hosts and the
// boundary's denied domains.
func (s *Server) listFetchOptions(ctx context.Context) (egresslist.FetchOptions, error) {
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return egresslist.FetchOptions{}, err
	}
	b, err := s.governanceBoundary(ctx)
	if err != nil {
		return egresslist.FetchOptions{}, err
	}
	opts := egresslist.FetchOptions{InternalHosts: sc.InternalHosts}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		opts.Base = base
	}
	if b.Spec.DeniedDomains != nil {
		opts.DeniedDomains = *b.Spec.DeniedDomains
	}
	return opts, nil
}

// listStoreError is a store read a fetch needed (its guard's configuration), returned as the store error it is and
// never classed as a fetch failure.
type listStoreError struct{ err error }

func (e *listStoreError) Error() string { return e.err.Error() }
func (e *listStoreError) Unwrap() error { return e.err }

// fetchList fetches and parses source name's file. A failure is an *egresslist.Error; a store error is returned
// as it is. The fence, set for azure_devops, comes back with a failure too.
func (s *Server) fetchList(ctx context.Context, name string, b listSourceBody) (egresslist.List, *listFence, error) {
	raw, fence, err := s.fetchListBody(ctx, name, b)
	if err != nil {
		var e *egresslist.Error
		var se *listStoreError
		if !errors.As(err, &e) {
			if errors.Is(err, context.Canceled) || errors.As(err, &se) || b.Kind == types.EgressListKindAzureDevOps {
				return egresslist.List{}, fence, err
			}
			return egresslist.List{}, fence, egresslist.Classify(err)
		}
		return egresslist.List{}, fence, err
	}
	list, err := egresslist.Parse(raw, egresslist.Knob(b.Knob), s.cfg.EgressReasonPatterns)
	return list, fence, err
}

// listFetchRefusal is a failed fetch or parse as a write's refusal: status list_source_fetch_failed with the class.
func listFetchRefusal(status int, err error) *unitWriteError {
	return writeRefusal(status, reasonListSourceFetchFailed, "the list could not be fetched or parsed: %s", err.Error())
}

// listDefinition is a stored source as the body that would write it. Its credential version is what a fetch reads
// with; listDefinitionHash leaves it out of a held change's base hash, so a same-destination rotation does not make
// the change stale.
func listDefinition(src types.EgressListSource) listSourceBody {
	b := listSourceBody{
		Kind: src.Kind, Knob: src.Knob, URL: src.URL, Repo: src.Repo, ProviderRow: src.ProviderRow, Ref: src.Ref,
		Path: src.Path, RefreshIntervalS: src.RefreshIntervalS, Bindings: []types.ListTarget{},
	}
	if b.Kind == types.EgressListKindAzureDevOps {
		b.CredentialID = src.CredentialID // a fetch reads with it; the base hash leaves it out (listBaseHash)
	}
	for _, x := range src.Bindings {
		b.Bindings = append(b.Bindings, x.ListTarget)
	}
	return b
}

// listBaseHash is the hash a held change of name compares: the stored definition without its credential version,
// or the absent marker.
func listBaseHash(st listState, name string) string {
	if cur, ok := st.source(name); ok {
		return listDefinitionHash(cur)
	}
	return computeETag(nil)
}

func listDefinitionHash(cur types.EgressListSource) string {
	def := listDefinition(cur)
	def.CredentialID = nil
	return computeETag(def)
}

// checkListBindings judges a body's bindings against the state: an existing unit that is not the Default unit and
// not pass-through (400 list_source_invalid), and a knob no other source holds (409 knob_source_bound).
func checkListBindings(st listState, name string, b listSourceBody) error {
	units := unitsByID(st.units)
	for _, t := range b.Bindings {
		if t.Kind == types.ListTargetUnit {
			u, ok := units[*t.UnitID]
			switch {
			case !ok:
				return writeRefusal(http.StatusBadRequest, reasonListSourceInvalid, "invalid list source: bindings: no unit %s", t.UnitID)
			case defaultUnitWriteRefusal(u.ID) != nil:
				return writeRefusal(http.StatusBadRequest, reasonListSourceInvalid,
					"invalid list source: bindings: the Default unit's walls are the deployment default")
			case u.Mode == types.UnitModePassThrough:
				return writeRefusal(http.StatusBadRequest, reasonListSourceInvalid,
					"invalid list source: bindings: a pass-through unit has no walls of its own")
			}
		}
		for _, other := range st.sources {
			if other.Name == name {
				continue
			}
			if slices.ContainsFunc(other.Bindings, func(x types.EgressListBinding) bool {
				return x.Knob == b.Knob && targetName(x.ListTarget) == targetName(t)
			}) {
				return writeRefusal(http.StatusConflict, reasonKnobSourceBound,
					"%s of %s is already kept from the list source %q", b.Knob, targetName(t), other.Name)
			}
		}
	}
	return nil
}

// listPutPrecheck is a source write's refusals that need the state but no fetched list, in holdListSource's order:
// an azure_devops source's version rule, then the bindings (checkListBindings).
func listPutPrecheck(st listState, name string, b listSourceBody) error {
	if b.Kind == types.EgressListKindAzureDevOps {
		cur, exists := st.source(name)
		if _, err := pickListCredential(st, cur, exists, b, false); err != nil {
			return err
		}
	}
	return checkListBindings(st, name, b)
}

func listBindings(b listSourceBody) []types.EgressListBinding {
	out := make([]types.EgressListBinding, 0, len(b.Bindings))
	for _, t := range b.Bindings {
		out = append(out, types.EgressListBinding{ListTarget: t, Knob: b.Knob})
	}
	return out
}

func listHoldsBoundary(bs []types.EgressListBinding) bool {
	return slices.ContainsFunc(bs, func(b types.EgressListBinding) bool { return b.Kind == types.ListTargetBoundary })
}

// dropStamps removes src's stamps for pairs from the state a plan builds on, as the commit's unbind will. The units
// change in a copy, as materializeListSource's do.
func dropStamps(st *listState, srcID uuid.UUID, pairs []types.EgressListBinding) {
	st.units = slices.Clone(st.units)
	for _, b := range pairs {
		drop := func(stamps types.ListStamps) types.ListStamps {
			if cur, ok := stamps[b.Knob]; ok && cur.SourceID == srcID {
				out := types.ListStamps{}
				for k, v := range stamps {
					if k != b.Knob {
						out[k] = v
					}
				}
				return out
			}
			return stamps
		}
		if b.Kind == types.ListTargetBoundary {
			st.boundary.ListStamps = drop(st.boundary.ListStamps)
			continue
		}
		for i := range st.units {
			if st.units[i].ID == *b.UnitID {
				st.units[i].ListStamps = drop(st.units[i].ListStamps)
			}
		}
	}
}

var systemListActor = listActor{actorType: types.ActorSystem, principal: "system"}

// planListPut plans a source write from a read of the state: the source row, stamped fetched at fetchedAt (when the
// list was fetched, not planned), the binding change (WU3.11) and the materialize of every added and kept pair.
func (s *Server) planListPut(ctx context.Context, st listState, name string, b listSourceBody, list egresslist.List,
	fetchedAt time.Time, fence *listFence, a listActor, held bool) (*listPlan, error) {
	if err := checkListBindings(st, name, b); err != nil {
		return nil, err
	}
	cur, exists := st.source(name)
	src := types.EgressListSource{
		ID: cur.ID, Name: name, Kind: b.Kind, Knob: b.Knob, URL: b.URL, Repo: b.Repo, ProviderRow: b.ProviderRow,
		Ref: b.Ref, Path: b.Path, RefreshIntervalS: b.RefreshIntervalS, Revision: list.Revision,
		Entries: listEntries(list), FetchedAt: fetchedAt, LastAttemptAt: fetchedAt, Bindings: listBindings(b),
	}
	if !exists {
		src.ID = uuid.New()
	}
	p := &listPlan{state: st.hash(), sourceID: src.ID, exists: exists, gen: cur.Generation, put: &src, credName: name, fence: fence}
	p.touchesBoundary = listHoldsBoundary(cur.Bindings) || listHoldsBoundary(src.Bindings)
	if err := s.planListCredential(ctx, st, p, a, cur, exists, b, held); err != nil {
		return nil, err
	}
	removed := diffBindings(cur.Bindings, src.Bindings)
	if err := s.planUnbind(ctx, st, p, systemListActor, src, removed, "binding_removed"); err != nil {
		return nil, err
	}
	dropStamps(&st, src.ID, removed)
	if err := s.materializeListSource(ctx, &st, p, systemListActor, src, list, src.Bindings); err != nil {
		return nil, err
	}
	return p, nil
}

// planListDelete plans a source delete: every pair unbound with cause source_deleted, then the row removed.
func (s *Server) planListDelete(ctx context.Context, st listState, name string, a listActor) (*listPlan, error) {
	cur, ok := st.source(name)
	if !ok {
		return nil, store.ErrNotFound
	}
	p := &listPlan{state: st.hash(), sourceID: cur.ID, exists: true, gen: cur.Generation, del: true, credName: name}
	p.touchesBoundary = listHoldsBoundary(cur.Bindings)
	for _, c := range st.creds {
		// A writing version is retired too: its Put may still land, and the sweep deletes the secret only past
		// its put_deadline.
		if c.State != types.ListCredentialRetired {
			if err := s.planRetireCred(ctx, p, a, name, c); err != nil {
				return nil, err
			}
		}
	}
	if err := s.planUnbind(ctx, st, p, systemListActor, cur, cur.Bindings, "source_deleted"); err != nil {
		return nil, err
	}
	return p, nil
}

func listWriteData(name string, b listSourceBody, gen int64, revision, was string) map[string]any {
	return map[string]any{
		"name": name, "kind": b.Kind, "knob": b.Knob, "location": listLocation(b), "refresh_interval_s": b.RefreshIntervalS,
		"bindings": b.Bindings, "generation": gen, "revision": revision, "was_revision": was,
	}
}

// listLocation is where a source reads from: its URL, or repo:path@ref.
func listLocation(b listSourceBody) string {
	if b.Kind == types.EgressListKindHTTPS {
		return b.URL
	}
	loc := b.Repo + ":" + b.Path
	if b.Ref != "" {
		loc += "@" + b.Ref
	}
	return loc
}

// answerListError writes a plan or commit failure: a refusal as it is, a target refusal as 422
// list_source_fetch_failed with class target_refused, an audit preparation as 503 audit_unavailable, the third moved
// attempt and a superseded write (errListSuperseded) as 409 governance_change_stale, and a refused lock as
// writeLockRefused answers it.
func answerListError(w http.ResponseWriter, r *http.Request, what string, err error) {
	var refusal *unitWriteError
	var target *targetRefused
	var lockErr *listLockError
	var fenced *listFenceError
	switch {
	case errors.As(err, &refusal):
		writeErrorReason(w, refusal.status, refusal.reason, refusal.msg)
	case errors.As(err, &target):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonListSourceFetchFailed,
			"the list could not be written to its targets: "+target.Error())
	case errors.As(err, &fenced) && fenced.class == egresslist.ClassCredentialExpired:
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonListSourceFetchFailed,
			"the credential version expired before the write was committed; nothing was written: "+fenced.class)
	case errors.As(err, &fenced):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonListSourceFetchFailed,
			"the source's destination changed while its list was fetched; nothing was written: "+fenced.class)
	case errors.Is(err, errListAudit):
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable, auditUnavailableMsg)
	case errors.Is(err, errListMoved):
		writeErrorReason(w, http.StatusConflict, reasonGovernanceChangeStale,
			"the governance state kept changing while this write was checked; nothing was written. Retry it")
	case errors.Is(err, errListSuperseded):
		writeErrorReason(w, http.StatusConflict, reasonGovernanceChangeStale,
			"the list source was refreshed or written while this write fetched its file; nothing was written. Retry it, which fetches the file again")
	case errors.As(err, &lockErr):
		writeLockRefused(w, r, lockErr.err)
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonListSourceInvalid, "no such list source, or no such credential version of it")
	default:
		writeServerError(w, r, what, err)
	}
}

// handlePutListSource is PUT /governance/list-sources/{name}: 200 with the stored source, or 202 with the held change.
func (s *Server) handlePutListSource(w http.ResponseWriter, r *http.Request) {
	mode, ok := s.governanceWriteMode(w, r)
	if !ok {
		return
	}
	name, ok := listSourceName(w, r)
	if !ok {
		return
	}
	var raw listSourceBody
	if !decodeStrict(w, r, &raw) {
		return
	}
	body, err := s.normalizeListSourceBody(raw)
	if err != nil {
		answerListError(w, r, "write list source", err)
		return
	}
	if !s.egressCandidateAuditReady(w) {
		return
	}
	ctx := r.Context()
	// The version rule (a version that is not staged for this source and its destination, or is not its active one)
	// and the bindings are refused before the fetch, so a write they refuse sends nothing; the plan and the hold judge
	// both again on the state they read after it. A proposal that finds a change already pending is refused after the
	// fetch, by the store's insert. The source read here is what the plan and the commit check the write against
	// (listWriteSuperseded).
	st, err := s.readListState(ctx, name)
	if err != nil {
		writeServerError(w, r, "read list sources", err)
		return
	}
	if err := listPutPrecheck(st, name, body); err != nil {
		answerListError(w, r, "write list source", err)
		return
	}
	pre, _ := st.source(name)
	list, fence, err := s.fetchList(ctx, name, body)
	if err != nil {
		var fe *egresslist.Error
		if errors.As(err, &fe) {
			answerListError(w, r, "write list source", listFetchRefusal(http.StatusUnprocessableEntity, fe))
			return
		}
		writeServerError(w, r, "fetch list source", err)
		return
	}
	fetchedAt := s.cfg.Now().UTC()
	if mode == govQueue {
		s.holdListSource(w, r, name, &body)
		return
	}
	var was string
	p, err := s.runListPlan(ctx, principalFromRequest(r), true, func() (*listPlan, error) {
		st, err := s.readListState(ctx, name)
		if err != nil {
			return nil, err
		}
		cur, exists := st.source(name)
		if listWriteSuperseded(pre, cur, exists, &body) {
			return nil, errListSuperseded
		}
		was = cur.Revision
		return s.planListPut(ctx, st, name, body, list, fetchedAt, fence, requestListActor(r), false)
	}, func(cur types.EgressListSource, exists bool) error {
		if listWriteSuperseded(pre, cur, exists, &body) {
			return errListSuperseded
		}
		return nil
	})
	if err != nil {
		answerListError(w, r, "write list source", err)
		return
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), listSourceWriteAction, name, "success",
		mustJSON(listWriteData(name, body, p.gen+1, list.Revision, was))))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindEgressListSource, name, "success", nil)
	}
	s.writeListSource(w, r, name)
}

// holdListSource stores a validated write or delete as a pending change. body is nil for a delete.
func (s *Server) holdListSource(w http.ResponseWriter, r *http.Request, name string, body *listSourceBody) {
	st, err := s.readListState(r.Context(), name)
	if err != nil {
		writeServerError(w, r, "read list sources", err)
		return
	}
	cur, exists := st.source(name)
	if body != nil && body.Kind == types.EgressListKindAzureDevOps {
		if _, err := pickListCredential(st, cur, exists, *body, false); err != nil {
			answerListError(w, r, "write list source", err)
			return
		}
	}
	if body == nil && !exists {
		answerListError(w, r, "delete list source", store.ErrNotFound)
		return
	}
	if body != nil {
		if err := checkListBindings(st, name, *body); err != nil {
			answerListError(w, r, "write list source", err)
			return
		}
	}
	var before, after, base any
	if exists {
		def := listDefinition(cur)
		def.CredentialID = nil // the base hash leaves the version out (listDefinitionHash)
		base = def
		// The before-image is stored with the change and shown to whoever reads it, so it carries the location as a
		// read shows it: a URL stored before writes refused credentials keeps them only in the hash above.
		def.URL, def.Repo = redactedListURL(def.URL), redactedListURL(def.Repo)
		before = def
	}
	op := "delete"
	if body != nil {
		after, op = *body, "put"
	}
	s.proposeGovernanceChange(w, r, govProposal{
		kind: govKindEgressListSource, op: op, key: name, payload: listSourceChange{Name: name, Body: body},
		before: before, after: after, changed: changedPaths(before, after), baseState: base,
	})
}

// handleDeleteListSource is DELETE /governance/list-sources/{name}: every target keeps its content, now editable by
// hand. 204, or 202 with the held change.
func (s *Server) handleDeleteListSource(w http.ResponseWriter, r *http.Request) {
	mode, ok := s.governanceWriteMode(w, r)
	if !ok {
		return
	}
	name, ok := listSourceName(w, r)
	if !ok || !s.egressCandidateAuditReady(w) {
		return
	}
	if mode == govQueue {
		s.holdListSource(w, r, name, nil)
		return
	}
	ctx := r.Context()
	var cur types.EgressListSource
	_, err := s.runListPlan(ctx, principalFromRequest(r), true, func() (*listPlan, error) {
		st, err := s.readListState(ctx, name)
		if err != nil {
			return nil, err
		}
		cur, _ = st.source(name)
		return s.planListDelete(ctx, st, name, requestListActor(r))
	}, nil)
	if err != nil {
		answerListError(w, r, "delete list source", err)
		return
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), listSourceDeleteAction, name, "success",
		mustJSON(map[string]any{"name": name, "bindings": listDefinition(cur).Bindings, "revision": cur.Revision})))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindEgressListSource, name, "success", nil)
	}
	w.WriteHeader(http.StatusNoContent)
}

// listBindingView is one binding as GET serves it, with the revision its target is stamped with.
type listBindingView struct {
	types.ListTarget
	Knob     string `json:"knob"`
	Revision string `json:"revision,omitempty"`
}

// listSourceView is a source as GET /governance/list-sources serves it.
type listSourceView struct {
	Name             string            `json:"name"`
	Kind             string            `json:"kind"`
	Knob             string            `json:"knob"`
	URL              string            `json:"url,omitempty"`
	Repo             string            `json:"repo,omitempty"`
	ProviderRow      string            `json:"provider_row,omitempty"`
	Ref              string            `json:"ref,omitempty"`
	Path             string            `json:"path,omitempty"`
	RefreshIntervalS int               `json:"refresh_interval_s"`
	Generation       int64             `json:"generation"`
	Revision         string            `json:"revision"`
	EntryCount       int               `json:"entry_count"`
	FetchedAt        time.Time         `json:"fetched_at"`
	LastAttemptAt    time.Time         `json:"last_attempt_at"`
	FailingSince     *time.Time        `json:"failing_since,omitempty"`
	LastError        string            `json:"last_error,omitempty"`
	Bindings         []listBindingView `json:"bindings"`
	// CredentialID and Credentials are an azure_devops source's: its active version, and every version of the name
	// not retired.
	CredentialID *uuid.UUID     `json:"credential_id,omitempty"`
	Credentials  []listCredView `json:"credentials,omitempty"`
}

// redactedListURL is a stored source URL as a read shows it: with no user name, password, query or fragment. Writes
// refuse those parts, but a URL stored before they did may still carry one. A value that does not parse comes back
// empty rather than as written. Any other value, a github "owner/name" among them, comes back unchanged.
func redactedListURL(raw string) string {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return ""
	case u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.ContainsAny(raw, "?#"):
		return raw
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

// listSourceViewOf builds a source's view; creds is its name's versions (azure_devops only).
func listSourceViewOf(st listState, src types.EgressListSource, creds []types.EgressListCredential) listSourceView {
	v := listSourceView{
		Name: src.Name, Kind: src.Kind, Knob: src.Knob, URL: redactedListURL(src.URL), Repo: redactedListURL(src.Repo),
		ProviderRow: src.ProviderRow, Ref: src.Ref, Path: src.Path,
		RefreshIntervalS: src.RefreshIntervalS, Generation: src.Generation, Revision: src.Revision,
		EntryCount: len(src.Entries), FetchedAt: src.FetchedAt, LastAttemptAt: src.LastAttemptAt,
		FailingSince: src.FailingSince, LastError: src.LastError, Bindings: []listBindingView{},
	}
	units := unitsByID(st.units)
	for _, b := range src.Bindings {
		stamps := st.boundary.ListStamps
		if b.Kind == types.ListTargetUnit {
			stamps = units[*b.UnitID].ListStamps
		}
		bv := listBindingView{ListTarget: b.ListTarget, Knob: b.Knob}
		if stamp, ok := stamps[b.Knob]; ok && stamp.SourceID == src.ID {
			bv.Revision = stamp.Revision
		}
		v.Bindings = append(v.Bindings, bv)
	}
	if src.Kind == types.EgressListKindAzureDevOps {
		v.CredentialID, v.Credentials = src.CredentialID, []listCredView{}
		for _, c := range creds {
			if c.State != types.ListCredentialRetired {
				v.Credentials = append(v.Credentials, listCredViewOf(c))
			}
		}
	}
	return v
}

// handleListListSources is GET /governance/list-sources: every source with its status and bindings.
func (s *Server) handleListListSources(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var st listState
	var err error
	creds := map[string][]types.EgressListCredential{}
	if ls, ok := s.cfg.Store.(store.ListSourceStore); ok {
		// One snapshot for the sources and their versions, so a rotation lands wholly before or after this read.
		err = ls.ReadEgressListsSnapshot(ctx, func(q store.Querier) error {
			var rerr error
			if st, rerr = readListStateQ(ctx, q, ""); rerr != nil {
				return rerr
			}
			live, rerr := store.ListLiveEgressListCredentialsQ(ctx, q)
			for _, c := range live {
				creds[c.SourceName] = append(creds[c.SourceName], c)
			}
			return rerr
		})
	} else {
		st, err = s.readListState(ctx, "")
	}
	if err != nil {
		writeServerError(w, r, "read list sources", err)
		return
	}
	out := make([]listSourceView, 0, len(st.sources))
	for _, src := range st.sources {
		out = append(out, listSourceViewOf(st, src, creds[src.Name]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": out})
}

func (s *Server) writeListSource(w http.ResponseWriter, r *http.Request, name string) {
	st, err := s.readListState(r.Context(), name)
	if err != nil {
		writeServerError(w, r, "read list source", err)
		return
	}
	src, ok := st.source(name)
	if !ok {
		answerListError(w, r, "read list source", store.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, listSourceViewOf(st, src, st.creds))
}

// unitListBinding is one knob of a unit a list source keeps, as GET /governance serves it.
type unitListBinding struct {
	Knob         string     `json:"knob"`
	Source       string     `json:"source"`
	Revision     string     `json:"revision"`
	FetchedAt    time.Time  `json:"fetched_at"`
	FailingSince *time.Time `json:"failing_since,omitempty"`
	// FailureClass is the source's current failure class while it is failing: a fixed token, never a location or
	// a credential detail.
	FailureClass string `json:"failure_class,omitempty"`
}

// unitListBindings reads the sources once and returns the view of a unit's stamps. A store that keeps no sources
// serves none.
func (s *Server) unitListBindings(ctx context.Context) (func(types.ListStamps) []unitListBinding, error) {
	ls, ok := s.cfg.Store.(store.ListSourceStore)
	if !ok {
		return func(types.ListStamps) []unitListBinding { return nil }, nil
	}
	sources, err := ls.ListEgressListSources(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[uuid.UUID]types.EgressListSource{}
	for _, src := range sources {
		byID[src.ID] = src
	}
	return func(stamps types.ListStamps) []unitListBinding {
		var out []unitListBinding
		for _, knob := range slices.Sorted(maps.Keys(stamps)) {
			st := stamps[knob]
			b := unitListBinding{Knob: knob, Source: st.Source, Revision: st.Revision}
			if src, ok := byID[st.SourceID]; ok {
				b.FetchedAt, b.FailingSince = src.FetchedAt, src.FailingSince
				if src.FailingSince != nil {
					// A target_refused error carries the refused target after the class; the class alone is shown.
					b.FailureClass, _, _ = strings.Cut(src.LastError, ":")
				}
			}
			out = append(out, b)
		}
		return out
	}, nil
}
