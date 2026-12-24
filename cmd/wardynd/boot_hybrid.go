// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// secretOrgDeviceCredential holds this laptop's federation.Credential. Reserved
// in internal/api and internal/broker (TestPlatformSecretsAreReservedEverywhere).
const secretOrgDeviceCredential = "wardyn-org-device-credential"

// bootHybrid is hybrid enrolment's boot step (issue #103): with no org URL it
// does nothing and returns nil. Otherwise it loads the stored device
// credential, or enrols with the enrolment token and stores one, then starts
// the audit forwarder on rootCtx and returns it.
//
// The returned Forwarder's goroutine runs until rootCtx ends; a caller that
// cancels rootCtx (a test's own cancel, or the daemon's shutdown) must join it
// via <-fwd.Done() before treating that as complete — see serveAndShutdown and
// issue #1131, where a test that only cancelled and returned left the
// forwarder still logging when a later test swapped the process logger.
//
// Every failure refuses the boot rather than running unenrolled: no credential
// and no token names the token; an enrolment that fails — the org unreachable
// included — is left to the service manager's restart and the desktop converge
// job, the way OIDC discovery already is.
//
// A token whose hash differs from the one the stored credential was bought
// with is a fresh token, so the laptop re-enrols: that is how a revoked device
// comes back. The spent token MDM leaves in secret.env matches, and changes
// nothing. A new device identity starts an empty chain at the organisation, so
// the cursor goes back to 0, the revoked mark clears, and the whole local table
// is pushed again. Re-enrolment is the ONLY thing that clears that mark: a
// laptop the organisation revoked comes back up still refusing new runs, the
// organisation reachable or not.
//
// The stored credential is also bound to the WARDYN_ORG_URL it was enrolled at
// (Credential.OrgURLSHA256): pointed at another URL it is not used, so the wdd_
// bearer never goes to a host the enrolment did not name, and the laptop
// re-enrols there with the enrolment token or refuses to start. A credential
// stored before that field existed has no hash; it is adopted, not refused —
// the URL configured at this boot is recorded on it, since refusing would
// strand every enrolled laptop whose spent token cannot enrol again.
func bootHybrid(ctx, rootCtx context.Context, orgURL, enrolToken string, secrets bootKeyStore, st federation.Store, rec audit.Recorder) (*federation.Forwarder, error) {
	if orgURL == "" {
		return nil, nil
	}
	slog.Warn("wardynd: WARDYN_ORG_URL (enrolment into an org control plane) is deprecated and is removed in 1.0; " +
		"use a client-mode runner claimed by its owner instead (docs/operations/hybrid-laptops.md)")
	client := federation.NewClient(orgURL)
	orgHash := federation.OrgURLSHA256(orgURL)
	boundElsewhere := false
	raw, err := loadOrCreateSecret(ctx, secrets, secretOrgDeviceCredential,
		func(b []byte) bool {
			c, ok := parseOrgCredential(b)
			boundElsewhere = ok && c.OrgURLSHA256 != "" && c.OrgURLSHA256 != orgHash
			return ok && !boundElsewhere && (enrolToken == "" || c.EnrolmentTokenSHA256 == federation.TokenSHA256(enrolToken))
		},
		func() ([]byte, error) {
			if enrolToken == "" {
				if boundElsewhere {
					return nil, errors.New("refusing to start: the stored org credential was enrolled at a different WARDYN_ORG_URL " +
						"and WARDYN_ORG_ENROLMENT_TOKEN is unset — restore the original URL, or deliver an enrolment token the new organisation minted")
				}
				return nil, errors.New("refusing to start: WARDYN_ORG_URL is set but this device holds no org credential " +
					"and WARDYN_ORG_ENROLMENT_TOKEN is unset — deliver an enrolment token an org admin minted")
			}
			resp, err := client.Enrol(ctx, enrolToken)
			if err != nil && boundElsewhere {
				return nil, fmt.Errorf("refusing to start: the stored org credential was enrolled at a different WARDYN_ORG_URL "+
					"and enrolling there with WARDYN_ORG_ENROLMENT_TOKEN failed — restore the original URL, or deliver a token the new organisation minted: %w", err)
			}
			if err != nil {
				return nil, fmt.Errorf("refusing to start: enrolment at WARDYN_ORG_URL failed: %w", err)
			}
			return json.Marshal(federation.Credential{DeviceID: resp.DeviceID, Token: resp.Token,
				EnrolmentTokenSHA256: federation.TokenSHA256(enrolToken), OrgURLSHA256: orgHash, ResetPending: true, Name: resp.Name})
		})
	if err != nil {
		return nil, err
	}
	cred, _ := parseOrgCredential(raw)
	if cred.OrgURLSHA256 == "" {
		// Stored before the org URL was recorded: adopt this boot's URL. A
		// pending reset persists it in its own Put below.
		cred.OrgURLSHA256 = orgHash
		if !cred.ResetPending {
			adopted, merr := json.Marshal(cred)
			if merr != nil {
				return nil, fmt.Errorf("marshal device credential: %w", merr)
			}
			if err := secrets.Put(ctx, secretOrgDeviceCredential, adopted); err != nil {
				return nil, fmt.Errorf("refusing to start: bind device credential to WARDYN_ORG_URL: %w", err)
			}
		}
	}
	// ResetPending is durable in the credential itself (set true only by a
	// fresh generate, above), so this resumes on the next boot even if the
	// process died between the Put that stored it and finishing the steps
	// below — without spending the enrolment token again (loadOrCreateSecret
	// found a valid credential and never called generate) and without ever
	// re-running for a credential whose reset already completed (ResetPending
	// is false from then on, so a later genuine revocation of this identity is
	// never cleared by a restart).
	if cred.ResetPending {
		if err := st.ResetFederation(ctx); err != nil {
			return nil, fmt.Errorf("refusing to start: reset federation state after enrolment: %w", err)
		}
		slog.Info("wardynd: enrolled with the organisation", "device_id", cred.DeviceID, "name", cred.Name)
		data, _ := json.Marshal(map[string]any{"name": cred.Name})
		if err := rec.Record(ctx, types.AuditEvent{
			ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: federation.AuditActor,
			Action: "device.local.enrol", Target: cred.DeviceID.String(), Outcome: "success", Data: data,
		}); err != nil {
			return nil, fmt.Errorf("record device.local.enrol: %w", err)
		}
		cred.ResetPending = false
		persisted, merr := json.Marshal(cred)
		if merr != nil {
			return nil, fmt.Errorf("marshal device credential: %w", merr)
		}
		if err := secrets.Put(ctx, secretOrgDeviceCredential, persisted); err != nil {
			return nil, fmt.Errorf("refusing to start: persist reset completion: %w", err)
		}
	}
	fwd := federation.NewForwarder(client, st, cred, rec)
	if err := fwd.Load(ctx); err != nil {
		return nil, fmt.Errorf("load org federation state: %w", err)
	}
	if fwd.Status().Revoked {
		slog.Error("wardynd: the organisation revoked this device; new runs are refused until it is re-enrolled with a fresh WARDYN_ORG_ENROLMENT_TOKEN",
			"device_id", cred.DeviceID)
	}
	go fwd.Run(rootCtx)
	return fwd, nil
}

