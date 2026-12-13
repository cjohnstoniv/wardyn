// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/keydomain"
	"github.com/cjohnstoniv/wardyn/internal/setup"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// M5: the golden-id test (setup_check_ids_test.go) pins that these two rows
// EXIST under one fixture, but an id alone doesn't pin its Status — a check
// that always returned "warn" (or always "ok") would pass that test
// unnoticed. These table tests assert Status (and presence) directly against
// the pure check functions, no HTTP/Server plumbing required.

func TestSsoRBACCheck(t *testing.T) {
	cases := []struct {
		name              string
		oidcConfigured    bool
		roleMapConfigured bool
		consoleRows       bool
		adminList         bool
		defaultRoleAdmin  bool
		wantOK            bool
		wantStatus        string
		wantCause         string
	}{
		{"OIDC off: absent regardless of role map", false, true, false, false, false, false, "", ""},
		{"OIDC off, everything unset: still absent", false, false, false, false, false, false, "", ""},
		// Q457-5: the warn fires ONLY when neither a role map nor an admin list
		// is set — the one state in which everyone who signs in is an admin.
		{"none: no role map, no admin list: warn", true, false, false, false, false, true, "warn", ""},
		{"admin list only: ok", true, false, false, true, false, true, "ok", ""},
		{"role map only (chart): ok", true, true, false, false, false, true, "ok", ""},
		{"role map only (People-step rows): ok", true, false, true, false, false, true, "ok", ""},
		{"both role map and admin list: ok", true, true, true, true, false, true, "ok", ""},
		// #491/Q491-1: a role map is set, but the default role is admin — an
		// unmatched sign-in is still an admin, so the row must not read ok.
		{"role map (chart) + default role admin: warn, default_role cause", true, true, false, false, true, true, "warn", "default_role"},
		{"role map (People-step) + default role admin: warn, default_role cause", true, false, true, false, true, true, "warn", "default_role"},
		// F1: deriveRole ignores defaultRole when the merged role map is
		// empty (derive.go's DefaultRole doc) and the admin list is never
		// folded into that map — so an admin list alone plus a default role
		// of admin still leaves an unmatched person deriving user. ok, not warn.
		{"admin list only + default role admin: ok (deriveRole ignores the default role with no role map)", true, false, false, true, true, true, "ok", ""},
		{"admin list + chart role map + default role admin: warn, default_role cause", true, true, false, true, true, true, "warn", "default_role"},
		// Q491-1: the combination case (neither role map nor admin list, AND
		// default role admin) reads as #484's ORIGINAL case, not the new one —
		// the packet shows one banner, not two competing ones.
		{"none set + default role admin: #484's own warn, no cause", true, false, false, false, true, true, "warn", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk, ok := ssoRBACCheck(tc.oidcConfigured, tc.roleMapConfigured, tc.consoleRows, tc.adminList, tc.defaultRoleAdmin)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if chk.ID != "sso_rbac" || chk.Label != "Who is an admin" {
				t.Errorf("ID/Label = %q/%q, want sso_rbac/Who is an admin", chk.ID, chk.Label)
			}
			if chk.Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q", chk.Status, tc.wantStatus)
			}
			if chk.Cause != tc.wantCause {
				t.Errorf("Cause = %q, want %q", chk.Cause, tc.wantCause)
			}
			// The frozen strings (docs/design/admin-access-canon.md), byte for byte.
			switch {
			case tc.wantStatus == "warn" && tc.wantCause == "default_role":
				if chk.Detail != "A role map is set, but the default role is admin, so a sign-in the map doesn't match is still an admin." ||
					chk.Fix != "Set WARDYN_OIDC_DEFAULT_ROLE to user or a user type (chart: env.WARDYN_OIDC_DEFAULT_ROLE), so a sign-in the role map doesn't match becomes a user, not an admin." {
					t.Errorf("warn_default_role strings drifted from the canon: %+v", chk)
				}
				if !chk.Blocking {
					t.Error("warn must stay Blocking")
				}
			case tc.wantStatus == "warn":
				if chk.Detail != "Nobody is mapped to a role and no admin list is set, so everyone who signs in is an admin." ||
					chk.Fix != "Map people to admin or user on the People step, so only the people you name can change this deployment." {
					t.Errorf("warn strings drifted from the canon: %+v", chk)
				}
				if !chk.Blocking {
					t.Error("warn must stay Blocking")
				}
			case chk.Detail != "People are mapped to admin or user, so a person's role comes from their sign-in." || chk.Blocking:
				t.Errorf("ok row drifted from the canon or blocks: %+v", chk)
			}
		})
	}
}

func TestConfinementFloorCheck(t *testing.T) {
	cases := []struct {
		name       string
		classes    []string
		driver     string
		floor      types.ConfinementClass
		wantOK     bool
		wantStatus string
	}{
		{"no floor configured: absent regardless of classes", []string{"CC1"}, "docker", "", false, ""},
		{"no advertised classes: absent (runnerCheck already owns that failure)", nil, "docker", types.CC2, false, ""},
		{"floor advertised (CC1 always is): absent", []string{"CC1", "CC2"}, "docker", types.CC1, false, ""},
		{"floor advertised exactly: absent", []string{"CC1", "CC2"}, "docker", types.CC2, false, ""},
		{"floor NOT advertised: warn", []string{"CC1"}, "docker", types.CC2, true, "warn"},
		// M8: a Kata-only host advertises [CC1, CC3], no CC2 — membership, not
		// rank, so a CC3-outranks-CC2 argument must NOT suppress this row.
		{"Kata-only host [CC1,CC3] with a CC2 floor: warn, rank does not save it", []string{"CC1", "CC3"}, "docker", types.CC2, true, "warn"},
		{"k8s driver with an unadvertised floor: warn, RuntimeClass fix", []string{"CC1"}, "k8s", types.CC2, true, "warn"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk, ok := confinementFloorCheck(SetupRunner{Driver: tc.driver, ConfinementClasses: tc.classes}, tc.floor)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (chk=%+v)", ok, tc.wantOK, chk)
			}
			if !ok {
				return
			}
			if chk.ID != "confinement_floor" {
				t.Errorf("ID = %q, want confinement_floor", chk.ID)
			}
			if chk.Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q", chk.Status, tc.wantStatus)
			}
			if chk.Fix == "" {
				t.Error("warn status must carry a Fix")
			}
			if tc.driver == "k8s" && !strings.Contains(chk.Fix, "RuntimeClass") {
				t.Errorf("Fix = %q, want it to name the k8s RuntimeClass lever", chk.Fix)
			}
			if !strings.Contains(chk.Detail, string(tc.floor)) {
				t.Errorf("Detail = %q, want it to name the configured floor", chk.Detail)
			}
		})
	}
}

func TestTlsCookiePostureCheck(t *testing.T) {
	cases := []struct {
		name           string
		oidcConfigured bool
		redirectURL    string
		secureCookies  bool
		wantOK         bool
		wantStatus     string
	}{
		{"OIDC off: absent", false, "https://wardyn.example.com/auth/callback", false, false, ""},
		{"http redirect: absent (nothing to warn about)", true, "http://localhost/auth/callback", false, false, ""},
		{"http redirect even with secureCookies true: absent", true, "http://localhost/auth/callback", true, false, ""},
		{"https + secureCookies true: ok", true, "https://wardyn.example.com/auth/callback", true, true, "ok"},
		{"https + secureCookies false: warn (the ingress footgun)", true, "https://wardyn.example.com/auth/callback", false, true, "warn"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk, ok := tlsCookiePostureCheck(tc.oidcConfigured, tc.redirectURL, tc.secureCookies)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if chk.ID != "tls_cookie_posture" {
				t.Errorf("ID = %q, want %q", chk.ID, "tls_cookie_posture")
			}
			if chk.Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q", chk.Status, tc.wantStatus)
			}
			if tc.wantStatus == "warn" && chk.Fix == "" {
				t.Error("warn status must carry a Fix")
			}
		})
	}
}

