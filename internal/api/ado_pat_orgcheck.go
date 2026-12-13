// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// ado_pat_orgcheck.go is "Check organisation settings" for a minted_pat row: the evidence an admin needs before people's runs
// depend on it. Wardyn cannot read an organisation's token policies, so the check tries them with the admin's own connection: (1)
// the stored grant must hold both token permissions; (2) canary 1, a vso.profile token for the row's longest token life, must be
// created (then revoked at once); refused with the lifespan violation means the row's life is above the organisation's maximum;
// (3) canary 2, the same for 364 days, is the lifespan probe: the organisation policy is "on" ONLY when Azure DevOps answers
// patLifespanPolicyViolation; a created token means "off" (and is revoked at once); anything else, invalidValidTo included, is
// "unknown", never read as on. 364 rather than 366 days: a year is Azure DevOps' own ceiling on every tenant, so a longer canary
// is refused whatever the policy says. Each canary is one "token created" email to the admin, which is why the check runs only
// when an admin asks for it.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// adoOrgCheckCanaryLife is canary 2's life: under the one-year ceiling, far
// above any lifespan policy worth having.
const adoOrgCheckCanaryLife = 364 * 24 * time.Hour

// adoOrgCheckTokenName is the display name both canaries carry, so the admin
// can tell them apart from a run's in Azure DevOps.
const adoOrgCheckTokenName = "Wardyn organisation check"

// The check's answers.
const (
	adoOrgCheckGranted  = "granted"
	adoOrgCheckMissing  = "missing"
	adoOrgCheckAccepted = "accepted"
	adoOrgCheckRefused  = "refused"
	adoOrgCheckOn       = "on"
	adoOrgCheckOff      = "off"
	adoOrgCheckUnknown  = "unknown"
)

// adoOrgCheckResult is the check's answer. An empty TokenLife or Lifespan
// means that step was not reached.
type adoOrgCheckResult struct {
	CheckedAt    time.Time `json:"checked_at"`
	Organisation string    `json:"organisation"`
	PATMaxHours  int       `json:"pat_max_hours"`
	// Permissions: granted | missing — the stored grant's token permissions.
	Permissions string `json:"permissions"`
	// TokenLife: accepted | refused — canary 1, a token of PATMaxHours.
	TokenLife string `json:"token_life,omitempty"`
	// Refusal is canary 1's reasonADOPAT* when it was refused.
	Refusal string `json:"refusal,omitempty"`
	// Lifespan: on | off | unknown — the organisation's maximum token lifespan
	// policy, from canary 2.
	Lifespan string `json:"lifespan,omitempty"`
	// LifespanError is what Azure DevOps answered canary 2 with when that
	// left Lifespan unknown: its patTokenError, or the HTTP status when it
	// named none. Never a token.
	LifespanError string `json:"lifespan_error,omitempty"`
	// Unrevoked names canaries Wardyn created and could not revoke: the admin
	// revokes them under Personal access tokens.
	Unrevoked []string `json:"unrevoked,omitempty"`
}

// mountADOOrgCheckRoute mounts the check on the operator tier, beside the
// provider rows it checks.
func (s *Server) mountADOOrgCheckRoute(operatorOnly chi.Router) {
	operatorOnly.Post("/workspace-providers/git/{id}/org-check", s.handleADOOrgCheck)
}

