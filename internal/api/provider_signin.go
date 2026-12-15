// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The sign-in doors keyed by model provider (MP-13). POST
// /model-providers/{id}/sign-in launches the login sandbox for a bedrock_sso or
// anthropic_subscription provider; its capture lands in the caller's own
// namespace under that provider's UID-keyed name (wardyn-provider-<uid>-sso or
// -oauth), never the roster's harness name and never the operator's. An AWS
// sign-in is stored by the sandbox's own helper upload (ssotoken.go, bound to
// the provider as it read at launch); a Claude sign-in by PUT on the same path,
// with the setup-token the sandbox printed, bound to that sign-in's own run.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	mpsNoBlock     = "This install has no model providers yet — ask your admin to add one under Settings → Model providers"
	mpsTyped       = "%q is connected with your own key or token, not by signing in"
	mpsOff         = "Model provider %q is turned off, so there is nothing to sign in to"
	mpsNoPortal    = "Model provider %q has no AWS access portal or region set — ask your admin to set them before you sign in"
	mpsAccounts    = "Model provider %q serves models in more than one AWS account and pins none — ask your admin to pin the account and role before you sign in"
	mpsNoImage     = "Signing in to Claude needs the Claude Code sign-in image, which this install hasn't built yet. See Operations → Claude sign-in image."
	mpsPreview     = "Exit the user view to sign in — the capture would land on your own identity."
	mpsUnreadable  = "Wardyn couldn't read its model providers just now — nothing was started. Try again in a moment."
	mpsCaptureBody = `Body must be {"run_id":"<your sign-in run>","token":"<the claude setup-token output>"}`
	mpsAWSByHelper = "%q stores your AWS sign-in itself when you finish it in the sign-in sandbox — there is nothing to paste"
	mpsNotYourRun  = "That is not a Claude sign-in you started for model provider %q — start the sign-in again"
	// The upload's refusals for a provider sign-in (handleUploadSSOToken); the
	// second is the Claude PUT's too.
	mpsCaptureNotOwner = "This sign-in was started by someone else, so it cannot be stored for you — start the sign-in again"
	mpsCaptureChanged  = "The model provider this sign-in was for was removed, changed or re-addressed while it was open — start the sign-in again"
)

// loginTarget is what a login sandbox signs in for: the access portal, SSO
// region and pin it is seeded with and an AWS upload binds to, whose namespace
// the capture lands in, and — on the provider door only — the model provider.
type loginTarget struct {
	startURL string
	region   string
	pin      awsSSOPin
	scope    awsSSOScope
	provider *types.ModelProvider
	model    string // signInModel's, on the provider door
	// cliComponent is the AWS CLI org row a sign-in through its own door is
	// for (cli_aws_signin.go); the capture lands under that row's id.
	cliComponent string
}

// stampProvider adds the provider or CLI row half of harness.login.start (the
// stamp an upload binds to).
func (t loginTarget) stampProvider(stamp map[string]any) {
	if t.cliComponent != "" {
		stamp["cli_component_id"], stamp["sso_region"] = t.cliComponent, t.region
	}
	if t.provider == nil {
		return
	}
	stamp["model_provider"], stamp["model_provider_uid"] = t.provider.ID, t.provider.UID
	stamp["model_provider_address"] = providerAddressDigest(*t.provider)
	stamp["sso_region"], stamp["model"] = t.region, t.model
}

// signInModel is the model whose account an unpinned AWS sign-in's session is
// bound to (bindCaptureToPin), from the harnesses on p the caller may launch:
// one that names an account when any does. ok=false: two name different
// accounts, which no one session can serve.
func signInModel(p types.ModelProvider, launchable []string) (model string, ok bool) {
	for _, h := range p.Harnesses {
		if !slices.Contains(launchable, h.Harness) {
			continue
		}
		have, next := bedrockModelAccount(model), bedrockModelAccount(h.Model)
		switch {
		case model == "" || (have == "" && next != ""):
			model = h.Model
		case next != "" && next != have:
			return model, false
		}
	}
	return model, true
}

// withModelProvider adds model_provider to an audit datum when there is one.
func withModelProvider(data map[string]any, id string) map[string]any {
	if id != "" {
		data["model_provider"] = id
	}
	return data
}

// reauthScopeForRun is the scope whose stored session answers run's AWS
// sign-in holds: the chosen provider's own name. ok=false: the run chose no
// provider, or its provider is gone or no longer an AWS sign-in, so nothing can
// answer.
func reauthScopeForRun(sc types.SiteConfig, run types.AgentRun, owner string) (awsSSOScope, bool) {
	p, ok := modelProviderByID(sc.ModelProviders, run.ModelProviderID)
	if !ok || p.Kind != types.ModelProviderBedrockSSO {
		return awsSSOScope{}, false
	}
	return chosenProvider{provider: p, owner: owner}.awsScope(), true
}