// TestK8sEgressContainmentCheck: absent on every non-k8s driver (docker's L0
// structural containment has no analogous row); on a k8s driver, FAIL for
// both "unenforced" (the opt-out is a standing risk acceptance, never a
// success) and "" (indeterminate — an old daemon build, or in principle any
// unproven state; see the field's doc for why a genuinely indeterminate LIVE
// canary can never reach here). Never confuses Indeterminate with Enforcing.
// TestSiteConfigCheck_DanglingSecretRef pins that siteConfigCheck grades on
// whether the secret UpstreamProxySecretRef/EgressRedirects/ScmHosts name is
// actually present, not only on whether those fields are set. After the
// documented reset+apply recovery (`wardyn site-config get > f` before a
// reset, `wardyn site-config set f` after) with the referenced secret never
// restored, "info" ("every run inherits it") would read as fully configured
// while the credentialed path is dead. It must grade "warn" and name the
// missing secret.
func TestSiteConfigCheck_DanglingSecretRef(t *testing.T) {
	cases := []struct {
		name       string
		sc         types.SiteConfig
		present    map[string]bool
		wantStatus string
		wantNames  []string // must all appear in Detail when wantStatus == "warn"
	}{
		{"unconfigured", types.SiteConfig{}, nil, "info", nil},
		{
			"upstream proxy secret present: ok",
			types.SiteConfig{UpstreamProxySecretRef: "corp-proxy-url"},
			map[string]bool{"corp-proxy-url": true},
			"info", nil,
		},
		{
			"upstream proxy secret DANGLING: warn",
			types.SiteConfig{UpstreamProxySecretRef: "corp-proxy-url"},
			map[string]bool{},
			"warn", []string{"corp-proxy-url"},
		},
		{
			"egress redirect token secret DANGLING: warn",
			types.SiteConfig{EgressRedirects: []types.EgressRedirect{
				{From: "ghcr.io", To: "registry.corp.internal/ghcr-remote", TokenSecretRef: "ghcr-token"},
			}},
			map[string]bool{},
			"warn", []string{"ghcr-token"},
		},
		{
			"plain upstream_proxy_url (no secret ref) never dangles",
			types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"},
			map[string]bool{},
			"info", nil,
		},
		{
			"scm hosts only, no secret refs at all: ok",
			types.SiteConfig{ScmHosts: []string{"dev.azure.com"}},
			map[string]bool{},
			"info", nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk := siteConfigCheck(tc.sc, tc.present)
			if chk.Status != tc.wantStatus {
				t.Fatalf("Status = %q, want %q (detail=%q)", chk.Status, tc.wantStatus, chk.Detail)
			}
			for _, name := range tc.wantNames {
				if !strings.Contains(chk.Detail, name) {
					t.Errorf("Detail = %q, want it to name dangling secret %q", chk.Detail, name)
				}
			}
			if tc.wantStatus == "warn" && chk.Fix == "" {
				t.Error("warn status must carry a Fix")
			}
		})
	}
}

// TestSiteConfigCheck_InternalHostsOnlyIsNotUnconfigured: a document
// declaring ONLY InternalHosts (the one override that LIFTS the proxy's
// private/reserved-IP SSRF guard) must not read as "No operator-wide site
// config yet (optional)" — the emptiness test has to look at InternalHosts,
// UpstreamProxyNoProxy and WorkspaceProviders too.
func TestSiteConfigCheck_InternalHostsOnlyIsNotUnconfigured(t *testing.T) {
	cases := []struct {
		name string
		sc   types.SiteConfig
	}{
		{"internal_hosts only", types.SiteConfig{InternalHosts: []types.InternalHost{{HostSuffix: "svc.cluster.local"}}}},
		{"upstream_proxy_no_proxy only", types.SiteConfig{UpstreamProxyNoProxy: []string{"169.254.169.254"}}},
		{"workspace_providers only (all rows disabled)", types.SiteConfig{WorkspaceProviders: &types.WorkspaceProviders{
			Git: []types.GitProvider{{ID: "gh", Kind: types.GitProviderGitHub, BaseURLs: []string{"https://github.example.com"}, Disabled: true}},
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk := siteConfigCheck(tc.sc, nil)
			if strings.Contains(chk.Detail, "No operator-wide site config yet") {
				t.Errorf("%s: siteConfigCheck still reads as unconfigured: %q", tc.name, chk.Detail)
			}
		})
	}
}

// TestInternalHostsCheck is the dedicated row: absent when InternalHosts
// is empty, present and "info" (never warn/fail — the neg control: the setup
// gate only fires on warn/fail, so an install with nothing else configured
// stays gate-inactive with only this row) when it is set, and its Detail is
// EXACTLY the sentence the write-time log already carries — one claim, two
// surfaces.
func TestInternalHostsCheck(t *testing.T) {
	if _, ok := internalHostsCheck(types.SiteConfig{}); ok {
		t.Error("internalHostsCheck present with no InternalHosts declared")
	}
	hosts := []types.InternalHost{{HostSuffix: "svc.cluster.local"}}
	chk, ok := internalHostsCheck(types.SiteConfig{InternalHosts: hosts})
	if !ok {
		t.Fatal("internalHostsCheck absent with InternalHosts declared")
	}
	if chk.ID != "internal_hosts" {
		t.Errorf("ID = %q, want internal_hosts", chk.ID)
	}
	if chk.Label != internalHostsCheckLabel {
		t.Errorf("Label = %q, want the constant %q", chk.Label, internalHostsCheckLabel)
	}
	if chk.Status != "info" {
		t.Errorf("Status = %q, want info (a fail/warn here would wrongly activate the setup gate on a deliberate, "+
			"Liftable-validated declaration)", chk.Status)
	}
	if want := internalHostsDeclaredSentence(hosts); chk.Detail != want {
		t.Errorf("Detail = %q, want the shared sentence %q", chk.Detail, want)
	}
}

// TestArtifactRepoCheck_NoBareEcosystemsClauseWhenNetworkOnly: when every
// redirect is network-only, the row must not render "(ecosystems: ; 2
// network-only)" — a bare, truncated-looking clause. The ecosystems: segment
// must be OMITTED, not empty, when there are no ecosystem-tagged rows.
func TestArtifactRepoCheck_NoBareEcosystemsClauseWhenNetworkOnly(t *testing.T) {
	chk := artifactRepoCheck(types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "registry.corp.example", To: "10.40.2.11:8443"},
		{From: "mirror.corp.example", To: "10.40.2.12:8443"},
	}})
	if strings.Contains(chk.Detail, "ecosystems: ;") || strings.Contains(chk.Detail, "ecosystems: ,") {
		t.Errorf("Detail = %q, still carries a bare ecosystems clause", chk.Detail)
	}
	if !strings.Contains(chk.Detail, "2 network-only") {
		t.Errorf("Detail = %q, want it to still count the network-only rows", chk.Detail)
	}
	// The populated case must keep naming its ecosystems — this is an
	// omission fix, not a removal of the clause entirely.
	withEco := artifactRepoCheck(types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "https://registry.npmjs.org/", To: "https://artifactory.corp/api/npm/npm-remote/", Ecosystem: "npm"},
	}})
	if !strings.Contains(withEco.Detail, "ecosystems: npm") {
		t.Errorf("Detail = %q, want the ecosystems clause preserved when non-empty", withEco.Detail)
	}
}

// TestK8sEgressContainmentCheck_ReCheckedRows pins the rows a re-checking
// substrate gets, byte for byte, with {time} the check that produced the
// verdict as "2006-01-02 15:04 UTC". None says "boot-time", and the refusing
// rows never name the override the operator did not set.
func TestK8sEgressContainmentCheck_ReCheckedRows(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Minute)
	when := at.Format("2006-01-02 15:04") + " UTC"
	for _, tc := range []struct {
		verdict, status, detail, fix string
	}{
		{"enforced", "ok", "Enforcing · NetworkPolicy. A canary pod showed that a deny-all policy blocks egress. Last confirmed " + when + "; checked again every 10 minutes.", ""},
		{"refused", "fail", "Not enforcing. The check at " + when + " showed that this cluster no longer blocks egress with a deny-all NetworkPolicy, so new sandboxes are refused. Runs already going keep going.",
			"Restore NetworkPolicy enforcement in the cluster's CNI. Wardyn checks again every 10 minutes, and a restart checks at once."},
		{"unenforced", "fail", "Not enforcing. The check at " + when + " showed that this cluster does not block egress with a deny-all NetworkPolicy. The operator accepted that risk with WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1 (helm: env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL), so new sandboxes are still created with egress unconfined. Agent-sandbox runs are refused.",
			"Unset WARDYN_K8S_ALLOW_UNENFORCED_NETPOL (helm: env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL) and fix the cluster's CNI/NetworkPolicy support to restore real confinement."},
		{"not_proven", "fail", "Not proven. The canary has not proved that this cluster blocks egress with a deny-all NetworkPolicy. New sandboxes are refused until a check passes.",
			"Check that the cluster's API answers, that Wardyn can create pods and NetworkPolicies in the runs namespace, and that pods there have a pod network and no existing default-deny NetworkPolicy. Wardyn checks again every 10 minutes."},
	} {
		chk, ok := k8sEgressContainmentCheck("k8s", tc.verdict, false, at)
		if !ok || chk.Status != tc.status || chk.Detail != tc.detail || chk.Fix != tc.fix {
			t.Errorf("%s: got %q / %q / %q, want %q / %q / %q", tc.verdict, chk.Status, chk.Detail, chk.Fix, tc.status, tc.detail, tc.fix)
		}
		if strings.Contains(chk.Detail, "boot-time") || strings.Contains(chk.Detail, "—") {
			t.Errorf("%s: %q says boot-time or holds an em dash", tc.verdict, chk.Detail)
		}
		if tc.verdict != "unenforced" && strings.Contains(chk.Detail+chk.Fix, "WARDYN_K8S_ALLOW_UNENFORCED_NETPOL") {
			t.Errorf("%s: names the override the operator did not set", tc.verdict)
		}
	}
}