// handleADOOrgCheck serves POST /workspace-providers/git/{id}/org-check,
// optionally ?organisation= when the row's base URL names none.
//
// D-6: an unknown row, a row that is not Azure DevOps, not minted_pat, or not
// the deployment's sign-in row, are all answered identically.
func (s *Server) handleADOOrgCheck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	subject := oidcHumanFromContext(ctx)
	if subject == "" {
		writeErrorReason(w, http.StatusForbidden, reasonADOSignInNoSession,
			"The organisation check uses your own Azure DevOps connection, so it must be run from a signed-in browser session")
		return
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		writeServerError(w, r, "read site config", err)
		return
	}
	row, cfg, ok, err := s.adoOrgCheckRow(ctx, sc, chi.URLParam(r, "id"))
	switch {
	case err != nil:
		writeServerError(w, r, "read the Azure DevOps sign-in configuration", err)
		return
	case !ok:
		writeErrorReason(w, http.StatusNotFound, reasonADOOrgCheckUnknownRow, "No Azure DevOps row that creates tokens has that id")
		return
	case cfg.ClientSecret == "" || errors.Is(cfg.validate(), ErrADOMintNeedsSecret):
		writeErrorReason(w, http.StatusConflict, ReasonADOPATNeedsConsoleApp, adoPATNeedsConsoleAppRefusal)
		return
	}
	org := r.URL.Query().Get("organisation")
	if org == "" {
		org = adoRowOrganisation(row)
	}
	if _, valid := adoOrganisationLabel(org); !valid || !rowServesOrganisation(row, org) {
		writeErrorReason(w, http.StatusBadRequest, reasonADOOrgCheckOrganisation,
			"Name the Azure DevOps organisation to check (?organisation=): this row's address names none, or not that one")
		return
	}
	res, err := s.runADOOrgCheck(ctx, cfg, subject, org, row.Entra.PATHours())
	if err != nil {
		class := ADOEntraClassify(err)
		status, body := adoResolveFailureAnswer(class)
		if len(res.Unrevoked) > 0 {
			body += adoOrgCheckUnrevokedNote(res.Unrevoked)
			s.recordADOOrgCheckFailure(ctx, subject, row.ID, org, res.Unrevoked)
		}
		writeErrorReason(w, status, string(class), body)
		return
	}
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorHuman, subject, adoPATAuditOrgCheck, row.ID, "success", mustJSON(res)))
	writeJSON(w, http.StatusOK, res)
}

// adoOrgCheckRow is the row the check may run on: an enabled minted_pat Azure
// DevOps row that is this deployment's sign-in row. ok=false for every other
// id, whatever the reason (D-6).
func (s *Server) adoOrgCheckRow(ctx context.Context, sc types.SiteConfig, id string) (types.GitProvider, ADOEntraConfig, bool, error) {
	row, found := gitProviderRowByID(sc, id)
	if !found || row.Kind != types.GitProviderAzureDevOps || row.Entra == nil ||
		row.Entra.TokenMode != types.ADOTokenModeMintedPAT || s.cfg.ADOEntra == nil {
		return types.GitProvider{}, ADOEntraConfig{}, false, nil
	}
	cfg, found, err := s.cfg.ADOEntra(ctx)
	if err != nil || !found || cfg.RowID != row.ID {
		return types.GitProvider{}, ADOEntraConfig{}, false, err
	}
	return row, cfg, true, nil
}

// adoRowOrganisation is the first organisation a row's base URLs name, or "".
func adoRowOrganisation(row types.GitProvider) string {
	for _, raw := range row.BaseURLs {
		if org, ok := adoOrganisationOf(raw); ok {
			return org
		}
	}
	return ""
}

// runADOOrgCheck runs the three steps. An error is a redemption failure other
// than missing consent (not connected, a dead sign-in, an outage): nothing was
// learned about the organisation.
func (s *Server) runADOOrgCheck(ctx context.Context, cfg ADOEntraConfig, owner, org string, hours int) (adoOrgCheckResult, error) {
	now := s.cfg.Now()
	res := adoOrgCheckResult{CheckedAt: now.UTC(), Organisation: org, PATMaxHours: hours, Permissions: adoOrgCheckGranted}
	if _, err := s.mintAccess(ctx, cfg, owner); errors.Is(err, ErrADOEntraConsentRequired) {
		res.Permissions = adoOrgCheckMissing
		return res, nil
	} else if err != nil {
		return adoOrgCheckResult{}, err
	}

	refusal, err := s.adoOrgCheckCanary(ctx, cfg, owner, org, now.Add(time.Duration(hours)*time.Hour), &res)
	switch {
	case err != nil:
		// A canary created before the failure and not revoked stays on the answer.
		return adoOrgCheckResult{Unrevoked: res.Unrevoked}, err
	case refusal == nil:
		res.TokenLife = adoOrgCheckAccepted
	case refusal.PatTokenError == adoPATErrLifespan:
		// The row's own life is over the policy's maximum: the policy is on,
		// measured by the one answer that means it.
		res.TokenLife, res.Refusal, res.Lifespan = adoOrgCheckRefused, refusal.Reason(), adoOrgCheckOn
		return res, nil
	default:
		res.TokenLife, res.Refusal, res.Lifespan = adoOrgCheckRefused, refusal.Reason(), adoOrgCheckUnknown
		return res, nil
	}

	switch refusal, err = s.adoOrgCheckCanary(ctx, cfg, owner, org, now.Add(adoOrgCheckCanaryLife), &res); {
	case err == nil && refusal == nil:
		res.Lifespan = adoOrgCheckOff
	case err == nil && refusal.PatTokenError == adoPATErrLifespan:
		res.Lifespan = adoOrgCheckOn
	default:
		res.Lifespan = adoOrgCheckUnknown
		if refusal != nil {
			res.LifespanError = adoOrgCheckAnswer(refusal)
		}
	}
	return res, nil
}