// storeProviderSignIn stores an AWS provider sign-in only while its provider
// is still the one the sign-in was launched for: same UID and kind, same
// address (rule 8's, digested), region, portal and pin. Under the site-config lock,
// which rule 8's purge also holds, so a purge can never land between the check
// and the write and leave a session behind for an old address. changed=true:
// refused, nothing stored.
func (s *Server) storeProviderSignIn(ctx context.Context, stamp loginRunStamp, scope awsSSOScope, blob awsSSOBlob) (bool, error) {
	ctx, unlock, err := s.lock(ctx, db.SiteConfigLockClass)
	if err != nil {
		return false, err
	}
	defer unlock()
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return false, fmt.Errorf("read model providers: %w", err)
	}
	p, ok := modelProviderByID(sc.ModelProviders, stamp.ModelProvider)
	b := providerBedrockSettings(p)
	if !ok || p.UID != stamp.ModelProviderUID || p.Kind != types.ModelProviderBedrockSSO ||
		providerAddressDigest(p) != stamp.ModelProviderAddress || b.Region != stamp.SSORegion || b.SSOStartURL != stamp.SSOStartURL ||
		b.SSOAccountID != stamp.SSOAccountID || b.SSORoleName != stamp.SSORoleName {
		return true, nil
	}
	return false, s.storeAWSSSOBlob(ctx, scope, blob)
}

// mountProviderSignInRoutes registers the sign-in doors on the authenticated
// group: every person, admins included, signs in for themselves, and the
// handlers decide who may.
func (s *Server) mountProviderSignInRoutes(r chi.Router) {
	r.Post("/model-providers/{id}/sign-in", s.handleProviderSignIn)
	r.Put("/model-providers/{id}/sign-in", s.handleProviderSignInCapture)
	r.Get("/model-providers/{id}/sign-in", s.handleProviderSignInState)
	r.Post("/model-providers/{id}/sign-in/choice", s.handleProviderSignInChoice)
}

// signInProvider reads the provider {id} names as this caller may sign in to
// it, from sc: the block must exist; the provider must serve an agent the
// caller may launch (capAgent — the /setup/status projection's own rule, so a
// provider the caller cannot see is a 404) and be granted by capModelProvider
// (a 404 too, denyProviderAsMissing);
// and it must be on and a sign-in kind. Returns its login convention and the
// harnesses on it the caller may launch. ok=false: the refusal is written.
func (s *Server) signInProvider(w http.ResponseWriter, r *http.Request, sc types.SiteConfig) (types.ModelProvider, harnessLogin, []string, bool) {
	id := chi.URLParam(r, "id")
	if sc.ModelProviders == nil {
		writeErrorReason(w, http.StatusConflict, reasonProviderSignInNoBlock, mpsNoBlock)
		return types.ModelProvider{}, harnessLogin{}, nil, false
	}
	p, ok := modelProviderByID(sc.ModelProviders, id)
	var launchable []string
	if ok {
		rows := s.setupModelProviders(r.Context(), sc)
		i := slices.IndexFunc(rows, func(v SetupModelProvider) bool { return v.ID == id })
		if ok = i >= 0; ok {
			launchable = rows[i].Harnesses
		}
	}
	if !ok {
		writeErrorReason(w, http.StatusNotFound, reasonModelProviderNotFoundEntity, fmt.Sprintf(mpcNotFound, id))
		return types.ModelProvider{}, harnessLogin{}, nil, false
	}
	if s.denyProviderAsMissing(w, r, p.ID, "model_provider.sign_in") {
		return types.ModelProvider{}, harnessLogin{}, nil, false
	}
	login := map[types.ModelProviderKind]string{
		types.ModelProviderBedrockSSO: awsSSOProvider, types.ModelProviderAnthropicSubscription: "anthropic",
	}[p.Kind]
	hl, ok := harnessLoginByProvider(login)
	switch {
	case !ok:
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonProviderSignInUntyped, fmt.Sprintf(mpsTyped, p.ID))
		return types.ModelProvider{}, harnessLogin{}, nil, false
	case p.Disabled:
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonProviderSignInDisabled, fmt.Sprintf(mpsOff, p.ID))
		return types.ModelProvider{}, harnessLogin{}, nil, false
	}
	return p, hl, launchable, true
}