func TestK8sEgressContainmentCheck(t *testing.T) {
	cases := []struct {
		name             string
		driver           string
		netpolProven     string
		wantOK           bool
		wantStatus       string
		wantFixHasOptOut bool // the fix string must name the opt-out env var (unenforced only)
	}{
		{"docker driver: absent regardless of the field", "docker", "enforced", false, "", false},
		{"no driver: absent", "none", "", false, "", false},
		{"k8s enforced: ok, no fix needed", "k8s", "enforced", true, "ok", false},
		{"k8s unenforced (opted out): fail, fix names the opt-out to unset", "k8s", "unenforced", true, "fail", true},
		{"k8s indeterminate (field absent): fail, never reads as enforcing", "k8s", "", true, "fail", false},
		// B1: acknowledged is neither ok (never proven — phase B never ran)
		// nor fail (the operator made an informed call on a managed cluster,
		// which is a warn, not a red the checklist blocks on).
		{"k8s acknowledged (B1): warn, never fail or ok", "k8s", "acknowledged", true, "warn", false},
		// A failed re-check is not the operator's override: fail, and the fix
		// never tells them to unset an env var they did not set.
		{"k8s re-check refused: fail, fix never names the opt-out", "k8s", "refused", true, "fail", false},
		{"k8s not proven: fail, fix never names the opt-out", "k8s", "not_proven", true, "fail", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk, ok := k8sEgressContainmentCheck(tc.driver, tc.netpolProven, false, time.Time{})
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if chk.ID != "k8s_egress_containment" {
				t.Errorf("ID = %q, want %q", chk.ID, "k8s_egress_containment")
			}
			if chk.Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q", chk.Status, tc.wantStatus)
			}
			if (chk.Status == "fail" || chk.Status == "warn") && chk.Fix == "" {
				t.Errorf("%s status must carry a Fix", chk.Status)
			}
			if strings.Contains(chk.Detail, "Enforcing") && chk.Status != "ok" {
				t.Errorf("a non-ok row must never claim Enforcing in its Detail: %q", chk.Detail)
			}
			hasOptOut := strings.Contains(chk.Fix, "WARDYN_K8S_ALLOW_UNENFORCED_NETPOL")
			if hasOptOut != tc.wantFixHasOptOut {
				t.Errorf("fix mentions the opt-out env var = %v, want %v (fix: %q)", hasOptOut, tc.wantFixHasOptOut, chk.Fix)
			}
			// Every dual-form env-var mention carries the helm form too.
			if strings.Contains(chk.Fix, "WARDYN_") && !strings.Contains(chk.Fix, "helm: env.") {
				t.Errorf("fix mentions a WARDYN_ env var with no dual helm form: %q", chk.Fix)
			}
		})
	}
}

// TestK8sEgressContainmentCheck_Acknowledged asserts the B1 row's exact
// content: never claims proof, names the ack env, and its Fix points at the
// real remedy (exempt Wardyn's pods, then unset the env) rather than just
// suppressing the warning.
func TestK8sEgressContainmentCheck_Acknowledged(t *testing.T) {
	chk, ok := k8sEgressContainmentCheck("k8s", "acknowledged", false, time.Time{})
	if !ok {
		t.Fatal("ok = false, want true")
	}
	if chk.Status != "warn" {
		t.Errorf("Status = %q, want warn", chk.Status)
	}
	if !strings.Contains(chk.Detail, "not proven") {
		t.Errorf("Detail = %q, want it to say the canary never proved enforcement", chk.Detail)
	}
	if !strings.Contains(chk.Detail, "WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY") {
		t.Errorf("Detail = %q, want it to name the ack env", chk.Detail)
	}
	if !strings.Contains(chk.Fix, "wardyn.managed") || !strings.Contains(chk.Fix, "WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY") {
		t.Errorf("Fix = %q, want it to name both the exemption selector and the env to unset", chk.Fix)
	}
}

// TestRunnerCheckCC1OnlyFixIsDriverAware: a CC1-only host's Fix must not
// unconditionally read "run `wardyn setup wall` (or `wardyn setup vault`)" — a
// Docker host command that means nothing on a k8s runner, where the actual
// lever is pinning a cluster-registered RuntimeClass via Helm
// (k8s.runtimeClasses.CC2/.CC3). The docker driver keeps that command; only
// k8s swaps to the Helm-shaped fix.
func TestRunnerCheckCC1OnlyFixIsDriverAware(t *testing.T) {
	cases := []struct {
		name       string
		driver     string
		wantWardyn bool // fix names the `wardyn setup wall/vault` docker command
		wantHelm   bool // fix names k8s.runtimeClasses via the Helm pin command
	}{
		{"docker driver: the host-side `wardyn setup` command", "docker", true, false},
		{"k8s driver: the Helm RuntimeClass pin, never the docker command", "k8s", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk := runnerCheck(SetupRunner{Driver: tc.driver, ConfinementClasses: []string{"CC1"}})
			if chk.Status != "info" {
				t.Fatalf("Status = %q, want %q", chk.Status, "info")
			}
			hasWardyn := strings.Contains(chk.Fix, "wardyn setup wall")
			hasHelm := strings.Contains(chk.Fix, "k8s.runtimeClasses")
			if hasWardyn != tc.wantWardyn {
				t.Errorf("fix names `wardyn setup wall` = %v, want %v (fix: %q)", hasWardyn, tc.wantWardyn, chk.Fix)
			}
			if hasHelm != tc.wantHelm {
				t.Errorf("fix names k8s.runtimeClasses = %v, want %v (fix: %q)", hasHelm, tc.wantHelm, chk.Fix)
			}
		})
	}
}

// TestPermissionsPostureCheck: the row must always be
// "info" (a posture choice, never a misconfiguration to warn/fail about — an
// operator may legitimately leave every kind fail-open) and must name exactly
// which of the four capability kinds are enforced vs left at the fail-open
// default, for every point on that 0-to-4 spectrum.
func TestPermissionsPostureCheck(t *testing.T) {
	cases := []struct {
		name        string
		enforcement map[string]bool
		wantOn      []string
		wantOff     []string
	}{
		{"nil map: all four fail-open (zero-config default)", nil,
			nil, []string{capEgressHost, capSecret, capWorkspace, capImage}},
		{"all four enforced", map[string]bool{capEgressHost: true, capSecret: true, capWorkspace: true, capImage: true},
			[]string{capEgressHost, capSecret, capWorkspace, capImage}, nil},
		{"mixed", map[string]bool{capEgressHost: true, capWorkspace: true},
			[]string{capEgressHost, capWorkspace}, []string{capSecret, capImage}},
		{"an explicit false is still fail-open (not merely absent)",
			map[string]bool{capEgressHost: true, capSecret: false, capWorkspace: false, capImage: false},
			[]string{capEgressHost}, []string{capSecret, capWorkspace, capImage}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk := permissionsPostureCheck(tc.enforcement)
			if chk.ID != "permissions_posture" {
				t.Errorf("ID = %q, want permissions_posture", chk.ID)
			}
			if chk.Status != "info" {
				t.Errorf("Status = %q, want info (a posture choice, never warn/fail)", chk.Status)
			}
			for _, k := range tc.wantOn {
				if !strings.Contains(chk.Detail, k) {
					t.Errorf("Detail = %q, want it to name enforced kind %q", chk.Detail, k)
				}
			}
			for _, k := range tc.wantOff {
				if !strings.Contains(chk.Detail, k) {
					t.Errorf("Detail = %q, want it to name fail-open kind %q", chk.Detail, k)
				}
			}
		})
	}
}

