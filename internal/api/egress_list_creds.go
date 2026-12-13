// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// An Azure DevOps list source's credential versions: stage, activate and retire, and the sweep that retires what
// no writer will finish and keeps every live version masked. A token is stored once, as a new version under a name
// no other write uses. Each transition's audit row is prepared before any lock and appended on its transaction.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	listCredStageAction    = "governance.list_source_credential.stage"
	listCredActivateAction = "governance.list_source_credential.activate"
	listCredRetireAction   = "governance.list_source_credential.retire"
)

func requestListActor(r *http.Request) listActor {
	t, p := actorFromRequest(r)
	return listActor{actorType: t, principal: p}
}

// prepareCredRow prepares one version row before any lock.
func (s *Server) prepareCredRow(ctx context.Context, a listActor, action, name string, data map[string]any) (*types.AuditEvent, error) {
	data["name"] = name
	ev, err := s.prepareListRow(ctx, s.auditEvent(nil, a.actorType, a.principal, action, name, "success", mustJSON(data)))
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// planRetireCred adds the retirement of c, from any live state, to p, with its row; an active version's mask retires
// after the commit.
func (s *Server) planRetireCred(ctx context.Context, p *listPlan, a listActor, name string, c types.EgressListCredential) error {
	row, err := s.prepareCredRow(ctx, a, listCredRetireAction, name, map[string]any{"credential_id": c.ID.String(), "was_state": c.State})
	if err != nil {
		return err
	}
	p.credSteps = append(p.credSteps, listCredStep{id: c.ID, from: []string{c.State}, to: types.ListCredentialRetired, row: row})
	p.evict = append(p.evict, c.SecretName)
	return nil
}

// planActivateCred adds the activation of the staged version c to p: the active one it replaces is retired first,
// as the one-active-per-name index needs, then c, then the source points at c (its generation bumped).
func (s *Server) planActivateCred(ctx context.Context, p *listPlan, a listActor, name string, c types.EgressListCredential,
	active *types.EgressListCredential) error {
	was := ""
	if active != nil {
		was = active.ID.String()
		if err := s.planRetireCred(ctx, p, a, name, *active); err != nil {
			return err
		}
	}
	row, err := s.prepareCredRow(ctx, a, listCredActivateAction, name, map[string]any{
		"credential_id": c.ID.String(), "was_credential_id": was, "destination": listCredDestination(c),
		"expires_on": c.ExpiresOn.Format(time.DateOnly),
	})
	if err != nil {
		return err
	}
	p.credSteps = append(p.credSteps, listCredStep{id: c.ID, from: []string{types.ListCredentialStaged}, to: types.ListCredentialActive, row: row})
	id := c.ID
	ref := &id
	p.setCred = &ref
	return nil
}

// planListCredential plans the version change of a source write: an azure_devops write that picks a staged version
// activates it; a write that leaves azure_devops retires the active one. A fetch that read with another version
// than the pick is fenced off.
func (s *Server) planListCredential(ctx context.Context, st listState, p *listPlan, a listActor, cur types.EgressListSource,
	exists bool, b listSourceBody, held bool) error {
	active, hasActive := activeListCred(st, cur)
	if b.Kind != types.EgressListKindAzureDevOps {
		if exists && hasActive {
			return s.planRetireCred(ctx, p, a, cur.Name, active)
		}
		return nil
	}
	// What the fetch relied on comes first: a destination withdrawn since the fetch is that fence's class, not a
	// refused version.
	if err := checkListFence(st, p.fence); err != nil {
		return err
	}
	c, err := pickListCredential(st, cur, exists, b, held)
	if err != nil {
		return err
	}
	if p.fence == nil || p.fence.credID != c.ID {
		return &listFenceError{class: egresslist.ClassSourceChanged}
	}
	id := c.ID
	p.put.CredentialID = &id // an insert names it; an update keeps the stored one until setCred
	if c.State != types.ListCredentialStaged {
		return nil
	}
	var replaced *types.EgressListCredential
	if hasActive {
		replaced = &active
	}
	return s.planActivateCred(ctx, p, a, p.credName, c, replaced)
}

// listCredRequest is a POST /governance/list-sources/{name}/credentials body.
type listCredRequest struct {
	ProviderRow string `json:"provider_row"`
	Repo        string `json:"repo"`
	Ref         string `json:"ref,omitempty"`
	Path        string `json:"path"`
	Token       string `json:"token"`
	ExpiresOn   string `json:"expires_on"`
}

// listCredView is a version as the routes serve it: never its token or secret name.
type listCredView struct {
	CredentialID uuid.UUID         `json:"credential_id"`
	State        string            `json:"state"`
	Destination  map[string]string `json:"destination"`
	ExpiresOn    string            `json:"expires_on"`
	CreatedAt    time.Time         `json:"created_at"`
}

func listCredViewOf(c types.EgressListCredential) listCredView {
	return listCredView{CredentialID: c.ID, State: c.State, Destination: listCredDestination(c),
		ExpiresOn: c.ExpiresOn.Format(time.DateOnly), CreatedAt: c.CreatedAt}
}

func listCredInvalid(w http.ResponseWriter, msg string) {
	writeErrorReason(w, http.StatusBadRequest, reasonListSourceInvalid, "invalid list source credential: "+msg)
}

// listCredRequestRefusal checks a stage request on its own, in this order: the token, the path and ref, then the
// expiry against now. It returns now, the expiry date, and a refusal's message or "".
func (s *Server) listCredRequestRefusal(req listCredRequest) (now, expiresOn time.Time, msg string) {
	switch {
	case req.Token == "" || len(req.Token) > adoOwnPATMaxTokenLen || strings.ContainsFunc(req.Token, isSpaceOrControl) || !maskableServiceSecret(req.Token):
		return now, expiresOn, "token: an Azure DevOps personal access token"
	case !listFilePathOK(req.Path) || (req.Ref != "" && !listRefOK(req.Ref)):
		return now, expiresOn, "path or ref: a file path in the repository and an optional branch"
	}
	now = s.cfg.Now().UTC()
	expiresOn, err := time.Parse(time.DateOnly, strings.TrimSpace(req.ExpiresOn))
	today := now.Truncate(24 * time.Hour)
	if err != nil || !expiresOn.After(today) || expiresOn.After(today.AddDate(0, 0, listCredMaxDays)) {
		return now, expiresOn, fmt.Sprintf("expires_on: a date after today and at most %d days ahead", listCredMaxDays)
	}
	return now, expiresOn, ""
}

// handleStageListCredential is POST /governance/list-sources/{name}/credentials: a new version, verified with one
// read of its destination, stored once and staged. The source may not exist yet. 201 with the version, never the
// token.
func (s *Server) handleStageListCredential(w http.ResponseWriter, r *http.Request) {
	name, ok := listSourceName(w, r)
	if !ok || !s.egressCandidateAuditReady(w) {
		return
	}
	var req listCredRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	now, expiresOn, msg := s.listCredRequestRefusal(req)
	if msg != "" {
		listCredInvalid(w, msg)
		return
	}
	sec, ok := s.serviceGrantOperatorSecrets()
	if !ok {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable, "no secret store is configured")
		return
	}
	ctx := r.Context()
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		writeServerError(w, r, "read site config", err)
		return
	}
	fp, class := resolveListADO(sc, req.ProviderRow, req.Repo)
	if class != "" {
		listCredInvalid(w, "provider_row and repo: an enabled Azure DevOps provider row and a repository it serves ("+class+")")
		return
	}
	// The token is masked before its first use, the verification read. A stage that ends before a version row could
	// name it (a refused verification, a refused preparation) drops the mask at once; one whose row write failed
	// retires it, held through the grace, since that row may still have been written.
	// The name is new for every version: the mask pass treats a name whose mask this process retired as retired for
	// good and never reads it again (claimRead), which is safe only while no name is reused. Earlier releases reserve
	// the name too (types.EgressListCredentialSecretName), so no replica's secrets API or sink treats it as an
	// ordinary secret.
	id := uuid.New()
	secretName := types.EgressListCredentialSecretName(id)
	gen := s.serviceGrantMaskGeneration(ctx)
	if err := s.cfg.MaskRegistry.AddGlobal(gen, "", secretName, now, listCredMaskValues(req.Token)...); err != nil {
		slog.WarnContext(ctx, "api: a list source credential could not be stored", slog.String("step", "mask"), slog.String("class", listCredErrClass(err)))
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable, "the credential could not be stored; nothing was staged. Retry it")
		return
	}
	named, rowTried := false, false
	defer func() {
		switch {
		case named:
		case !rowTried:
			if err := s.cfg.MaskRegistry.ForgetGlobal("", secretName); err != nil {
				slog.WarnContext(ctx, "api: could not drop the mask of a list source credential that was not staged", slog.Any("err", err))
			}
		default:
			if err := s.cfg.MaskRegistry.EvictGlobal("", secretName, s.cfg.Now()); err != nil {
				slog.WarnContext(ctx, "api: could not retire the mask of a list source credential that was not staged", slog.Any("err", err))
			}
		}
	}()
	if _, err := s.adoListRead(ctx, fp, req.Ref, req.Path, req.Token); err != nil {
		var fe *egresslist.Error
		if !errors.As(err, &fe) {
			writeServerError(w, r, "stage list source credential", err)
			return
		}
		answerListError(w, r, "stage list source credential", listFetchRefusal(http.StatusUnprocessableEntity, fe))
		return
	}
	a := requestListActor(r)
	c := types.EgressListCredential{
		ID: id, SourceName: name, ProviderRow: fp.ProviderRow, Base: fp.Base, Project: fp.Project, Repository: fp.Repository,
		Ref: req.Ref, Path: req.Path, ExpiresOn: expiresOn, CreatedBy: a.principal,
		PutDeadline: now.Add(credentialPutBound + time.Minute),
	}
	c.SecretName = secretName
	stageRow, err := s.prepareCredRow(ctx, a, listCredStageAction, name, map[string]any{
		"credential_id": c.ID.String(), "destination": listCredDestination(c), "expires_on": req.ExpiresOn,
	})
	if err != nil {
		answerListError(w, r, "stage list source credential", err)
		return
	}
	retireRow, err := s.prepareCredRow(ctx, a, listCredRetireAction, name, map[string]any{"credential_id": c.ID.String(), "was_state": types.ListCredentialWriting})
	if err != nil {
		answerListError(w, r, "stage list source credential", err)
		return
	}
	wctx, cancel := context.WithTimeout(ctx, credentialPutBound)
	defer cancel()
	rowTried = true
	if err := s.writeGovernance(ctx, func(q store.Querier) (err error) {
		c, err = store.InsertEgressListCredentialQ(ctx, q, c)
		return err
	}); err != nil {
		writeServerError(w, r, "stage list source credential", err)
		return
	}
	// From here a row names the secret. Every failure below retires it; a failed Put may still have stored the
	// value, so its mask stays through the grace.
	named = true
	fail := func(what string, cause error) {
		if err := s.retireWritingCred(ctx, c, retireRow); err != nil {
			slog.WarnContext(ctx, "api: a list source credential version could not be retired; the sweep retires it", slog.Any("err", err))
		}
		slog.WarnContext(ctx, "api: a list source credential could not be stored", slog.String("step", what), slog.String("class", listCredErrClass(cause)))
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable, "the credential could not be stored; nothing was staged. Retry it")
	}
	s.noteListCredMasked(c.SecretName)
	raw, err := json.Marshal(listCredBlob{V: 1, Token: req.Token, ExpiresOn: expiresOn, StoredAt: now})
	if err != nil {
		fail("encode", err)
		return
	}
	if err := s.putOwned(secretstore.WithIfRevision(wctx, ""), "", func(pctx context.Context) error {
		if err := pctx.Err(); err != nil {
			return err // nothing is sent once the deadline passed
		}
		return sec.Put(pctx, c.SecretName, raw)
	}); err != nil {
		fail("put", err)
		return
	}
	err = s.writeGovernance(ctx, func(q store.Querier) error {
		return store.TransitionListCredentialQ(ctx, q, c.ID, []string{types.ListCredentialWriting}, types.ListCredentialStaged, stageRow)
	})
	if errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable,
			"the credential's write took too long and the version was retired; nothing was staged. Retry it")
		return
	}
	if err != nil {
		writeServerError(w, r, "stage list source credential", err)
		return
	}
	s.emitListAudit(ctx, *stageRow)
	c.State = types.ListCredentialStaged
	writeJSON(w, http.StatusCreated, listCredViewOf(c))
}