// providerSignInTarget authorizes the caller's own sign-in for one provider
// and reads what it is for: everything comes from the provider record (an AWS
// start URL, region and pin are admin-owned), for the caller's own namespace
// under the provider's UID. Every door on the path runs it. ok=false: the
// refusal is written.
func (s *Server) providerSignInTarget(w http.ResponseWriter, r *http.Request) (loginTarget, harnessLogin, bool) {
	owner := s.credentialOwner(w, r)
	if owner == "" {
		return loginTarget{}, harnessLogin{}, false
	}
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonProviderSignInConfigUnreadable, mpsUnreadable)
		return loginTarget{}, harnessLogin{}, false
	}
	p, hl, launchable, ok := s.signInProvider(w, r, sc)
	if !ok {
		return loginTarget{}, harnessLogin{}, false
	}
	// After the authorization: a capture here would land on the previewing
	// admin's own namespace.
	if previewHidesOwnCredential(r.Context()) {
		writeErrorReason(w, http.StatusConflict, reasonProviderSignInPreviewBlocked, mpsPreview)
		return loginTarget{}, harnessLogin{}, false
	}
	model, oneAccount := signInModel(p, launchable)
	t := loginTarget{scope: chosenProvider{provider: p, owner: owner}.awsScope(), provider: &p, model: model}
	if hl.regionalSSOEgress {
		b := providerBedrockSettings(p)
		t.startURL, t.region = b.SSOStartURL, b.Region
		t.pin = awsSSOPin{AccountID: b.SSOAccountID, RoleName: b.SSORoleName}
		if t.region == "" || validateSSOStartURL(t.startURL) != nil {
			writeErrorReason(w, http.StatusUnprocessableEntity, reasonProviderSignInNoPortal, fmt.Sprintf(mpsNoPortal, p.ID))
			return loginTarget{}, harnessLogin{}, false
		}
		// A pin outranks the model's account (bindCaptureToPin); unpinned, one
		// session must serve every model the caller may run here.
		if !oneAccount && !t.pin.set() {
			writeErrorReason(w, http.StatusUnprocessableEntity, reasonProviderSignInAccountAmbiguous, fmt.Sprintf(mpsAccounts, p.ID))
			return loginTarget{}, harnessLogin{}, false
		}
	}
	return t, hl, true
}

// handleProviderSignIn starts the caller's own sign-in for one provider:
//
//	POST /api/v1/model-providers/{id}/sign-in
//
// No body. An AWS sign-in on WARDYN_AWS_SIGNIN=server runs in wardynd
// (startAWSSignIn) and answers the verification link and code; otherwise a
// sign-in sandbox is launched and the answer is its run id as soon as the run
// exists (harnesscred_launch.go).
func (s *Server) handleProviderSignIn(w http.ResponseWriter, r *http.Request) {
	t, hl, ok := s.providerSignInTarget(w, r)
	if !ok {
		return
	}
	if hl.regionalSSOEgress && s.cfg.AWSSignInServer {
		s.startAWSSignIn(w, r, t)
		return
	}
	if !hl.regionalSSOEgress && !claudeSignInImageResolves(r.Context(), s.cfg.AgentImages, s.cfg.Runner) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonProviderSignInNoImage, mpsNoImage)
		return
	}
	_, actor := actorFromRequest(r)
	run, dispatch, err := s.launchHarnessLoginRun(r.Context(), actor, hl, t)
	if err != nil {
		if errors.Is(err, errRecordCeilingLimit) {
			writeErrorReasonPolicy(w, http.StatusForbidden, reasonRecordCeilingLimit, strings.TrimPrefix(err.Error(), errRecordCeilingLimit.Error()+": "), recordCeilingRef(err), recordCeilingKnob(err))
			return
		}
		if errors.Is(err, errSignInBusy) {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonCaptureSignInBusy, signInBusyRefusal)
			return
		}
		writeServerError(w, r, "launch login sandbox", err)
		return
	}
	// Answer first, then finish the launch. WithoutCancel keeps the request's
	// values while dropping the deadline that dies with this response;
	// goBackground, not a bare `go`, so an orderly shutdown waits for it
	// instead of cutting it off mid-dispatch.
	writeJSON(w, http.StatusOK, harnessLoginResponse{RunID: run.ID.String(), State: string(run.State)})
	ctx := context.WithoutCancel(r.Context())
	s.goBackground(func() { s.finishHarnessLoginLaunch(ctx, run, dispatch) })
}

type providerSignInCapture struct {
	RunID string `json:"run_id"`
	Token string `json:"token"`
}