// helmUpgradeWithArgs matches a `helm [-n ns] upgrade <release> <chart>`
// invocation: `upgrade` followed by TWO positional arguments, neither of them a
// flag. That is not a style preference — `helm upgrade` genuinely requires 2
// arguments and exits with that message when given none, so a Fix hint printing
// the bare form hands the operator a command that cannot run.
var helmUpgradeWithArgs = regexp.MustCompile(`helm(?:\s+-n\s+\S+)?\s+upgrade\s+[^-\s]\S*\s+[^-\s]\S*`)

// assertHelmFixRunnable is the R5 (deduped twin ADV3-05) invariant, applied
// to one SetupCheck.Fix. Three rules, each one a shape a reviewer found shipped:
//
//  1. never the bare `helm upgrade --set` — it exits "requires 2 arguments";
//  2. a Helm `--set` must re-pass the install's values (`-f …`) or ask Helm to
//     do it (`--reset-then-reuse-values`). docs/OPERATIONS.md § "`helm upgrade`,
//     and why `--wait` is not optional" documents why: a bare `--set` resets
//     every OTHER value to chart defaults, dropping auth.adminToken.*,
//     k8s.proxyImage, serviceAccount.automount and secrets.ageKeyFromSecret —
//     the chart then refuses the render, so the operator who repairs the missing
//     arguments by hand walks into a second, more confusing failure;
//  3. the invocation names a release and a chart, so it runs as printed.
func assertHelmFixRunnable(t *testing.T, where, fix string) {
	t.Helper()
	if !strings.Contains(fix, "helm") || !strings.Contains(fix, "--set") {
		return
	}
	if strings.Contains(fix, "helm upgrade --set") {
		t.Errorf("%s: Fix prints `helm upgrade --set …`, which exits \"requires 2 arguments\" — name the release and chart (`helm -n <namespace> upgrade <release> ./deploy/helm/wardyn …`). Fix = %q", where, fix)
	}
	if !strings.Contains(fix, "-f ") && !strings.Contains(fix, "--reset-then-reuse-values") {
		t.Errorf("%s: Fix passes `--set` with neither `-f <values>` nor `--reset-then-reuse-values` — that is the shape docs/OPERATIONS.md documents as resetting every other value to chart defaults (dropping auth.adminToken.*, k8s.proxyImage, serviceAccount.automount, secrets.ageKeyFromSecret). Fix = %q", where, fix)
	}
	if !helmUpgradeWithArgs.MatchString(fix) {
		t.Errorf("%s: Fix names a Helm --set but no `upgrade <release> <chart>` pair — the command cannot run as printed. Fix = %q", where, fix)
	}
}

// TestSetupFixHelmCommandsAreRunnable sweeps every Fix the checklist can compose
// on a Kubernetes runner — both through the pure check functions (which need a
// driver/floor combination no single fixture produces) and across the whole live
// GET /setup/status payload, so a Helm hint added to some FUTURE check is
// covered by the same invariant rather than needing its own test.
func TestSetupFixHelmCommandsAreRunnable(t *testing.T) {
	helmFixes := 0
	sweep := func(where, fix string) {
		if strings.Contains(fix, "helm") && strings.Contains(fix, "--set") {
			helmFixes++
		}
		assertHelmFixRunnable(t, where, fix)
	}

	// The two driver-conditional arms, called directly.
	sweep("runnerCheck(k8s, CC1-only)",
		runnerCheck(SetupRunner{Driver: "k8s", ConfinementClasses: []string{"CC1"}}).Fix)
	floorChk, ok := confinementFloorCheck(SetupRunner{Driver: "k8s", ConfinementClasses: []string{"CC1"}}, types.CC2)
	if !ok {
		t.Fatal("confinementFloorCheck(k8s, CC1-only, CC2 floor) emitted no row — the fixture no longer reaches the Helm arm this guard exists for")
	}
	sweep("confinementFloorCheck(k8s, CC2 floor)", floorChk.Fix)

	// ...and the whole wire payload, on a fixture that puts a k8s runner and an
	// unadvertised floor in play at once.
	srv := New(Config{
		BaseCtx:       testBaseCtx(t),
		AdminToken:    adminToken,
		Runner:        k8sRunner{networkPolicy: true},
		DefaultPolicy: types.RunPolicySpec{MinConfinementClass: types.CC2},
	})
	code, st := decodeSetup(t, srv, adminToken)
	if code != 200 {
		t.Fatalf("GET /setup/status: code = %d, want 200", code)
	}
	for _, c := range st.Checks {
		sweep("check "+c.ID, c.Fix)
	}

	// Guard the guard: an invariant that never sees a Helm string passes
	// vacuously, which is exactly how the bare `--set` survived to a release
	// candidate.
	if helmFixes < 2 {
		t.Fatalf("swept only %d Helm Fix strings — the k8s fixtures no longer reach the Helm hints; re-point this guard rather than letting it pass on nothing", helmFixes)
	}
}

// In store mode there is no local key to be durable: the age-key row gives
// way to store_external, which names the store (design §3).
func TestSecretStoreCheck_StoreModeReplacesTheAgeKeyRow(t *testing.T) {
	chks := secretStoreChecks("Vault at vault.example:8200", "", true, true, false, false)
	if len(chks) != 1 || chks[0].ID != "store_external" || chks[0].Status != "ok" || !strings.Contains(chks[0].Detail, "Vault at vault.example:8200") {
		t.Fatalf("store mode rows = %+v", chks)
	}
	if got := secretStoreChecks("", "", false, false, true, false); len(got) != 1 || got[0].ID != "age_key" || got[0].Status != "warn" {
		t.Fatalf("local mode rows = %+v, want the age-key warning unchanged", got)
	}
}

// A key service replaces the age-key row; the local key on a multi-user
// install adds the amber kek_local row (design §3, K3), and a single-user one
// does not.
func TestSecretStoreChecks_KeyServiceAndLocalKey(t *testing.T) {
	chks := secretStoreChecks("", "Vault Transit at vault.example:8200", true, true, false, false)
	// SETUP_CHECK.KEK_SERVICE (owner decision 2026-09-25), byte for byte.
	if len(chks) != 2 || chks[0].ID != "kek_service" || chks[0].Status != "ok" || chks[1].ID != "platform_split" ||
		chks[0].Detail != "Credentials stay sealed in Wardyn's database; the key that unlocks them is held in Vault Transit at vault.example:8200 and never leaves it. Wardyn holds no copy; each unlock is a Transit decrypt in Vault's audit log." {
		t.Fatalf("key service rows = %+v", chks)
	}
	// SETUP_CHECK.KEK_SERVICE, Azure (owner decision 2026-09-30), byte for byte.
	chks = secretStoreChecks("", "Key Vault myvault", true, true, false, false)
	if len(chks) != 2 || chks[0].ID != "kek_service" || chks[0].Status != "ok" || chks[1].ID != "platform_split" ||
		chks[0].Detail != "Credentials stay sealed in Wardyn's database; the key that unlocks them is held in Key Vault myvault and never leaves it. Wardyn holds no copy; each unlock is an unwrap in Key Vault's logs." {
		t.Fatalf("Key Vault key service rows = %+v", chks)
	}
	if got := credentialStorageMode("", "Key Vault myvault"); got != "key_service_key_vault" {
		t.Fatalf("credentialStorageMode with a Key Vault key service = %q, want key_service_key_vault", got)
	}
	// AWS KMS: the unlock is a Decrypt in CloudTrail, and the storage mode stays the generic key service.
	chks = secretStoreChecks("", "AWS KMS in us-east-1", true, true, false, false)
	if len(chks) != 2 || chks[0].ID != "kek_service" || chks[0].Status != "ok" || chks[1].ID != "platform_split" ||
		chks[0].Detail != "Credentials stay sealed in Wardyn's database; the key that unlocks them is held in AWS KMS in us-east-1 and never leaves it. Wardyn holds no copy; each unlock is a Decrypt in AWS CloudTrail." {
		t.Fatalf("AWS KMS key service rows = %+v", chks)
	}
	if strings.Contains(chks[1].Fix, "TRANSIT") || strings.Contains(chks[1].Fix, "AZURE") || !strings.Contains(chks[1].Fix, "AWS KMS has no separate platform key yet") {
		t.Fatalf("AWS KMS platform_split fix = %q; want no Transit or Key Vault setting", chks[1].Fix)
	}
	if got := credentialStorageMode("", "AWS KMS in us-east-1"); got != "key_service" {
		t.Fatalf("credentialStorageMode with an AWS KMS key service = %q, want key_service", got)
	}
	chks = secretStoreChecks("", "", true, true, true, false)
	if len(chks) != 2 || chks[0].ID != "age_key" || chks[1].ID != "kek_local" || chks[1].Status != "warn" ||
		chks[1].Detail != "Credentials are encrypted with a key this deployment holds. Anyone with both the database and that key can read them. Connect a key service to keep the two apart." {
		t.Fatalf("multi-user local key rows = %+v", chks)
	}
	if got := secretStoreChecks("", "", true, false, true, false); len(got) != 1 || got[0].ID != "age_key" {
		t.Fatalf("single-user local key rows = %+v, want the age-key row alone", got)
	}
}