// errListCredNoToken is a mask read whose secret was read but holds no token, or one too short to mask, as a stage
// refuses (maskableServiceSecret). The mask pass counts it as a failed read, so a version whose secret stays
// unusable is recorded once per run, not at every pass.
var errListCredNoToken = errors.New("api: the list source credential's secret holds no token it can mask")

// listCredErrClass names a failed list credential step's cause (a stage, a mask read, a delete) by its kind only. A secret store's error can carry its
// upstream's own text, which may echo the value the write carried, so that text is never logged.
func listCredErrClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, secretstore.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, secretstore.ErrRowNotWritten):
		return "row_not_written"
	case errors.Is(err, secretstore.ErrRevisionChanged):
		return "revision_changed"
	case errors.Is(err, secretstore.ErrGenerationChanged):
		return "generation_changed"
	case errors.Is(err, errListCredNoToken):
		return "no_token"
	default:
		return "other"
	}
}

// listCredReadErr is a failed read of a list credential's secret as a fetch returns it: its class, never the store's
// text, which can quote the value read, so neither an answer nor a log line carries it. The class's own sentinel
// stays matchable (errors.Is) for a caller that answers a timeout or an unavailable store as such.
func listCredReadErr(err error) error {
	class := listCredErrClass(err)
	for _, sentinel := range []error{context.DeadlineExceeded, context.Canceled, secretstore.ErrUnavailable} {
		if errors.Is(err, sentinel) {
			return fmt.Errorf("the list source credential could not be read (%s): %w", class, sentinel)
		}
	}
	return errors.New("the list source credential could not be read (" + class + ")")
}

