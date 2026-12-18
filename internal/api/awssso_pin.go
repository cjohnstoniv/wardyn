// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// AWS SSO account/role PINNING: the control-plane half of a defect where
// cmd/wardyn-aws-sso took AccountList[0]/RoleList[0], so an unrelated SSO
// entitlement inserted at index 0 silently re-pointed the identity every run
// signed with. The helper now verifies a pin or asks the person; this file is why
// it cannot be talked out of that from inside the sandbox.
//
//	awsSSOPin / awsSSOPinEnv  the admin's pin, as launch env (never sandbox input)
//	bindCaptureToPin          refuses a blob disagreeing with the launch stamp
//	refuseCapture             the audited refusal, a row in the trail
//
// Refuse, not rewrite: the blob is baked verbatim into every later Bedrock run's
// ~/.aws/config, so rewriting would record a session the person never saw.
package api

import (
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// awsSSOPin is the admin-owned account/role pin from a bedrock_sso provider, as
// the launch carries it. Both halves or neither — see validateProviderPin.
type awsSSOPin struct {
	AccountID string
	RoleName  string
}

func (p awsSSOPin) set() bool { return p.AccountID != "" && p.RoleName != "" }

// The env names the login sandbox's helper reads the pin from. They are
// NON-SECRET by construction: an AWS account id and an IAM role name are
// configuration, not credentials, and the sandbox is about to learn both from
// the portal anyway.
const (
	awsSSOPinAccountEnvVar = "WARDYN_AWS_SSO_ACCOUNT_ID"
	awsSSOPinRoleEnvVar    = "WARDYN_AWS_SSO_ROLE_NAME"
)

// awsSSOPinEnv is the pin as sandbox env, or NIL for an unpinned row — so an
// unpinned launch is byte-identical to what it was before this lane.
func awsSSOPinEnv(pin awsSSOPin) map[string]string {
	if !pin.set() {
		return nil
	}
	return map[string]string{
		awsSSOPinAccountEnvVar: pin.AccountID,
		awsSSOPinRoleEnvVar:    pin.RoleName,
	}
}

// loginEnv is the login sandbox's complete NON-SECRET env: the pre-login
// ~/.aws/config (loginConfigEnv) plus the admin's account/role pin.
//
// It is its own function because loginConfigEnv returns a NIL map for a non-AWS
// flow or half-known config, and maps.Copy into a nil map panics. The HTTP door
// cannot reach that (validateProviderBedrock), but the safety was two
// validators away. An unpinned row adds nothing, so its launch is byte-identical.
//
// endpointOverride is the TEST hatch (awssso_endpoint.go): `aws sso login` reads
// AWS_ENDPOINT_URL_SSO/_SSO_OIDC, else it dials the real AWS whatever the egress
// allowlist says; cmd/wardyn-aws-sso's portal reads (ssoPortalBase) honour
// AWS_ENDPOINT_URL_SSO too. nil on every real deployment.
func (hl harnessLogin) loginEnv(ssoStartURL, ssoRegion string, pin awsSSOPin, endpointOverride string) map[string]string {
	env := hl.loginConfigEnv(ssoStartURL, ssoRegion)
	// awsSSOPinEnv returns NIL for an unset pin, and maps.Copy into a nil map
	// panics — so the endpoint pair is merged into a fresh map, not into it.
	extra := map[string]string{}
	maps.Copy(extra, awsSSOPinEnv(pin))
	maps.Copy(extra, ssoInjectEndpointEnv(endpointOverride))
	if len(extra) == 0 {
		return env
	}
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, extra)
	return env
}

// The FIXED reason vocabulary on a harness.credential.refuse row. A closed set
// on purpose: the alternative is sandbox-chosen text in the audit trail, and an
// incident review filtering "why were captures refused last Tuesday" needs to
// GROUP, which free text cannot do.
//
// Moved to reasons_routes.go (#656 slice 3), not left beside refuseCapture:
// the docs guard only reads reasons.go and reasons_routes.go's own string
// literals, and refuseCapture's reason now also reaches the wire.

const (
	// ssoTokenAccountPinRefusal: the sign-in captured a different account/role
	// than the one this deployment pinned at launch. It names BOTH pairs because
	// the person reading it on a terminal is the one who has to pick again.
	ssoTokenAccountPinRefusal = "This sign-in captured account %s / role %s, but this deployment pins AWS sign-ins for this agent to account %s / role %s — sign in again and choose that account and role, or ask an admin to change the pin"
	// ssoTokenModelAccountRefusal: "Wardyn holds both halves — say so at
	// capture". Refused rather than warned: a wrong-account blob is what every
	// later run on its provider signs with the moment it is stored
	// (bedrockSSOAuth).
	ssoTokenModelAccountRefusal = "This session is for account %s; the configured Bedrock model lives in account %s — a run using this session would be refused by IAM, so it was not stored"
	// ssoTokenAccountShapeRefusal / ssoTokenRoleShapeRefusal: the capture named
	// an account or role that is not shaped like one. It names the SHAPE rather
	// than echoing the value back: the person reading it on the login terminal
	// picked from a portal list, so "that is not a 12-digit account" tells them
	// the pick did not resolve — and the value itself is already in their
	// terminal.
	ssoTokenAccountShapeRefusal = "This sign-in did not resolve to a 12-digit AWS account id, so nothing was stored — sign in again and choose an account from the list"
	ssoTokenRoleShapeRefusal    = "This sign-in did not resolve to an IAM role name, so nothing was stored — sign in again and choose a role from the list"
	// credentialConfinementAdvisorySentence (0.8 #150): the confinement-visibility
	// WARNING for a run whose model credential is a stored AWS SSO session
	// delivered to the sandbox at dispatch, under a confinement class weaker than
	// the CC3 floor such a credential would otherwise require — see
	// credentialConfinementAdvisory (runs_create.go). It names the enforced class
	// so the person reading it on the New Run rail or a preflight Review knows
	// exactly what "weaker" means for this run, and it is a WARNING, never a
	// refusal: a deployment offering only the weakest confinement class must
	// still be able to launch.
	credentialConfinementAdvisorySentence = "This run's model credential is a stored AWS SSO session, delivered to the sandbox at dispatch — it is not counted toward the confinement floor, and the enforced class %s is weaker than the Vault (CC3) floor a credential like this would otherwise require"
)