// TestSecretStoreRows_PlatformShared is SETUP_CHECK.PLATFORM_SHARED (design
// §3): amber in local mode while the age key protects the boot keys too, gone
// once they have a key of their own or live in the organisation's store. Under
// a key service it is the platform_split row, tested below.
func TestSecretStoreRows_PlatformShared(t *testing.T) {
	rows := secretStoreChecks("", "", true, false, false, false)
	if len(rows) != 2 || rows[0].ID != "age_key" {
		t.Fatalf("local mode, one key = %+v, want the age-key row then platform_split", rows)
	}
	chk := rows[1]
	if chk.ID != "platform_split" || chk.Status != "warn" ||
		chk.Detail != "Wardyn's own signing and session keys are protected by the same key as people's credentials." ||
		!strings.Contains(chk.Fix, "WARDYN_PLATFORM_KEY_FILE") || !strings.Contains(chk.Fix, "wardynd -rewrap") {
		t.Fatalf("platform_split = %+v", chk)
	}
	for label, c := range map[string]struct {
		external, keyService string
		separate             bool
	}{
		"a separate platform key": {"", "", true},
		"store mode":              {"Vault at vault.example:8200", "", false},
	} {
		if rows := secretStoreChecks(c.external, c.keyService, true, false, c.separate, false); len(rows) != 1 {
			t.Errorf("%s: rows %+v, want only the store's own row", label, rows)
		}
	}
}

// TestAgeKeyCheckFixSteersToASecretBackedKey: the warn arm's Fix must not offer
// `helm: env.WARDYN_AGE_KEY` — that renders the secret store's master key as a
// plaintext literal in the Deployment object, readable by anything with `get
// deploy` and captured in every `helm get manifest`. The chart has two
// Secret-backed doors (deploy/helm/wardyn/values.yaml's secrets.ageKeyFromSecret
// over the postgres.dsn.secretRef Secret's `age-key` entry, and
// secrets.ageKeySecretRef.name for a separate Secret), and the console's own
// remedy has to name them.
func TestAgeKeyCheckFixSteersToASecretBackedKey(t *testing.T) {
	if fix := ageKeyCheck(true).Fix; fix != "" {
		t.Errorf("durable arm carries a Fix (%q) — an ok row has nothing to fix", fix)
	}

	chk := ageKeyCheck(false)
	if chk.Status != "warn" {
		t.Fatalf("Status = %q, want warn", chk.Status)
	}
	// The two Secret-backed chart keys, named as the Helm answer.
	for _, want := range []string{"secrets.ageKeyFromSecret", "secrets.ageKeySecretRef"} {
		if !strings.Contains(chk.Fix, want) {
			t.Errorf("Fix does not name the Secret-backed chart key %q — Fix = %q", want, chk.Fix)
		}
	}
	// The plaintext-literal door is not offered as the Helm answer. Naming it as
	// the thing NOT to do is the point (an operator who already wired it needs to
	// recognise it), so the assertion is on the `helm: env.…` STEERING shape the
	// old string used, not on the substring appearing at all.
	if strings.Contains(chk.Fix, "helm: env.WARDYN_AGE_KEY") {
		t.Errorf("Fix still steers the master key into env.WARDYN_AGE_KEY, a plaintext literal in the Deployment — Fix = %q", chk.Fix)
	}
	if !strings.Contains(chk.Fix, "plaintext") {
		t.Errorf("Fix does not say WHY env.WARDYN_AGE_KEY is refused (a plaintext literal in the Deployment); \"not X\" with no reason is how the old advice survived three reviews — Fix = %q", chk.Fix)
	}
	// The host answer stays: on a bare binary there is no Deployment object to
	// leak into, and -age-key / the env var is what compose and install.sh write.
	if !strings.Contains(chk.Fix, "-age-key") {
		t.Errorf("Fix dropped the host-side -age-key answer — Fix = %q", chk.Fix)
	}
}

// TestAgeKeyCheckDetailNamesUnrecoverableConsequence (#755): the warn arm's
// Detail must not read as a one-time, future event ("become unreadable after a
// restart"). The row only shows while wardynd runs on an ephemeral key, and
// convertSecretStore refuses that boot whenever age-sealed rows exist, so no
// earlier ephemeral key's rows can be present here: what the operator must hear
// is that what is stored now is lost at the next restart, and that the next
// boot refuses to start over it.
func TestAgeKeyCheckDetailNamesUnrecoverableConsequence(t *testing.T) {
	detail := ageKeyCheck(false).Detail
	for _, want := range []string{"lost at the next restart", "no key set afterward", "next boot refuses to start"} {
		if !strings.Contains(detail, want) {
			t.Errorf("Detail does not say %q — Detail = %q", want, detail)
		}
	}
}

// TestLLMProviderCheck_NoProviderIsInfo pins the optional-provider sentence: a
// caller no model provider serves reads INFO, never a gap they must clear.
func TestLLMProviderCheck_NoProviderIsInfo(t *testing.T) {
	got := llmProviderCheck(nil)
	want := SetupCheck{
		ID: "llm_provider", Label: "LLM access", Status: "info",
		Detail: "No model provider serves you (optional): needed only for agent-harness runs. Bring-your-own-container and interactive runs work without one.",
		Fix:    "Optional — an admin adds a model provider under Settings → Model providers, then you connect your own credential for it.",
	}
	if got != want {
		t.Errorf("no-provider text drifted:\n got  %+v\n want %+v", got, want)
	}
}

// ------------------------------------------------------------------------
// Blocking — 0.7.8: the daemon marks the console-confiscating rows itself
// (SetupCheck.Blocking) instead of the console guessing from a hard-coded id
// set. Exactly three arms may ever set it; every other row, at every status
// it can carry, must not.
// ------------------------------------------------------------------------

// setupCheckBlockingStatus names, for each of the three ids that can ever set
// Blocking, the ONE status that does. The same id at any OTHER status
// (sso_rbac's "ok", runner's "info"/"ok") must read Blocking=false, exactly
// like every id in setupCheckNeverBlocks below — there is no id-level
// exemption, only a (id, status) one.
var setupCheckBlockingStatus = map[string]string{
	"runner":            "fail", // no live confinement class: runs cannot launch at all
	"confinement_floor": "warn", // every run on the default policy refused before launch
	"sso_rbac":          "warn", // no role map and no admin list: everyone who signs in is an admin
}

// setupCheckNeverBlocks is every OTHER id /setup/status can emit. NOT the
// golden fixture's 14 ids (setup_check_ids_golden.json's six fixtures never
// set DefaultPolicy, so confinement_floor never appears there at all) — this
// is the full inventory, read off every `ID: "..."` literal in setup.go,
// setup_checks.go and provider_access.go. assertSetupCheckBlocking is strict
// about an id in NEITHER table on purpose: a check added later with no
// Blocking decision recorded here must fail the build, not default quietly
// to non-blocking.
var setupCheckNeverBlocks = map[string]bool{
	"env_builder": true, "k8s_egress_containment": true, "age_key": true, "store_external": true, "platform_split": true,
	"key_domains": true, "key_domain_assignments": true, "principal_keys": true, "key_domain_changes": true,
	"kek_service": true, "kek_service_static_key": true, "kek_local": true, "kek_local_rows": true, "kek_wrap_quantum_vulnerable": true,
	"site_config": true, "site_config_seed": true, "internal_hosts": true, "tls_cookie_posture": true, "approval_notify": true, "sso_discovery": true,
	"scm_provider": true, "host_proxy": true, "artifact_repo": true,
	"permissions_posture": true, "llm_provider": true, "bedrock_provider": true, "audit_partitions": true,
	"agent_image":         true,
	"runner_limits":       true,
	"credential_delivery": true,
	"runner_arch_images":  true,
	"k8s_isolated_pool":   true,
	"k8s_class_any_node":  true,
	// classCanaryCheck's k8s_class_egress_containment:<class>: the other classes keep starting.
	"k8s_class_egress_containment:CC2": true, "k8s_class_egress_containment:CC3": true,
	"k8s_gated_start": true,
	// podAdoptionSetupRows' k8s_pod_adoption:<namespace>, as TestSetupPodAdoptionRows names it: a namespace not ready refuses
	// only the runs that adopt a pod there.
	"k8s_pod_adoption:" + adoptNamespace: true,
	"private_ip_refusals":                true,
	"recording":                          true,
	"github_ref_ruleset":                 true, "platform_wsl": true, "platform_macos": true, "self_host_runner_grant": true, "defaults_changed": true,
	// providerAccessCheck's llm_provider:<provider id>, as its test names it.
	"llm_provider:corp-gateway": true,
	// awsSignInReachRows' aws_signin_reach:<oidc|portal>:<region>: a sign-in host wardynd cannot reach refuses no run.
	"aws_signin_reach:oidc:us-east-1": true, "aws_signin_reach:portal:us-east-1": true,
	"aws_signin_reach:oidc:eu-west-2": true, "aws_signin_reach:portal:eu-west-2": true,
}