// retireWritingCred retires a version still writing, with its prepared row.
func (s *Server) retireWritingCred(ctx context.Context, c types.EgressListCredential, row *types.AuditEvent) error {
	ctx = context.WithoutCancel(ctx)
	err := s.writeGovernance(ctx, func(q store.Querier) error {
		return store.TransitionListCredentialQ(ctx, q, c.ID, []string{types.ListCredentialWriting}, types.ListCredentialRetired, row)
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err == nil {
		s.emitListAudit(ctx, *row)
	}
	return err
}

// errListCredUnchanged is an activation naming the version already active: 200, no change, no row.
var errListCredUnchanged = errors.New("api: the credential version is already active")

// handleActivateListCredential is PUT /governance/list-sources/{name}/credential: the rotation of a source to a
// staged version of the same destination. It is not held, since it cannot point the source anywhere new.
func (s *Server) handleActivateListCredential(w http.ResponseWriter, r *http.Request) {
	name, ok := listSourceName(w, r)
	if !ok || !s.egressCandidateAuditReady(w) {
		return
	}
	var req struct {
		CredentialID uuid.UUID `json:"credential_id"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	ctx := r.Context()
	mismatch := func(msg string) error {
		return writeRefusal(http.StatusConflict, reasonListSourceCredentialBad, "%s", msg)
	}
	_, err := s.runListPlan(ctx, principalFromRequest(r), true, func() (*listPlan, error) {
		st, err := s.readListState(ctx, name)
		if err != nil {
			return nil, err
		}
		cur, exists := st.source(name)
		if !exists || cur.Kind != types.EgressListKindAzureDevOps {
			return nil, store.ErrNotFound
		}
		active, hasActive := activeListCred(st, cur)
		if hasActive && active.ID == req.CredentialID {
			return nil, errListCredUnchanged
		}
		c, ok := findListCred(st.creds, req.CredentialID)
		fp, class := resolveListADO(st.site, cur.ProviderRow, cur.Repo)
		switch {
		case !ok || c.State != types.ListCredentialStaged:
			return nil, mismatch("credential_id names no staged version of this source")
		case !s.cfg.Now().Before(c.ExpiresOn):
			return nil, mismatch("the version is past its expiry")
		case class != "" || !credServes(c, fp, cur.Ref, cur.Path):
			return nil, mismatch("the version was staged for another destination than the source's; a new destination is a source write")
		}
		p := &listPlan{state: st.hash(), sourceID: cur.ID, exists: true, gen: cur.Generation, credName: name,
			fence: &listFence{fp: fp, credID: c.ID}}
		var replaced *types.EgressListCredential
		if hasActive {
			replaced = &active
		}
		return p, s.planActivateCred(ctx, p, requestListActor(r), name, c, replaced)
	}, nil)
	var fenced *listFenceError
	switch {
	case errors.Is(err, errListCredUnchanged):
	case errors.As(err, &fenced):
		answerListError(w, r, "activate list source credential", mismatch("the source's destination or the version changed; nothing was activated ("+fenced.class+")"))
		return
	case err != nil:
		answerListError(w, r, "activate list source credential", err)
		return
	}
	s.writeListSource(w, r, name)
}

// handleRetireListCredential is DELETE /governance/list-sources/{name}/credentials/{id}. Retiring the active
// version leaves the source with none, so its next refresh is credential_missing. 204.
func (s *Server) handleRetireListCredential(w http.ResponseWriter, r *http.Request) {
	name, ok := listSourceName(w, r)
	if !ok || !s.egressCandidateAuditReady(w) {
		return
	}
	id, ok := parseIDParam(w, r, "id", "list source credential")
	if !ok {
		return
	}
	ctx := r.Context()
	_, err := s.runListPlan(ctx, principalFromRequest(r), false, func() (*listPlan, error) {
		st, err := s.readListState(ctx, name)
		if err != nil {
			return nil, err
		}
		c, ok := findListCred(st.creds, id)
		if !ok {
			return nil, store.ErrNotFound
		}
		if c.State == types.ListCredentialRetired {
			return nil, nil // already retired: no change, no row
		}
		cur, exists := st.source(name)
		p := &listPlan{state: st.hash(), sourceID: cur.ID, exists: exists, gen: cur.Generation, credName: name}
		if err := s.planRetireCred(ctx, p, requestListActor(r), name, c); err != nil {
			return nil, err
		}
		if exists && cur.CredentialID != nil && *cur.CredentialID == c.ID {
			var none *uuid.UUID
			p.setCred = &none
		}
		return p, nil
	}, nil)
	if err != nil {
		answerListError(w, r, "retire list source credential", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) noteListCredMasked(name string) {
	s.listCreds.mu.Lock()
	defer s.listCreds.mu.Unlock()
	if s.listCreds.masked == nil {
		s.listCreds.masked = map[string]bool{}
	}
	s.listCreds.masked[name] = true
}

func (s *Server) listCredMasked(name string) bool {
	s.listCreds.mu.Lock()
	defer s.listCreds.mu.Unlock()
	return s.listCreds.masked[name]
}

// evictListCredMask retires a version's mask. Its values stay masked until the registry's own sweep drops them
// after RunSecretGrace. A failed evict is retried by the reconcile. It holds listCreds.mu across the registry call,
// as registerListCredMask does, so a registration and an eviction of one name never interleave. A name retired here
// before keeps that first retirement's time, so a second pass that retires it again never moves its grace later.
func (s *Server) evictListCredMask(name string) {
	s.listCreds.mu.Lock()
	defer s.listCreds.mu.Unlock()
	now := s.cfg.Now()
	if at, ok := s.listCreds.evicted[name]; ok && at.Before(now) {
		now = at
	}
	if err := s.cfg.MaskRegistry.EvictGlobal("", name, now); err != nil {
		slog.Warn("wardynd: could not retire a list source credential's mask", slog.Any("err", err))
		return
	}
	delete(s.listCreds.masked, name)
	delete(s.listCreds.readFailed, name)
	if s.listCreds.evicted == nil {
		s.listCreds.evicted = map[string]time.Time{}
	}
	s.listCreds.evicted[name] = now
}

// registerListCredMask masks a version's token here and notes it masked. Only a read that saw the version live
// registers it, so a name whose mask this process already retired was read before that retirement: its
// registration is retired again at the eviction's own time, so it ends with that eviction's grace instead of
// staying current for good while every later pass skips the evicted name. A failed retirement leaves the name
// masked and not evicted, so the next pass retires it.
func (s *Server) registerListCredMask(gen int64, name, token string) error {
	s.listCreds.mu.Lock()
	defer s.listCreds.mu.Unlock()
	if err := s.cfg.MaskRegistry.AddGlobal(gen, "", name, s.cfg.Now(), listCredMaskValues(token)...); err != nil {
		return err
	}
	if s.listCreds.masked == nil {
		s.listCreds.masked = map[string]bool{}
	}
	at, evicted := s.listCreds.evicted[name]
	if !evicted {
		s.listCreds.masked[name] = true
		return nil
	}
	if err := s.cfg.MaskRegistry.EvictGlobal("", name, at); err != nil {
		slog.Warn("wardynd: could not retire a list source credential's mask", slog.Any("err", err))
		delete(s.listCreds.evicted, name)
		s.listCreds.masked[name] = true
	}
	return nil
}

// reconcileListSourceCredentials is the version sweep and the mask reconcile. Its membership is the version table.
// It retires a writing version past its put_deadline and a staged one older than an hour that no pending change
// names; keeps every writing, staged and active version masked; retires the mask of every retired one; and deletes
// a retired version's secret an hour past both its retirement and its put_deadline, then records that.
func (s *Server) reconcileListSourceCredentials(ctx context.Context) error {
	return s.listCredPass(ctx, true)
}

// agedStagedListCred is a staged version older than the sweep keeps it.
func agedStagedListCred(c types.EgressListCredential, dbNow time.Time) bool {
	return c.State == types.ListCredentialStaged && dbNow.Sub(c.CreatedAt) > listCredStagedMaxAge
}

// listCredPass is reconcileListSourceCredentials with sweep, and with sweep false only the mask half: it changes
// nothing, so every replica runs it, and records only the secret.read of a version it reads (remaskListCred).
func (s *Server) listCredPass(ctx context.Context, sweep bool) error {
	var creds []types.EgressListCredential
	var dbNow time.Time
	maskedBefore := s.listCreds.maskedNames()
	if err := s.cfg.Store.DryRunGovernance(ctx, func(q store.Querier) (err error) {
		creds, dbNow, err = store.ListEgressListCredentialsSweepQ(ctx, q)
		return err
	}); err != nil {
		return err
	}
	s.evictUnlistedListCreds(maskedBefore, creds)
	var named map[uuid.UUID]bool
	if sweep && slices.ContainsFunc(creds, func(c types.EgressListCredential) bool { return agedStagedListCred(c, dbNow) }) {
		// Only a sweep that may retire an aged staged version needs the versions pending changes name; a mask-only
		// pass never reads them, so an unreadable change list cannot keep a replica from masking live versions.
		var err error
		if named, err = s.heldListCredentials(ctx); err != nil {
			return err
		}
	}
	sec, haveSecrets := s.serviceGrantOperatorSecrets()
	for _, c := range creds {
		switch {
		case !sweep:
		case c.State == types.ListCredentialWriting && dbNow.After(c.PutDeadline),
			agedStagedListCred(c, dbNow) && !named[c.ID]:
			retired, err := s.sweepRetireCred(ctx, c)
			if err != nil {
				return err
			}
			if !retired {
				continue // it moved on since the read; the next sweep sees it as it is, and masks it if it is live
			}
			c.State = types.ListCredentialRetired
			c.RetiredAt = &dbNow
		}
		if c.State != types.ListCredentialRetired {
			if haveSecrets && !s.listCredMasked(c.SecretName) {
				s.remaskListCred(ctx, sec, c)
			}
			continue
		}
		s.evictRetiredListCredMask(ctx, sec, haveSecrets, c, dbNow)
		due := c.PutDeadline
		if c.RetiredAt != nil && c.RetiredAt.After(due) {
			due = *c.RetiredAt
		}
		if !sweep || !haveSecrets || c.SecretDeletedAt != nil || !dbNow.After(due.Add(RunSecretGrace)) {
			continue
		}
		if err := sec.Delete(ctx, c.SecretName); err != nil && !errors.Is(err, secretstore.ErrNotFound) {
			slog.WarnContext(ctx, "api: a retired list source credential's secret could not be deleted; retried next sweep", slog.String("class", listCredErrClass(err)))
			continue
		}
		if err := s.writeGovernance(ctx, func(q store.Querier) error {
			return store.MarkEgressListCredentialSecretDeletedQ(ctx, q, c.ID)
		}); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// evictRetiredListCredMask retires the mask of retired version c unless this process already did. A process that
// never held the value (a restart, another replica) masks it first, so the eviction keeps it masked through the grace
// as it does where the retirement ran. A value it could not load is not evicted, so the next pass tries again.
func (s *Server) evictRetiredListCredMask(ctx context.Context, sec secretstore.Store, haveSecrets bool, c types.EgressListCredential, dbNow time.Time) {
	if s.listCreds.evictedName(c.SecretName) {
		return
	}
	loaded := true
	if haveSecrets && c.SecretDeletedAt == nil && c.RetiredAt != nil && dbNow.Sub(*c.RetiredAt) < RunSecretGrace &&
		!s.listCredMasked(c.SecretName) {
		loaded = s.remaskListCred(ctx, sec, c)
	}
	if loaded {
		s.evictListCredMask(c.SecretName)
	}
}

// evictUnlistedListCreds retires, with its grace, the mask of each name masked here before the pass's read that the
// read no longer returns: a retired version whose secret is gone, retired and deleted by passes this process missed.
// Every name is masked here only after its version's row exists, so a name masked before the read and absent from
// it is not live.
func (s *Server) evictUnlistedListCreds(maskedBefore []string, creds []types.EgressListCredential) {
	listed := make(map[string]bool, len(creds))
	for _, c := range creds {
		listed[c.SecretName] = true
	}
	for _, name := range maskedBefore {
		if !listed[name] {
			s.evictListCredMask(name)
		}
	}
}

// maskedNames is the names masked here now.
func (r *listCredRuntime) maskedNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.masked))
	for name, ok := range r.masked {
		if ok {
			out = append(out, name)
		}
	}
	return out
}

func (r *listCredRuntime) evictedName(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.evicted[name]
	return ok
}

// sweepRetireCred retires one version as the system actor, with its row prepared before the transaction. retired is
// false when no row changed: the version left the state the sweep read, or a staged one is now named by a pending
// change.
func (s *Server) sweepRetireCred(ctx context.Context, c types.EgressListCredential) (retired bool, err error) {
	row, err := s.prepareCredRow(ctx, systemListActor, listCredRetireAction, c.SourceName,
		map[string]any{"credential_id": c.ID.String(), "was_state": c.State, "cause": "sweep"})
	if err != nil {
		return false, err
	}
	err = s.writeGovernance(ctx, func(q store.Querier) error {
		if c.State == types.ListCredentialStaged {
			// The pending changes were read before this transaction; the retirement checks them again itself.
			return store.RetireUnheldStagedListCredentialQ(ctx, q, c.ID, row)
		}
		return store.TransitionListCredentialQ(ctx, q, c.ID, []string{c.State}, types.ListCredentialRetired, row)
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s.emitListAudit(ctx, *row)
	return true, nil
}

// remaskListCred reads a version this process has not masked and masks it, and reports whether it did. A writing
// version's secret may not exist yet, and a retired one's may be deleted, so their absence is quiet; the absence of
// a staged or active version's secret is a failed read like any other. A version it could not mask, or one another pass
// here is reading at that moment, is tried again by the next pass; one whose mask this process retired is not read
// again.
func (s *Server) remaskListCred(ctx context.Context, sec secretstore.Store, c types.EgressListCredential) bool {
	gen := s.serviceGrantMaskGeneration(ctx)
	// This background pass records its own secret.read: the first read of a run of failed reads (a secret that holds
	// no token among them, recorded as a failure) once on each replica, then the next usable read, so a store that
	// stays down is not recorded by every replica at every pass. Reads a caller asks for (a source write's or an
	// approval's fetch) are recorded by the audited store each time. One pass at a time claims a name here, and a
	// claim is refused once another pass masked the name or retired its mask (claimRead), so a pass that found the
	// name unmasked and reaches it after another pass read it reads nothing: two overlapping passes never both record
	// the same failure or recovery.
	failedBefore, masked, claimed := s.listCreds.claimRead(c.SecretName)
	if !claimed {
		return masked
	}
	defer s.listCreds.releaseRead(c.SecretName)
	sctx, row := secretstore.SiteAudited(ctx)
	*row = secretstore.Row{Store: sec.Name(), Name: c.SecretName} // the version's name even when the store fails before it notes the row
	raw, err := sec.Get(sctx, c.SecretName)
	if errors.Is(err, secretstore.ErrNotFound) && (c.State == types.ListCredentialWriting || c.State == types.ListCredentialRetired) {
		return false // a writing version's secret may not exist yet, and a retired one's may be deleted
	}
	var blob listCredBlob
	if err == nil && (json.Unmarshal(raw, &blob) != nil || !maskableServiceSecret(blob.Token)) {
		err = errListCredNoToken
	}
	s.listCreds.noteRead(c.SecretName, err)
	if !failedBefore || err == nil {
		outcome := "success"
		if err != nil {
			outcome = "failure"
		}
		data := withStoreRow(map[string]any{"purpose": string(secretstore.PurposeEgressListMask), "owner": ""}, row)
		s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "wardynd", "secret.read", secretstore.AuditText(c.SecretName), outcome, mustJSON(data)))
	}
	if err != nil {
		slog.WarnContext(ctx, "api: a list source credential could not be read to mask it; retried next sweep", slog.String("class", listCredErrClass(err)))
		return false
	}
	if err := s.registerListCredMask(gen, c.SecretName, blob.Token); err != nil {
		slog.WarnContext(ctx, "api: a list source credential could not be masked; retried next sweep", slog.String("class", listCredErrClass(err)))
		return false
	}
	return true
}

// heldListCredentials is the versions pending list-source changes name, which the sweep keeps.
func (s *Server) heldListCredentials(ctx context.Context) (map[uuid.UUID]bool, error) {
	changes, err := s.cfg.Store.ListGovernanceChanges(ctx, types.GovernanceChangePending)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID]bool{}
	for _, ch := range changes {
		if ch.TargetKind != govKindEgressListSource {
			continue
		}
		var held listSourceChange
		if decodeHeldPayload(ch.Payload, &held) == nil && held.Body != nil && held.Body.CredentialID != nil {
			out[*held.Body.CredentialID] = true
		}
	}
	return out, nil
}

// MaskListSourceCredentials is the mask half of reconcileListSourceCredentials, which changes nothing and records only
// the secret.read of a version it reads. The daemon runs
// it on every replica at boot and each minute, so each masks a version another replica staged: a mask is held per
// process.
func (s *Server) MaskListSourceCredentials(ctx context.Context) error {
	if _, ok := s.cfg.Store.(store.ListSourceStore); !ok {
		return nil
	}
	return s.listCredPass(ctx, false)
}

// RefreshListSources is the refresher's tick: the version sweep and mask reconcile, then each source whose interval
// has passed, one at a time. A source's fetch or parse failure is its status; a store error, a refused audit
// preparation or a refresh that kept meeting changes is this tick's error, the other sources are still tried, and
// that source is due again at the next tick. It returns how many sources were refreshed without an error.
func (s *Server) RefreshListSources(ctx context.Context) (int, error) {
	ls, ok := s.cfg.Store.(store.ListSourceStore)
	if !ok {
		return 0, nil
	}
	if err := s.reconcileListSourceCredentials(ctx); err != nil {
		return 0, err
	}
	due, err := ls.ListEgressListSourcesDue(ctx, s.cfg.Now().UTC())
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, src := range due {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if err := s.refreshListSource(ctx, src); err != nil {
			errs = append(errs, fmt.Errorf("list source %s: %w", src.Name, err))
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// listCredRuntime is this process's note of the version secrets it has masked and retired.
type listCredRuntime struct {
	mu     sync.Mutex
	masked map[string]bool
	// evicted is the versions whose mask this process retired, and when. An entry stays for the life of the process;
	// only a retirement that could not be repeated (registerListCredMask) drops it, and that notes the name masked
	// under the same lock, so claimRead refuses the name throughout.
	evicted map[string]time.Time
	// readFailed is the versions whose last mask read failed, whose next failure is not recorded again.
	readFailed map[string]bool
	// reading is the versions a mask pass is reading now.
	reading map[string]bool
}

// claimRead claims the mask read of name for one pass and reports whether the last one failed. claimed is false
// while another pass holds the claim, and once the name is masked here, with masked true: a pass that saw the name
// unmasked may reach it after another pass read and masked it. It is false too, with masked false, once this process
// retired the name's mask: a pass that saw a retired version unmasked may reach it after another pass read it,
// recorded the read and retired it, and a version never leaves retirement, so no later read is owed. A name is never
// reused (each version's is new at staging), so this never refuses a new version. releaseRead ends a claim.
func (r *listCredRuntime) claimRead(name string) (failedBefore, masked, claimed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.masked[name] {
		return false, true, false
	}
	if _, retired := r.evicted[name]; retired || r.reading[name] {
		return false, false, false
	}
	if r.reading == nil {
		r.reading = map[string]bool{}
	}
	r.reading[name] = true
	return r.readFailed[name], false, true
}

func (r *listCredRuntime) releaseRead(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.reading, name)
}

// noteRead notes the outcome of a mask read of name.
func (r *listCredRuntime) noteRead(name string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		delete(r.readFailed, name)
		return
	}
	if r.readFailed == nil {
		r.readFailed = map[string]bool{}
	}
	r.readFailed[name] = true
}