// adoOrgCheckUnrevokedNote is the sentence a failed check adds when a canary it created is still live at
// Azure DevOps: the authorization ids to revoke by hand. An id names a token, it is not the token.
func adoOrgCheckUnrevokedNote(ids []string) string {
	return " A check token could not be revoked and is still live; revoke it under Personal access tokens: " + strings.Join(ids, ", ") + "."
}

// recordADOOrgCheckFailure records a failed check that left canaries unrevoked, on a context that outlives
// the request, so the ids to revoke are on record whatever became of the request.
func (s *Server) recordADOOrgCheckFailure(ctx context.Context, owner, rowID, org string, unrevoked []string) {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoPATTimeout)
	defer cancel()
	s.recordAudit(actx, s.auditEvent(nil, types.ActorHuman, owner, adoPATAuditOrgCheck, rowID, "failure",
		mustJSON(map[string]any{"organisation": org, "unrevoked": unrevoked})))
}

// adoOrgCheckAnswer is how a refused canary is named to the admin: Azure
// DevOps' own patTokenError, else its HTTP status. The service-error text is
// left out: it is free text that can name people.
func adoOrgCheckAnswer(e *adoPATError) string {
	if e.PatTokenError != "" && e.PatTokenError != "none" {
		return e.PatTokenError
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

// adoOrgCheckCanary creates one vso.profile token valid to validTo and revokes
// it at once. (nil, nil) when it was created; the refusal when Azure DevOps
// refused it; an error when the call did not complete.
func (s *Server) adoOrgCheckCanary(ctx context.Context, cfg ADOEntraConfig, owner, org string, validTo time.Time, res *adoOrgCheckResult) (*adoPATError, error) {
	// The create runs on a context that outlives the request, as the revoke
	// does: an admin who closes the tab mid-create must not leave a created
	// canary (364 days for canary 2) behind with no one to revoke it.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*adoPATTimeout)
	defer cancel()
	pat, err := s.createADOPAT(cctx, cfg, owner, org, adoPATRequest{DisplayName: adoOrgCheckTokenName, Scope: "vso.profile", ValidTo: validTo}, false)
	var perr *adoPATError
	if errors.As(err, &perr) {
		return perr, nil
	} else if err != nil {
		// A created token whose masking could not be recorded was not handed out
		// but is live at Azure DevOps: revoke it, or list it as unrevoked.
		if pat.AuthorizationID != "" {
			s.revokeADOOrgCheckCanary(ctx, cfg, owner, org, pat.AuthorizationID, res)
		}
		return nil, err
	}
	s.revokeADOOrgCheckCanary(ctx, cfg, owner, org, pat.AuthorizationID, res)
	return nil, nil
}

// revokeADOOrgCheckCanary revokes a canary on a context that outlives the
// request: a browser that disconnected after the create must never leave a
// live token in the admin's name (canary 2 lives 364 days).
func (s *Server) revokeADOOrgCheckCanary(ctx context.Context, cfg ADOEntraConfig, owner, org, authorizationID string, res *adoOrgCheckResult) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoPATTimeout)
	defer cancel()
	if rerr := s.revokeADOPAT(rctx, cfg, owner, org, authorizationID); rerr != nil {
		res.Unrevoked = append(res.Unrevoked, authorizationID)
		// A fresh bounded context, so the row is written whatever became of the revoke's own.
		actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), adoPATTimeout)
		defer acancel()
		s.recordAudit(actx, s.auditEvent(nil, types.ActorHuman, owner, adoPATAuditRevokeFailed, cfg.RowID, "failure",
			mustJSON(map[string]any{"authorization_id": authorizationID, "organisation": org, "reason": "org_check"})))
	}
}