// assertSetupCheckBlocking is the one gate every case in TestSetupCheckBlocking
// runs through.
func assertSetupCheckBlocking(t *testing.T, chk SetupCheck) {
	t.Helper()
	if wantStatus, known := setupCheckBlockingStatus[chk.ID]; known {
		want := chk.Status == wantStatus
		if chk.Blocking != want {
			t.Errorf("%s (status=%s): Blocking = %v, want %v", chk.ID, chk.Status, chk.Blocking, want)
		}
		return
	}
	if !setupCheckNeverBlocks[chk.ID] {
		t.Fatalf("check id %q is in neither setupCheckBlockingStatus nor setupCheckNeverBlocks — "+
			"record a Blocking decision for it in one of those two tables, don't let it default silently", chk.ID)
	}
	if chk.Blocking {
		t.Errorf("%s (status=%s): Blocking = true, want false — only the three console-confiscating arms may set it", chk.ID, chk.Status)
	}
}

// TestSetupCheckBlocking calls the pure check constructors directly (not a
// golden-style HTTP fixture matrix — that route can't reach confinement_floor,
// which needs a DefaultPolicy no golden fixture sets) across every arm/status
// each one can produce, and asserts Blocking through assertSetupCheckBlocking.
func TestSetupCheckBlocking(t *testing.T) {
	// The three blocking-capable ids: the blocking arm(s), and their other
	// arms — ssoRBACCheck has two distinct warn causes (#484's original and
	// #491's default-role cause), both exercised below.
	assertSetupCheckBlocking(t, runnerCheck(SetupRunner{Driver: "none"}))
	if chk, ok := selfHostGrantCheck(upgradeEstate{SelfHostRestricted: true, ClaimedPersonal: 1}); ok {
		assertSetupCheckBlocking(t, chk)
	}
	if chk, ok := defaultsChangedCheck("0.9.2", defaultChanges); ok {
		assertSetupCheckBlocking(t, chk)
	}
	if chk, ok := runnerLimitsCheck(2); ok {
		assertSetupCheckBlocking(t, chk)
	}
	if chk, ok := credentialDeliveryCheck([]placement.UnbuildableRow{{Class: placement.ClassAPIKey, Mode: placement.ModeRunnerResident}}); ok {
		assertSetupCheckBlocking(t, chk)
	}
	assertSetupCheckBlocking(t, runnerCheck(SetupRunner{Driver: "docker", ConfinementClasses: []string{"CC1"}}))
	assertSetupCheckBlocking(t, runnerCheck(SetupRunner{Driver: "docker", ConfinementClasses: []string{"CC1", "CC2"}}))

	if chk, ok := confinementFloorCheck(SetupRunner{Driver: "docker", ConfinementClasses: []string{"CC1"}}, types.CC2); ok {
		assertSetupCheckBlocking(t, chk)
	} else {
		t.Fatal("confinementFloorCheck absent, want a floor-mismatch row")
	}

	for _, c := range []struct {
		pending bool
		st      oidc.LogoutQueueStats
	}{{true, oidc.LogoutQueueStats{Held: 2}}, {false, oidc.LogoutQueueStats{Unverifiable: 1}}} {
		if chk, ok := ssoDiscoveryCheck(c.pending, c.st); ok {
			assertSetupCheckBlocking(t, chk)
		} else {
			t.Fatalf("ssoDiscoveryCheck(%v, %+v) absent", c.pending, c.st)
		}
	}

	if chk, ok := ssoRBACCheck(true, false, false, false, false); ok {
		assertSetupCheckBlocking(t, chk)
	} else {
		t.Fatal("ssoRBACCheck absent")
	}
	if chk, ok := ssoRBACCheck(true, true, false, false, false); ok {
		assertSetupCheckBlocking(t, chk)
	} else {
		t.Fatal("ssoRBACCheck absent")
	}
	if chk, ok := ssoRBACCheck(true, false, false, true, false); ok {
		assertSetupCheckBlocking(t, chk)
	} else {
		t.Fatal("ssoRBACCheck absent")
	}
	// #491: the default-role-admin warn arm blocks too (Q457-6's canon treats
	// Blocking as this row's own concern, not the banner's).
	if chk, ok := ssoRBACCheck(true, true, false, false, true); ok {
		assertSetupCheckBlocking(t, chk)
	} else {
		t.Fatal("ssoRBACCheck absent")
	}

	// Every remaining id: false at every status it can carry.
	assertSetupCheckBlocking(t, envBuilderCheck(true))
	assertSetupCheckBlocking(t, envBuilderCheck(false))

	for _, netpol := range []string{"enforced", "acknowledged", "unenforced", "refused", "not_proven", ""} {
		chk, ok := k8sEgressContainmentCheck("k8s", netpol, false, time.Time{})
		if !ok {
			t.Fatalf("k8sEgressContainmentCheck(%q) absent", netpol)
		}
		assertSetupCheckBlocking(t, chk)
	}

	assertSetupCheckBlocking(t, ageKeyCheck(true))
	assertSetupCheckBlocking(t, ageKeyCheck(false))
	if chk, ok := staticKeyServiceCheck("AWS KMS in us-east-1", true, false); ok {
		assertSetupCheckBlocking(t, chk)
	} else {
		t.Fatal("staticKeyServiceCheck absent")
	}
	for _, chks := range [][]SetupCheck{
		secretStoreChecks("Vault at vault.example:8200", "", true, true, false, false),
		secretStoreChecks("", "Vault Transit at vault.example:8200", true, true, false, false),
		secretStoreChecks("", "", true, true, false, false),
	} {
		for _, chk := range chks {
			assertSetupCheckBlocking(t, chk)
		}
	}

	assertSetupCheckBlocking(t, siteConfigCheck(types.SiteConfig{}, nil))
	assertSetupCheckBlocking(t, siteConfigCheck(types.SiteConfig{UpstreamProxySecretRef: "x"}, map[string]bool{}))

	if chk, ok := internalHostsCheck(types.SiteConfig{InternalHosts: []types.InternalHost{{HostSuffix: "svc.cluster.local"}}}); ok {
		assertSetupCheckBlocking(t, chk)
	} else {
		t.Fatal("internalHostsCheck absent")
	}

	if chk, ok := tlsCookiePostureCheck(true, "https://wardyn.example.com/auth/callback", false); ok {
		assertSetupCheckBlocking(t, chk)
	} else {
		t.Fatal("tlsCookiePostureCheck absent")
	}
	if chk, ok := tlsCookiePostureCheck(true, "https://wardyn.example.com/auth/callback", true); ok {
		assertSetupCheckBlocking(t, chk)
	} else {
		t.Fatal("tlsCookiePostureCheck absent")
	}

	assertSetupCheckBlocking(t, scmProviderCheck(false, nil, setup.SCMPosture{}, false))
	assertSetupCheckBlocking(t, scmProviderCheck(true, nil, setup.SCMPosture{}, false))
	assertSetupCheckBlocking(t, scmProviderCheck(false, []string{"ssh-key-github-com"}, setup.SCMPosture{}, false))

	assertSetupCheckBlocking(t, hostProxyCheck(setup.HostProxyDetection{}, false))
	assertSetupCheckBlocking(t, hostProxyCheck(setup.HostProxyDetection{}, true))

	assertSetupCheckBlocking(t, artifactRepoCheck(types.SiteConfig{}))

	assertSetupCheckBlocking(t, permissionsPostureCheck(nil))

	assertSetupCheckBlocking(t, llmProviderCheck(nil))
	// warn — the caller's own provider credential is missing; per person, so
	// it must stay non-blocking.
	assertSetupCheckBlocking(t, llmProviderCheck([]SetupProviderAccess{{Provider: "corp-gateway", State: modelAccessNotConfigured}}))

	assertSetupCheckBlocking(t, agentImageCheck(nil))

	assertSetupCheckBlocking(t, refRulesetCheck("acme/widgets", false, "detail", nil))
	assertSetupCheckBlocking(t, refRulesetCheck("acme/widgets", true, "detail", nil))
}