// checkPostureAndBootHybrid is validateMemberModePosture then bootHybrid, one
// call because run() sits at the gocyclo cap. The URL bootHybrid dials was
// already vetted by validateHybridPosture (validateBootPosture, before
// connectAndMigrate).
func checkPostureAndBootHybrid(ctx, rootCtx context.Context, f *bootFlags, localMode bool, authn *oidc.Authenticator,
	mappings oidc.RoleMappingSource, secrets bootKeyStore, st federation.Store, rec audit.Recorder) (*federation.Forwarder, error) {
	everyoneAdmin, err := memberModeEveryoneAdmin(ctx, *f.memberMode, authn, mappings)
	if err != nil {
		return nil, err
	}
	if err := validateMemberModePosture(*f.memberMode, localMode, authn != nil, everyoneAdmin, *f.adminToken); err != nil {
		return nil, err
	}
	warnMemberModeShortToken(*f.memberMode, *f.adminToken)
	return bootHybrid(ctx, rootCtx, *f.orgURL, *f.orgEnrolToken, secrets, st, rec)
}

// memberModeEveryoneAdmin reports whether member mode is on while every sign-in derives admin: no operator
// allowlist, and no role mapping in WARDYN_OIDC_ROLE_MAP or stored in the console. Stored mappings alone keep
// boot going, with a warning, since removing the last one makes everyone an admin again. Such an install gets here
// only with WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST: validateOperatorPosture runs first and does not read the store.
func memberModeEveryoneAdmin(ctx context.Context, memberMode bool, authn *oidc.Authenticator, mappings oidc.RoleMappingSource) (bool, error) {
	if !memberMode || authn == nil || authn.HasOperatorEmails() || !authn.MergedMapEmpty(nil) {
		return false, nil
	}
	rows, err := mappings.ListRoleMappings(ctx)
	if err != nil {
		return false, err
	}
	if authn.MergedMapEmpty(rows) {
		return true, nil
	}
	slog.WarnContext(ctx, "wardynd: WARDYN_USER_DESKTOP is set and only the role mappings stored in the console keep people who sign in from being admins; "+
		"set WARDYN_OIDC_ROLE_MAP or WARDYN_OIDC_OPERATOR_EMAILS, and unset WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST")
	return false, nil
}

// warnMemberModeShortToken warns of a short admin token in member mode. On another bind boot already refuses one
// (adminTokenStrengthRefusal); a loopback bind is exempt there, and member mode is where a local person is not the admin.
func warnMemberModeShortToken(memberMode bool, adminToken string) {
	if n := len(strings.TrimSpace(adminToken)); memberMode && n > 0 && n < minAdminTokenLen {
		slog.Warn("wardynd: WARDYN_USER_DESKTOP is set and WARDYN_ADMIN_TOKEN is short: anyone on this computer who guesses it is an admin; "+
			"set a longer one (e.g. `openssl rand -hex 32`)", slog.Int("bytes", n), slog.Int("want_bytes", minAdminTokenLen))
	}
}

// orgFederationStatusFunc adapts a possibly-nil forwarder (bootHybrid returns
// nil when WARDYN_ORG_URL is unset) to api.Config.OrgFederation's shape: a nil
// func, not a method value bound to a nil *Forwarder, which would panic on
// its first call. Extracted out of run() rather than inlined there so a
// simple nil check does not push it over the gocyclo cap.
func orgFederationStatusFunc(fwd *federation.Forwarder) func() federation.Status {
	if fwd == nil {
		return nil
	}
	return fwd.Status
}

func parseOrgCredential(b []byte) (federation.Credential, bool) {
	var c federation.Credential
	if json.Unmarshal(b, &c) != nil || c.DeviceID == uuid.Nil || !strings.HasPrefix(c.Token, "wdd_") {
		return federation.Credential{}, false
	}
	return c, true
}