// handleProviderSignInCapture stores the caller's own Claude sign-in for one
// provider — the setup-token their sign-in sandbox printed:
//
//	PUT /api/v1/model-providers/{id}/sign-in  {"run_id": "...", "token": "..."}
//
// Bound to that sign-in: run_id must be a Claude login run this caller
// launched through this door for this provider (its harness.login.start
// stamp names both), and not one a newer sign-in replaced. Stored under
// wardyn-provider-<uid>-oauth in the caller's own namespace only; write-only.
func (s *Server) handleProviderSignInCapture(w http.ResponseWriter, r *http.Request) {
	owner := s.credentialOwner(w, r)
	if owner == "" {
		return
	}
	r, ok := s.beginRequestWrite(w, r, owner)
	if !ok {
		return
	}
	var body providerSignInCapture
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, 16<<10), &body, false); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonProviderSignInCaptureBodyInvalid, mpsCaptureBody)
		return
	}
	runID, err := uuid.Parse(body.RunID)
	if err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonProviderSignInCaptureBodyInvalid, mpsCaptureBody)
		return
	}
	token := strings.TrimSpace(body.Token)
	// Under the site-config lock, like the key door: the UID read here is still the
	// provider's when the write lands, since rule 8's purge holds it too.
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonProviderSignInConfigUnreadable, mpsUnreadable)
		return
	}
	p, hl, _, ok := s.signInProvider(w, r, sc)
	if !ok {
		return
	}
	if hl.captureViaHelper {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonProviderSignInAWSByHelper, fmt.Sprintf(mpsAWSByHelper, p.ID))
		return
	}
	if previewHidesOwnCredential(r.Context()) {
		writeErrorReason(w, http.StatusConflict, reasonProviderSignInPreviewBlocked, mpsPreview)
		return
	}
	if msg := harnessPasteRefusal(hl, token); msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonHarnessPasteInvalid, msg)
		return
	}
	if !s.ownProviderSignInRun(w, r, runID, hl, p, owner) {
		return
	}
	name := providerSecretName(p.UID, providerOAuthPart)
	raw, _ := json.Marshal(managedCredBlob{Token: token, CapturedAt: s.cfg.Now().UTC(), SourceRunID: runID.String()})
	// Masked for the sign-in run's own capture only, not process-wide: the
	// bytes are the caller's choice (the prefix guard is shape, not proof), and
	// the sink masks the token for every run it is injected into. Recorded
	// before it is stored, so a token that cannot be masked is never kept.
	if err := s.maskInjected(runID, []byte(token)); err != nil {
		slog.WarnContext(r.Context(), "wardynd: a pasted sign-in token could not be recorded for masking", slog.Any("err", err))
		writeErrorReason(w, authz.EffectUnavailable.Status(), string(authz.ReasonMaskStateUnavailable), maskStateSentence)
		return
	}
	if err := s.putOwned(r.Context(), owner, func(ctx context.Context) error { return s.cfg.Secrets.For(owner).Put(ctx, name, raw) }); err != nil {
		s.auditRowNotWritten(r.Context(), err, actorTypeFromRequest(r), principalFromRequest(r), owner, name)
		writeServerError(w, r, "store model provider sign-in", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(&runID, actorTypeFromRequest(r), principalFromRequest(r),
		"harness.credential.capture", name, "success", mustJSON(map[string]any{
			"provider": hl.provider, "source": "paste", "owner": owner,
			"credential_source": string(types.CredentialSourcePerUser), "model_provider": p.ID,
		})))
	w.WriteHeader(http.StatusNoContent)
	// The sign-in sandbox still holds the token the person copied from it (its
	// own credential file, the pane's scrollback): it goes with the sandbox.
	s.killSignInRunAfterCapture(r.Context(), runID, owner)
}

// ownProviderSignInRun reports whether runID is a live Claude sign-in this
// caller launched through the provider door for p, while p still has the
// address it had then (rule 8: a sign-in given for one address must not land
// after the purge). Everything it compares is server-written at launch (the
// run row and its harness.login.start stamp). ok=false: the refusal is
// written.
func (s *Server) ownProviderSignInRun(w http.ResponseWriter, r *http.Request, runID uuid.UUID, hl harnessLogin, p types.ModelProvider, owner string) bool {
	run, err := s.cfg.Store.GetRun(r.Context(), runID)
	if err != nil || run.Task != harnessLoginTask || run.Agent != hl.agent {
		writeErrorReason(w, http.StatusConflict, reasonProviderSignInNotYourRun, fmt.Sprintf(mpsNotYourRun, p.ID))
		return false
	}
	stamp, err := s.loginRunStamp(r.Context(), runID)
	if err != nil {
		writeServerError(w, r, "read sign-in run", err)
		return false
	}
	if stamp.ModelProviderUID != p.UID || stamp.Owner != owner {
		writeErrorReason(w, http.StatusConflict, reasonProviderSignInNotYourRun, fmt.Sprintf(mpsNotYourRun, p.ID))
		return false
	}
	if stamp.ModelProviderAddress != providerAddressDigest(p) {
		writeErrorReason(w, http.StatusConflict, reasonProviderSignInCaptureChanged, mpsCaptureChanged)
		return false
	}
	if run.State == types.RunKilled {
		writeErrorReason(w, http.StatusConflict, reasonCaptureRunKilled, ssoTokenRunKilledRefusal)
		return false
	}
	return true
}