// kek_required_unmet reports the posture and never blocks; a key service or
// store mode, which the flag accepts, shows no such row.
func TestSecretStoreChecks_KEKRequiredUnmet(t *testing.T) {
	has := func(rows []SetupCheck) *SetupCheck {
		for i := range rows {
			if rows[i].ID == "kek_required_unmet" {
				return &rows[i]
			}
		}
		return nil
	}
	if got := has(secretStoreChecks("", "", true, false, true, true)); got == nil || got.Status != "fail" || got.Blocking {
		t.Fatalf("local key with the flag set: row = %+v; want a non-blocking fail", got)
	}
	for _, rows := range [][]SetupCheck{
		secretStoreChecks("", "", true, false, true, false),
		secretStoreChecks("", "Vault Transit at vault.example:8200", true, false, true, true),
		secretStoreChecks("Vault at vault.example:8200", "", true, false, true, true),
	} {
		if has(rows) != nil {
			t.Fatalf("unexpected kek_required_unmet in %+v", rows)
		}
	}
}

// kek_local_rows warns, with the count, while a key service wraps new writes
// and rows the local key still wraps remain; it never blocks and is absent at
// zero, for a member, without the flag, without a key service, and in store mode.
func TestKEKLocalRowsRow(t *testing.T) {
	const svc = "Vault Transit at vault.example:8200"
	counter := func(n int) func(context.Context) (int, error) {
		return func(context.Context) (int, error) { return n, nil }
	}
	adminCtx := t.Context()
	rowsFor := func(ctx context.Context, cfg Config) []SetupCheck { return (&Server{cfg: cfg}).kekLocalRows(ctx) }
	base := Config{KEKRequired: true, SecretKeyService: svc, SecretLocalRows: counter(3)}

	rows := rowsFor(adminCtx, base)
	if len(rows) != 1 || rows[0].ID != "kek_local_rows" || rows[0].Status != "warn" || rows[0].Blocking ||
		!strings.Contains(rows[0].Detail, "3 stored credential rows and principal keys") || !strings.Contains(rows[0].Fix, "wardynd -rewrap") {
		t.Fatalf("three local rows: %+v", rows)
	}
	assertSetupCheckBlocking(t, rows[0])

	member := withOIDCRole(withOIDCHuman(adminCtx, "sub-member"), "member")
	if rows := rowsFor(member, base); rows != nil {
		t.Fatalf("a member's call read the count: %+v", rows)
	}

	zero := base
	zero.SecretLocalRows = counter(0)
	if rows := rowsFor(adminCtx, zero); rows != nil {
		t.Fatalf("zero local rows: %+v, want no row", rows)
	}
	for name, mutate := range map[string]func(*Config){
		"flag unset":     func(c *Config) { c.KEKRequired = false },
		"no key service": func(c *Config) { c.SecretKeyService = "" },
		"store mode":     func(c *Config) { c.SecretStoreExternal = "Vault at vault.example:8200" },
		"no count":       func(c *Config) { c.SecretLocalRows = nil },
		"count fails": func(c *Config) {
			c.SecretLocalRows = func(context.Context) (int, error) { return 0, errors.New("down") }
		},
	} {
		c := base
		mutate(&c)
		if rows := rowsFor(adminCtx, c); rows != nil {
			t.Errorf("%s: %+v, want no row", name, rows)
		}
	}
}

// GET /setup/status carries the kek_local_rows row, with the count from the configured reader.
func TestSetupStatus_ShowsKEKLocalRows(t *testing.T) {
	srv := New(Config{
		BaseCtx: testBaseCtx(t), AdminToken: adminToken,
		KEKRequired: true, SecretKeyService: "Vault Transit at vault.example:8200",
		SecretLocalRows: func(context.Context) (int, error) { return 4, nil },
	})
	code, st := decodeSetup(t, srv, adminToken)
	if code != 200 {
		t.Fatalf("GET /setup/status: code = %d, want 200", code)
	}
	for _, c := range st.Checks {
		if c.ID == "kek_local_rows" {
			if c.Status != "warn" || !strings.Contains(c.Detail, "4 stored credential rows") {
				t.Fatalf("kek_local_rows = %+v", c)
			}
			return
		}
	}
	t.Fatalf("no kek_local_rows row in %+v", st.Checks)
}

// A member's GET /setup/status carries no kek_local_rows row, and the count is never read for them;
// an admin on the same server does get it.
func TestSetupStatus_KEKLocalRowsAbsentForAMember(t *testing.T) {
	var reads atomic.Int32
	h := newHarness(t)
	cfg := baseTestConfig(h, &integStore{govEscapeStore: newGovEscapeStore(&capStore{})})
	cfg.Runner = &fakeRunner{}
	cfg.Secrets = &memSecrets{m: map[string][]byte{}}
	cfg.OIDC = &oidc.Authenticator{}
	cfg.KEKRequired, cfg.SecretKeyService = true, "Vault Transit at vault.example:8200"
	cfg.SecretLocalRows = func(context.Context) (int, error) { reads.Add(1); return 4, nil }
	srv := New(cfg)
	has := func(role string) bool {
		code, st := decodeSetupSSO(t, srv, ssoSession(t, "sub-"+role, role+"@corp.example", role))
		if code != 200 {
			t.Fatalf("%s GET /setup/status: code = %d, want 200", role, code)
		}
		for _, c := range st.Checks {
			if c.ID == "kek_local_rows" {
				return true
			}
		}
		return false
	}
	if !has(oidc.RoleAdmin) {
		t.Fatal("an admin's status carries no kek_local_rows row; the fixture is not exercising the row")
	}
	reads.Store(0)
	if has(oidc.RoleUser) {
		t.Error("a member's status carries kek_local_rows")
	}
	if reads.Load() != 0 {
		t.Errorf("the local-row count was read %d time(s) for a member", reads.Load())
	}
}

// connectCounter counts the connections a pool tries to open, which is one for each read it is asked.
type connectCounter struct{ n atomic.Int32 }