// awsAccountID matches an AWS account id. ONE var for the package: the ARN
// parser below and the provider's own pin validation (validateProviderPin) ask
// the same question about the same kind of value, and two copies of `^\d{12}$`
// is two places for it to drift.
var awsAccountID = regexp.MustCompile(`^\d{12}$`)

// bedrockModelAccount returns the AWS account id a Bedrock model ARN names, or
// "" when the configured model names no account at all.
//
// It FAILS OPEN on a malformed ARN too (an 11- or 13-digit account, uppercase
// `ARN:`): the account check just does not run. wardynd logs once at boot when
// the model looks like an ARN and this still answers "" (cmd/wardynd's
// bedrockModelAccountWarning).
//
// "" is a common valid answer and downstream must treat it as SKIP, not failure:
// a model is most often a bare cross-region inference profile id
// ("us.anthropic.claude-..."), which carries no account. Failing closed would
// take capture away from every non-ARN deployment.
func bedrockModelAccount(model string) string {
	fields := strings.Split(strings.TrimSpace(model), ":")
	if len(fields) < 6 || fields[0] != "arn" || fields[2] != "bedrock" {
		return ""
	}
	if !awsAccountID.MatchString(fields[4]) {
		return ""
	}
	return fields[4]
}

// BedrockModelARNNamesNoAccount reports whether the configured Bedrock model
// LOOKS like an ARN and yet yields no account — an 11- or 13-digit account
// field, an uppercase `ARN:`, a truncated paste.
//
// bedrockModelAccount fails OPEN on those, which is deliberate (it is the same
// answer a bare cross-region profile id gets, and it is what keeps an upgrade
// from taking capture away from every non-ARN deployment). But failing open on
// a TYPO is silent: the account check is simply off, at both doors, with
// nothing to see. wardynd logs this once at boot so "off" is a decision
// somebody can read rather than a thing nobody notices.
func BedrockModelARNNamesNoAccount(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "arn:") &&
		bedrockModelAccount(model) == ""
}

// bindCaptureToPin is the upload's identity binding: does this blob name the
// account and role this capture was AUTHORIZED to produce? Two independent
// fail-closed checks against trusted server state:
//  1. The launch-time pin, read off this run's own harness.login.start row,
//     never the live provider: an edit mid-login must not re-point a capture in
//     flight (as loginRunScope stamps the scope). An empty stamp pin means
//     "launched unpinned" and is accepted.
//  2. The provider's model account, when the model is a full ARN and the run was
//     launched UNPINNED. A PIN outranks it (the admin's deliberate answer; a
//     shared inference profile may live elsewhere); check 1 still binds the pair.
//
// Returns ("", "") to accept; (sentence, reason) to refuse.
func bindCaptureToPin(blob awsSSOBlob, stamp loginRunStamp, model string) (msg, reason string) {
	pin := awsSSOPin{AccountID: stamp.SSOAccountID, RoleName: stamp.SSORoleName}
	if pin.set() && (blob.AccountID != pin.AccountID || blob.RoleName != pin.RoleName) {
		return fmt.Sprintf(ssoTokenAccountPinRefusal,
			blob.AccountID, blob.RoleName, pin.AccountID, pin.RoleName), reasonCaptureAccountRolePin
	}
	if modelAccount := bedrockModelAccount(model); !pin.set() && modelAccount != "" && blob.AccountID != modelAccount {
		return fmt.Sprintf(ssoTokenModelAccountRefusal, blob.AccountID, modelAccount), reasonCaptureModelAccount
	}
	return "", ""
}

// refuseCapture answers a refused sso-token upload AND leaves a row naming why,
// so a refusal is in the trail and not only seen by whoever watches the login
// terminal.
//
// The DATA carries the reason from the fixed vocabulary above and nothing the
// sandbox chose: the sentence goes to the caller, never into the log.
//
// scope is the caller's credential scope, or NIL. It is non-nil for refusals
// after loginRunScope has decided one; those rows carry owner + credential_source
// like the captured row, so a per_user estate's refusals group by person. Earlier
// refusals pass nil (the run's stamp has the pair). A pointer, not a variadic.
func (s *Server) refuseCapture(w http.ResponseWriter, r *http.Request, claims *identity.Claims, status int, reason, msg string, scope *awsSSOScope) {
	data := map[string]any{"provider": awsSSOProvider, "reason": reason}
	if scope != nil {
		data["owner"] = scope.owner
		data["credential_source"] = awsSSOCredentialSourceLabel(*scope)
	}
	s.recordAudit(r.Context(), s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
		"harness.credential.refuse", harnessCredSecretName(awsSSOProvider), "failure",
		mustJSON(data)))
	if scope != nil && scope.cli != "" {
		s.auditCLICapture(r, claims.RunID, claims.SPIFFEID, *scope, "failure", reason)
	}
	// reason reaches the wire now (#656 slice 3): the SAME class already
	// recorded on the audit row above.
	writeErrorReason(w, status, reason, msg)
}