func (c *connectCounter) TraceConnectStart(ctx context.Context, _ pgx.TraceConnectStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (c *connectCounter) TraceConnectEnd(context.Context, pgx.TraceConnectEndData) {}

func (c *connectCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (c *connectCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// handleSetupStatus redacts every check for anyone but an operator, so a security admin's status call
// reads neither the key-custody rows nor the local-row count; an admin's reads both.
func TestSetupStatus_KeyCustodyRowsAreOnlyReadForAnOperator(t *testing.T) {
	var keyReads connectCounter
	cfgPool, err := pgxpool.ParseConfig("postgres://wardyn@127.0.0.1:1/wardyn?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	cfgPool.ConnConfig.Tracer = &keyReads
	pool, err := pgxpool.NewWithConfig(t.Context(), cfgPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	var localReads atomic.Int32
	h := newHarness(t)
	cfg := baseTestConfig(h, &integStore{govEscapeStore: newGovEscapeStore(&capStore{})})
	cfg.Runner = &fakeRunner{}
	cfg.Secrets = &memSecrets{m: map[string][]byte{}}
	cfg.OIDC = &oidc.Authenticator{}
	cfg.KEKRequired, cfg.SecretKeyService = true, "Vault Transit at vault.example:8200"
	cfg.SecretLocalRows = func(context.Context) (int, error) { localReads.Add(1); return 4, nil }
	cfg.KeyDomains = keydomain.NewService(pool, []string{"finance"})
	srv := New(cfg)
	status := func(role string) {
		t.Helper()
		if code, _ := decodeSetupSSO(t, srv, ssoSession(t, "sub-"+role, role+"@corp.example", role)); code != 200 {
			t.Fatalf("%s GET /setup/status: code = %d, want 200", role, code)
		}
	}

	status(oidc.RoleAdmin)
	if localReads.Load() == 0 || keyReads.n.Load() == 0 {
		t.Fatalf("an admin's status read the local-row count %d time(s) and tried %d key-domain read(s); the fixture is not exercising the rows",
			localReads.Load(), keyReads.n.Load())
	}
	localReads.Store(0)
	keyReads.n.Store(0)
	status(oidc.RoleSecurityAdmin)
	if localReads.Load() != 0 || keyReads.n.Load() != 0 {
		t.Errorf("a security admin's status read the local-row count %d time(s) and tried %d key-domain read(s); both are redacted for them",
			localReads.Load(), keyReads.n.Load())
	}
}

// TestPlatformSplitRow is M5 S5's platform_split row under a key service: amber, naming the key
// service's own setting, until the boot keys have a key and identity of their own, then ok.
func TestPlatformSplitRow(t *testing.T) {
	for label, c := range map[string]struct {
		keyService, fix string
	}{
		"transit":   {"Vault Transit at vault.example:8200", "WARDYN_VAULT_TRANSIT_KEY_PLATFORM"},
		"key vault": {"Key Vault myvault", "WARDYN_AZURE_KEK_KEY_PLATFORM, WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM and WARDYN_AZURE_CLIENT_ID_PLATFORM"},
	} {
		rows := secretStoreChecks("", c.keyService, true, true, false, false)
		if len(rows) != 2 || rows[0].ID != "kek_service" || rows[1].ID != "platform_split" || rows[1].Status != "warn" ||
			rows[1].Detail != platformSplitShared || !strings.Contains(rows[1].Fix, c.fix) || !strings.Contains(rows[1].Fix, "-rewrap-adopt-boot-keys") {
			t.Errorf("%s unsplit: %+v", label, rows)
		}
		rows = secretStoreChecks("", c.keyService, true, true, true, false)
		want := "Wardyn's own signing and session keys use a separate key and identity in " + c.keyService + "; the credential identity can't reach them."
		if len(rows) != 2 || rows[1].ID != "platform_split" || rows[1].Status != "ok" || rows[1].Detail != want || rows[1].Fix != "" {
			t.Errorf("%s split: %+v", label, rows)
		}
	}
}

// TestKeyCustodyRows is M5 S5's three key-custody rows, text for text.
func TestKeyCustodyRows(t *testing.T) {
	now := time.Now().UTC()
	row := func(k keyCustody, id string) SetupCheck {
		k.Now = now
		for _, c := range keyCustodyChecks(k) {
			if c.ID == id {
				return c
			}
		}
		t.Fatalf("no %s row", id)
		return SetupCheck{}
	}
	if c := row(keyCustody{}, "key_domains"); c.Status != "info" || c.Detail != "Only default: everyone's keys use this deployment's credential key." {
		t.Errorf("no domains: %+v", c)
	}
	if c := row(keyCustody{Domains: []string{"finance", "research"}}, "key_domains"); c.Status != "ok" || c.Detail != "2 key domains, each proven at boot: finance, research." {
		t.Errorf("two domains: %+v", c)
	}
	if c := row(keyCustody{}, "principal_keys"); c.Status != "info" || c.Fix != "" ||
		c.Detail != "Off: credentials written now use this deployment's key, or the external secret store when one is set. Audit records use per-person keys either way." {
		t.Errorf("principal keys off: %+v", c)
	}
	if c := row(keyCustody{PrincipalKeys: true, RootKeyCreds: 4}, "principal_keys"); c.Status != "info" ||
		c.Detail != "On. 4 stored credentials still use this deployment's key." || c.Fix != "Run wardynd -rewrap-principal-keys to re-seal them." {
		t.Errorf("principal keys on, 4 left: %+v", c)
	}
	if c := row(keyCustody{PrincipalKeys: true, ExternalCreds: 2}, "principal_keys"); c.Status != "ok" || c.Fix != "" ||
		c.Detail != "On. Every stored credential held here is sealed under its owner's key. 2 are kept in the external secret store instead, outside these keys." {
		t.Errorf("principal keys on, 2 external: %+v", c)
	}
	if c := row(keyCustody{PrincipalKeys: true}, "principal_keys"); c.Status != "ok" || c.Detail != "On. Every stored credential is sealed under its owner's key." {
		t.Errorf("principal keys on, none left: %+v", c)
	}
	if c := row(keyCustody{}, "key_domain_changes"); c.Status != "ok" || c.Detail != "No key-domain assignment changed in the last 30 days." || c.Fix != "" {
		t.Errorf("no changes: %+v", c)
	}
	c := row(keyCustody{Changes: keydomain.Changes{Count: 3, Latest: now.Add(-49 * time.Hour), LatestBy: "admin@example.com"}}, "key_domain_changes")
	if c.Status != "warn" || c.Detail != "3 key-domain assignment changes in the last 30 days, the latest 2 days ago by admin@example.com. Each one moves where that person's next keys are made." ||
		c.Fix != "Check each in Audit: key_domain.assignment.set and key_domain.assignment.delete." {
		t.Errorf("3 changes: %+v", c)
	}
	// Under WARDYN_AUDIT_SEAL=full every human actor is a pseudonym; it is never shown.
	if c := row(keyCustody{Changes: keydomain.Changes{Count: 1, Latest: now, LatestBy: "subject:7f9c"}}, "key_domain_changes"); !strings.Contains(c.Detail, "the latest today by an admin whose name the audit seal hides.") || strings.Contains(c.Detail, "subject:") {
		t.Errorf("a sealed actor: %+v", c)
	}
	c = row(keyCustody{Domains: []string{"finance"}, Undeclared: []keydomain.UndeclaredDomain{{Domain: "legal", Assignments: 2}, {Domain: "research", Assignments: 1}}}, "key_domain_assignments")
	if c.Status != "warn" || c.Detail != "Key-domain assignments name domains that WARDYN_KEY_DOMAINS_FILE does not declare: legal (2), research (1). Every person such an assignment covers fails to get a key." ||
		c.Fix != "Declare each domain in WARDYN_KEY_DOMAINS_FILE again and restart, or assign those people to a declared domain." {
		t.Errorf("undeclared domains: %+v", c)
	}
	for _, c := range keyCustodyChecks(keyCustody{Now: now}) {
		if c.ID == "key_domain_assignments" {
			t.Errorf("the undeclared-domain row is shown with none undeclared: %+v", c)
		}
	}
	if c := row(keyCustody{Changes: keydomain.Changes{Count: 1, Latest: now.Add(-time.Hour), LatestBy: "a"}}, "key_domain_changes"); !strings.Contains(c.Detail, "1 key-domain assignment change in") || !strings.Contains(c.Detail, "the latest today by a.") {
		t.Errorf("1 change: %+v", c)
	}
}

// kek_service_static_key is amber only while a key service is reached with a
// long-lived access key; a role's credentials, no key service and store mode
// never raise it.
func TestStaticKeyServiceCheck(t *testing.T) {
	chk, ok := staticKeyServiceCheck("AWS KMS in us-east-1", true, false)
	if !ok || chk.ID != "kek_service_static_key" || chk.Label != "Credential key access" || chk.Status != "warn" ||
		!strings.Contains(chk.Detail, "long-lived AWS access key") || !strings.Contains(chk.Fix, "IRSA or EKS Pod Identity") {
		t.Fatalf("static key row = %+v, %v", chk, ok)
	}
	node, ok := staticKeyServiceCheck("AWS KMS in us-east-1", false, true)
	if !ok || node.ID != "kek_service_static_key" || node.Status != "warn" ||
		!strings.Contains(node.Detail, "node's instance role") || !strings.Contains(node.Fix, "IRSA or EKS Pod Identity on Kubernetes") ||
		!strings.Contains(node.Detail, "pod or process") { // a plain EC2 Docker host has no pods
		t.Fatalf("node role row = %+v, %v", node, ok)
	}
	for name, c := range map[string]struct {
		keyService       string
		static, nodeRole bool
	}{
		"role credentials":          {"AWS KMS in us-east-1", false, false},
		"no key service":            {"", true, false},
		"no key service, node role": {"", false, true},
		"neither of the two":        {"", false, false},
	} {
		if chk, ok := staticKeyServiceCheck(c.keyService, c.static, c.nodeRole); ok {
			t.Errorf("%s: static key row %+v, want none", name, chk)
		}
	}
}

// A k8s runner that did not report its capabilities has no canary verdict to upgrade for: the row
// points at substrate_health, not at a wardynd upgrade.
func TestK8sEgressContainmentCheck_UnreadableRunnerPointsAtSubstrateHealth(t *testing.T) {
	chk, ok := k8sEgressContainmentCheck("k8s", "", true, time.Time{})
	if !ok || chk.Status != "fail" {
		t.Fatalf("check = %+v (ok=%v), want a fail row", chk, ok)
	}
	if strings.Contains(chk.Fix, "Upgrade wardynd") || !strings.Contains(chk.Fix, "substrate_health") {
		t.Errorf("Fix = %q, want it to point at substrate_health and not at an upgrade", chk.Fix)
	}
	old, _ := k8sEgressContainmentCheck("k8s", "", false, time.Time{})
	if !strings.Contains(old.Fix, "Upgrade wardynd") {
		t.Errorf("a runner that answered without a verdict keeps the upgrade advice, Fix = %q", old.Fix)
	}
}
