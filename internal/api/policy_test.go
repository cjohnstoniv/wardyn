// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestValidatePolicySpec_GrantScopeShapes pins that github_token and cloud_sts
// grant scopes are validated at policy-write time, like
// api_key/git_pat/ssh_key, not just checked for kind membership and a
// non-negative TTL. Dropping those branches makes every "want error" case
// accepted and fails here.
func TestValidatePolicySpec_GrantScopeShapes(t *testing.T) {
	grant := func(kind types.GrantKind, scope string) types.RunPolicySpec {
		return types.RunPolicySpec{
			MinConfinementClass: types.CC2,
			EligibleGrants:      []types.GrantSpec{{Kind: kind, Scope: json.RawMessage(scope)}},
		}
	}
	tests := []struct {
		name    string
		spec    types.RunPolicySpec
		wantErr bool
	}{
		// github_token: shipped templates carry empty repos + a valid perm map.
		{"github valid read", grant(types.GrantGitHubToken, `{"repos":[],"permissions":{"contents":"read"}}`), false},
		{"github valid write multi", grant(types.GrantGitHubToken, `{"repos":["acme/api","acme/web"],"permissions":{"contents":"write","pull_requests":"write"}}`), false},
		{"github no scope", grant(types.GrantGitHubToken, `null`), false},
		{"github unknown permission key", grant(types.GrantGitHubToken, `{"repos":[],"permissions":{"totally_bogus":"read"}}`), true},
		{"github malformed repo", grant(types.GrantGitHubToken, `{"repos":["not-owner-name"],"permissions":{"contents":"read"}}`), true},
		// A three-segment repo is refused at WRITE time. It has to be: the broker
		// predicate (splitRepos) and the api-side git-broker allowlist builder
		// (githubScopeRepos) disagreed about it, so accepting it here shipped a
		// policy whose run was silently NOT brokered — no /wardyn/gh/ route and
		// no injected deny of the four GitHub hosts.
		{"github three-segment repo", grant(types.GrantGitHubToken, `{"repos":["acme/widget/extra"]}`), true},
		{"github mixed owners", grant(types.GrantGitHubToken, `{"repos":["acme/api","other/web"]}`), true},
		{"github scope not object", grant(types.GrantGitHubToken, `["contents"]`), true},
		// cloud_sts: empty object is the only shape; a non-object is rejected.
		{"cloudsts empty object", grant(types.GrantCloudSTS, `{}`), false},
		{"cloudsts null", grant(types.GrantCloudSTS, `null`), false},
		{"cloudsts non-object", grant(types.GrantCloudSTS, `"role-arn"`), true},
		// api_key must fail closed on an undecodable scope, the same as
		// git_pat/ssh_key just below — a missing host/secret_name or non-JSON
		// scope must not be silently accepted (as a check that only ran `if
		// derr == nil` would), or a malformed default-policy api_key grant
		// boots wardynd clean and only 422s at first run-creation.
		{"api_key valid", grant(types.GrantAPIKey, `{"host":"api.anthropic.com","secret_name":"anthropic-api-key"}`), false},
		{"api_key missing host", grant(types.GrantAPIKey, `{"secret_name":"anthropic-api-key"}`), true},
		{"api_key missing secret_name", grant(types.GrantAPIKey, `{"host":"api.anthropic.com"}`), true},
		{"api_key non-object", grant(types.GrantAPIKey, `"not-an-object"`), true},
		{"api_key null scope", grant(types.GrantAPIKey, `null`), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePolicySpec(tc.spec)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validatePolicySpec err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestConfinementGE(t *testing.T) {
	cases := []struct {
		have, want types.ConfinementClass
		ge         bool
	}{
		{types.CC2, types.CC1, true},
		{types.CC1, types.CC2, false},
		{types.CC3, types.CC3, true},
		{types.CC1, types.CC1, true},
		{"", types.CC1, false},                         // unknown ranks 0 (fail closed)
		{types.CC1, types.ConfinementClass("X"), true}, // unknown want ranks 0
	}
	for _, c := range cases {
		if got := confinementGE(c.have, c.want); got != c.ge {
			t.Errorf("confinementGE(%q,%q) = %v, want %v", c.have, c.want, got, c.ge)
		}
	}
}

func TestBestClass(t *testing.T) {
	if got := bestClass([]types.ConfinementClass{types.CC1, types.CC2}); got != types.CC2 {
		t.Errorf("bestClass = %q, want CC2", got)
	}
	if got := bestClass(nil); got != "" {
		t.Errorf("bestClass(nil) = %q, want empty", got)
	}
	if got := bestClass([]types.ConfinementClass{types.CC3, types.CC1}); got != types.CC3 {
		t.Errorf("bestClass strongest = %q, want CC3", got)
	}
}

func TestValidateLLMInspection(t *testing.T) {
	base := func(li *types.LLMInspectionSpec, domains []string) types.RunPolicySpec {
		return types.RunPolicySpec{MinConfinementClass: types.CC2, LLMInspection: li, AllowedDomains: domains}
	}
	presidio := []string{"presidio"}
	cases := []struct {
		name    string
		li      *types.LLMInspectionSpec
		domains []string
		ok      bool
	}{
		{"nil is off (valid)", nil, nil, true},
		{"explicit off", &types.LLMInspectionSpec{Mode: "off"}, nil, true},
		{"alert + secrets", &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true}, nil, true},
		{"block + secrets + opts", &types.LLMInspectionSpec{Mode: "block", DetectSecrets: true, OnScannerError: "block", BlockMinSeverity: "high", MaxScanBytes: 4096}, nil, true},
		{"mode set but no detector", &types.LLMInspectionSpec{Mode: "alert"}, nil, false},
		{"unknown mode", &types.LLMInspectionSpec{Mode: "redact", DetectSecrets: true}, nil, false},
		{"secret patterns ok", &types.LLMInspectionSpec{Mode: "alert", DetectSecretPatterns: true}, nil, true},
		{"entropy ok", &types.LLMInspectionSpec{Mode: "alert", DetectEntropy: true}, nil, true},
		{"pii ok", &types.LLMInspectionSpec{Mode: "alert", DetectPII: true}, nil, true},
		{"sidecar url is a detector, host allowlisted", &types.LLMInspectionSpec{Mode: "alert", DetectorSidecarURL: "http://presidio:8080/scan"}, presidio, true},
		// belt-and-braces: a well-formed http(s) sidecar URL is still refused
		// when its host is not in the same policy's own egress allowlist — the
		// operator must explicitly bless it, exactly like a brokered api_key
		// injection requires an exact allowlist entry (domainAllowedExact).
		// Checking only the http(s) prefix would let an operator-authored (or
		// member-smuggled) ceiling point the sidecar at an unlisted host.
		{"sidecar url host NOT in operator allowlist is rejected", &types.LLMInspectionSpec{Mode: "alert", DetectorSidecarURL: "http://presidio:8080/scan"}, nil, false},
		{"presidio format in alert mode, host allowlisted", &types.LLMInspectionSpec{Mode: "alert", DetectorSidecarURL: "http://presidio:3000/analyze", DetectorSidecarFormat: "presidio"}, presidio, true},
		{"presidio format in block mode at medium", &types.LLMInspectionSpec{Mode: "block", DetectorSidecarURL: "http://presidio:3000/analyze", DetectorSidecarFormat: "presidio", BlockMinSeverity: "medium"}, presidio, true},
		{"presidio format in block mode at high", &types.LLMInspectionSpec{Mode: "block", DetectorSidecarURL: "http://presidio:3000/analyze", DetectorSidecarFormat: "presidio", BlockMinSeverity: "high"}, presidio, true},
		{"presidio format in block mode at critical", &types.LLMInspectionSpec{Mode: "block", DetectorSidecarURL: "http://presidio:3000/analyze", DetectorSidecarFormat: "presidio", BlockMinSeverity: "critical"}, presidio, true},
		{"presidio format in block mode with the default severity is refused", &types.LLMInspectionSpec{Mode: "block", DetectorSidecarURL: "http://presidio:3000/analyze", DetectorSidecarFormat: "presidio"}, presidio, false},
		{"presidio format in block mode at low is refused", &types.LLMInspectionSpec{Mode: "block", DetectorSidecarURL: "http://presidio:3000/analyze", DetectorSidecarFormat: "presidio", BlockMinSeverity: "low"}, presidio, false},
		{"presidio format needs detector_sidecar_url", &types.LLMInspectionSpec{Mode: "alert", DetectPII: true, DetectorSidecarFormat: "presidio"}, nil, false},
		{"an unknown detector_sidecar_format is refused", &types.LLMInspectionSpec{Mode: "alert", DetectorSidecarURL: "http://presidio:3000/analyze", DetectorSidecarFormat: "custom"}, presidio, false},
		{"a wardyn-format sidecar in block mode at low stays valid", &types.LLMInspectionSpec{Mode: "block", DetectorSidecarURL: "http://presidio:3000/analyze"}, presidio, true},
		{"bad sidecar url (no scheme, rejected before the allowlist check)", &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, DetectorSidecarURL: "presidio:8080"}, nil, false},
		{"negative max_scan_bytes", &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, MaxScanBytes: -1}, nil, false},
		{"bad on_scanner_error", &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, OnScannerError: "explode"}, nil, false},
		{"block_min_severity info opts into the report-only secret rules", &types.LLMInspectionSpec{Mode: "block", DetectSecretPatterns: true, BlockMinSeverity: "info"}, nil, true},
		{"bad block_min_severity", &types.LLMInspectionSpec{Mode: "block", DetectSecrets: true, BlockMinSeverity: "ultra"}, nil, false},
		{"require_inspectable needs intercept_tls", &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, RequireInspectableLLM: true}, nil, false},
		{"require_inspectable with intercept_tls ok", &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, RequireInspectableLLM: true, InterceptTLS: true}, nil, true},
		{"intercept_tls alone ok", &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, InterceptTLS: true}, nil, true},
		// A raw value can never be authored — only names.
		{"workspace_secret_values rejected on write; author workspace_secret_names instead", &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, WorkspaceSecretValues: []string{"super-secret-value"}}, nil, false},
		{"workspace_secret_names ok (the field an operator actually authors)", &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, WorkspaceSecretNames: []string{"prod-db-password"}}, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePolicySpec(base(tc.li, tc.domains))
			if tc.ok && err != nil {
				t.Fatalf("expected valid, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}

func TestValidatePolicySpec(t *testing.T) {
	good := types.RunPolicySpec{MinConfinementClass: types.CC2}
	if err := validatePolicySpec(good); err != nil {
		t.Errorf("good policy rejected: %v", err)
	}
	if err := validatePolicySpec(types.RunPolicySpec{}); err == nil {
		t.Error("empty min_confinement_class accepted")
	}
	if err := validatePolicySpec(types.RunPolicySpec{MinConfinementClass: "CC9"}); err == nil {
		t.Error("unknown confinement class accepted")
	}
	bad := types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		EligibleGrants:      []types.GrantSpec{{Kind: "weird"}},
	}
	if err := validatePolicySpec(bad); err == nil {
		t.Error("unknown grant kind accepted")
	}

	// An empty allowed_domains WITHOUT allow-all is a valid deny-all policy:
	// validatePolicySpec must NOT newly require domains.
	denyAll := types.RunPolicySpec{MinConfinementClass: types.CC2}
	if err := validatePolicySpec(denyAll); err != nil {
		t.Errorf("empty-allowlist deny-all policy rejected: %v", err)
	}

	// Allow-all (deny-list only) mode must be accepted, including with an EMPTY
	// allowed_domains. denied_domains and first_use_approval may coexist
	// (first_use_approval is inert under allow-all; allow-all wins).
	allowAll := types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		AllowAllEgress:      true,
		DeniedDomains:       []string{"blocked.example.com"},
		FirstUseApproval:    types.FirstUseDenyWithReview,
	}
	if err := validatePolicySpec(allowAll); err != nil {
		t.Errorf("allow_all_egress policy rejected: %v", err)
	}
}

// TestValidatePolicySpec_WorkspaceTargets covers B3's structural checks added
// to validatePolicySpec: a WorkspaceRepo's (optional) Target must pass
// runner.ValidateTarget (the extracted target-prefix half of ValidateMount),
// and every WorkspaceMount + WorkspaceRepo target together must be unique — a
// clone must never land on a bind-mount target, or vice versa.
func TestValidatePolicySpec_WorkspaceTargets(t *testing.T) {
	base := func() types.RunPolicySpec {
		return types.RunPolicySpec{MinConfinementClass: types.CC2}
	}
	cases := []struct {
		name string
		spec types.RunPolicySpec
		ok   bool
	}{
		{
			"distinct mount targets ok",
			func() types.RunPolicySpec {
				s := base()
				s.WorkspaceMounts = []types.WorkspaceMount{
					{Source: "/home/u/a", Target: "/work/a"},
					{Source: "/home/u/b", Target: "/work/b"},
				}
				return s
			}(),
			true,
		},
		{
			"duplicate mount targets rejected",
			func() types.RunPolicySpec {
				s := base()
				s.WorkspaceMounts = []types.WorkspaceMount{
					{Source: "/home/u/a", Target: "/work/dup"},
					{Source: "/home/u/b", Target: "/work/dup"},
				}
				return s
			}(),
			false,
		},
		{
			"repo with valid distinct target ok",
			func() types.RunPolicySpec {
				s := base()
				s.WorkspaceMounts = []types.WorkspaceMount{{Source: "/home/u/a", Target: "/work/a"}}
				s.WorkspaceRepos = []types.WorkspaceRepo{{Repo: "org/repo", Target: "/work/repo"}}
				return s
			}(),
			true,
		},
		{
			"repo target colliding with a mount target rejected",
			func() types.RunPolicySpec {
				s := base()
				s.WorkspaceMounts = []types.WorkspaceMount{{Source: "/home/u/a", Target: "/work/shared"}}
				s.WorkspaceRepos = []types.WorkspaceRepo{{Repo: "org/repo", Target: "/work/shared"}}
				return s
			}(),
			false,
		},
		{
			"two repo targets colliding rejected",
			func() types.RunPolicySpec {
				s := base()
				s.WorkspaceRepos = []types.WorkspaceRepo{
					{Repo: "org/one", Target: "/work/dup"},
					{Repo: "org/two", Target: "/work/dup"},
				}
				return s
			}(),
			false,
		},
		{
			"repo target outside allowed prefix rejected",
			func() types.RunPolicySpec {
				s := base()
				s.WorkspaceRepos = []types.WorkspaceRepo{{Repo: "org/repo", Target: "/etc/repo"}}
				return s
			}(),
			false,
		},
		{
			"repo with no target never collides (default is a later wave's concern)",
			func() types.RunPolicySpec {
				s := base()
				s.WorkspaceMounts = []types.WorkspaceMount{{Source: "/home/u/a", Target: "/work/a"}}
				s.WorkspaceRepos = []types.WorkspaceRepo{
					{Repo: "org/one"},
					{Repo: "org/two"},
				}
				return s
			}(),
			true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validatePolicySpec(c.spec)
			if c.ok && err != nil {
				t.Fatalf("expected valid, got %v", err)
			}
			if !c.ok && err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}

func TestLoadPolicySpecRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	content := `{
		"allowed_domains": ["api.anthropic.com"],
		"first_use_approval": true,
		"min_confinement_class": "CC2",
		"eligible_grants": [
			{"kind":"github_token","scope":{"repos":[],"permissions":{"contents":"read"}},"ttl_seconds":3600,"requires_approval":true}
		]
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	spec, err := LoadPolicySpec(path)
	if err != nil {
		t.Fatalf("LoadPolicySpec: %v", err)
	}
	if spec.MinConfinementClass != types.CC2 {
		t.Errorf("min_confinement_class = %q", spec.MinConfinementClass)
	}
	if !spec.FirstUseApproval.RaisesApproval() {
		t.Error("first_use_approval lost")
	}
	if len(spec.EligibleGrants) != 1 || spec.EligibleGrants[0].Kind != types.GrantGitHubToken {
		t.Errorf("eligible grants = %+v", spec.EligibleGrants)
	}
}

func TestLoadPolicySpecRejectsUnknownField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	// DisallowUnknownFields must reject typos that would silently widen behavior.
	content := `{"min_confinement_class":"CC2","allowd_domains":["x"]}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicySpec(path); err == nil {
		t.Error("unknown field accepted; want rejection (fail closed)")
	}
}

// A policy file is one JSON object with no key written twice: a second object, text after the first,
// or a repeated key fails the load, since a restriction would otherwise be ignored.
func TestLoadPolicySpecRefusesAnAmbiguousFile(t *testing.T) {
	const one = `{"min_confinement_class":"CC2","push_rules":{"max_file_size_mib":500}}`
	for name, content := range map[string]string{
		"second object": one + ` {"denied_domains":["example.com"]}`,
		"trailing text": one + ` junk`,
		"a key twice":   `{"min_confinement_class":"CC3","push_rules":{"max_file_size_mib":500},"min_confinement_class":"CC2"}`,
	} {
		path := filepath.Join(t.TempDir(), "policy.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadPolicySpec(path); err == nil {
			t.Errorf("%s: loaded, want the file refused", name)
		}
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(one+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicySpec(path); err != nil {
		t.Errorf("one object and a line break: %v", err)
	}
}

func boolPtr(b bool) *bool { return &b }

// TestValidatePolicySpec_WorkspaceMounts asserts the policy-write-time half of
// the bind-mount guardrail: a policy with a dangerous WorkspaceMount.Source (or
// bad Target) is rejected (so the create-policy endpoint 400s), while an allowed
// mount validates. This mirrors the docker driver's defense-in-depth re-check.
func TestValidatePolicySpec_WorkspaceMounts(t *testing.T) {
	base := func(wm types.WorkspaceMount) types.RunPolicySpec {
		return types.RunPolicySpec{
			MinConfinementClass: types.CC2,
			WorkspaceMounts:     []types.WorkspaceMount{wm},
		}
	}

	// Allowed: absolute, non-dangerous source; allowed target prefix.
	if err := validatePolicySpec(base(types.WorkspaceMount{
		Source: "/home/maintainer/repo", Target: "/home/agent/work", ReadOnly: boolPtr(false),
	})); err != nil {
		t.Errorf("allowed workspace mount rejected: %v", err)
	}
	// Allowed: omitted read_only (defaults read-only) still validates.
	if err := validatePolicySpec(base(types.WorkspaceMount{
		Source: "/srv/data", Target: "/work/data",
	})); err != nil {
		t.Errorf("default-RO workspace mount rejected: %v", err)
	}

	denied := []types.WorkspaceMount{
		{Source: "/", Target: "/home/agent/x"},
		{Source: "/var/run/docker.sock", Target: "/work/x"},
		{Source: "/etc", Target: "/work/x"},
		{Source: "/proc", Target: "/home/agent/x"},
		{Source: "/root/.ssh", Target: "/work/x"},
		{Source: "relative", Target: "/work/x"},
		{Source: "/home/u/repo", Target: "/etc"}, // bad target prefix
	}
	for _, wm := range denied {
		if err := validatePolicySpec(base(wm)); err == nil {
			t.Errorf("dangerous workspace mount %+v accepted; want rejection (fail closed)", wm)
		}
	}
}

// TestWorkspaceMount_ReadOnlyDefault asserts the safe default: an omitted
// read_only resolves to read-only; an explicit false yields read-write.
func TestWorkspaceMount_ReadOnlyDefault(t *testing.T) {
	if !(types.WorkspaceMount{}).ReadOnlyOrDefault() {
		t.Error("omitted read_only must default to read-only (true)")
	}
	if !(types.WorkspaceMount{ReadOnly: boolPtr(true)}).ReadOnlyOrDefault() {
		t.Error("explicit read_only=true must be read-only")
	}
	if (types.WorkspaceMount{ReadOnly: boolPtr(false)}).ReadOnlyOrDefault() {
		t.Error("explicit read_only=false must be read-write")
	}
}

func TestLoadPolicySpecDefaultExample(t *testing.T) {
	// The shipped default policy must validate.
	path := filepath.Join("..", "..", "examples", "policies", "default.json")
	if _, err := os.Stat(path); err != nil {
		t.Skip("example policy not present")
	}
	if _, err := LoadPolicySpec(path); err != nil {
		t.Errorf("shipped default policy invalid: %v", err)
	}
}

// TestValidatePolicySpec_UIApps covers the ui_apps write-time gate. The name is
// the sharp edge: it is interpolated into the launcher path the gateway execs
// inside the sandbox (/usr/local/bin/wardyn-ui-<name>) and into the enter URL's
// query, so a slash, a space, a shell metacharacter or ".." must be impossible
// HERE — every policy ingest funnels through validatePolicySpec, and nothing
// downstream sanitises the value again.
func TestValidatePolicySpec_UIApps(t *testing.T) {
	spec := func(apps ...types.UIApp) types.RunPolicySpec {
		return types.RunPolicySpec{MinConfinementClass: types.CC2, UIApps: apps}
	}
	cases := []struct {
		name string
		spec types.RunPolicySpec
		ok   bool
	}{
		{"no apps is the default", spec(), true},
		{"one app", spec(types.UIApp{Name: "code", Port: 8080}), true},
		{"path allowed", spec(types.UIApp{Name: "code", Port: 8080, Path: "/?folder=/work"}), true},
		{"two apps", spec(types.UIApp{Name: "code", Port: 8080}, types.UIApp{Name: "web", Port: 3000}), true},
		{"empty name", spec(types.UIApp{Port: 8080}), false},
		{"uppercase name", spec(types.UIApp{Name: "Code", Port: 8080}), false},
		{"path traversal in name", spec(types.UIApp{Name: "../../etc/x", Port: 8080}), false},
		{"slash in name", spec(types.UIApp{Name: "a/b", Port: 8080}), false},
		{"shell metacharacter in name", spec(types.UIApp{Name: "a;rm", Port: 8080}), false},
		{"space in name", spec(types.UIApp{Name: "a b", Port: 8080}), false},
		{"trailing dash", spec(types.UIApp{Name: "code-", Port: 8080}), false},
		{"duplicate name", spec(types.UIApp{Name: "code", Port: 8080}, types.UIApp{Name: "code", Port: 3000}), false},
		{"duplicate port", spec(types.UIApp{Name: "code", Port: 8080}, types.UIApp{Name: "web", Port: 8080}), false},
		{"zero port", spec(types.UIApp{Name: "code"}), false},
		{"port out of range", spec(types.UIApp{Name: "code", Port: 70000}), false},
		{"relative path", spec(types.UIApp{Name: "code", Port: 8080, Path: "x"}), false},
		{"protocol-relative path is an open redirect", spec(types.UIApp{Name: "code", Port: 8080, Path: "//evil.example.com/"}), false},
		{"absolute URL is not a path", spec(types.UIApp{Name: "code", Port: 8080, Path: "https://evil.example.com/"}), false},
		{"dot-dot path", spec(types.UIApp{Name: "code", Port: 8080, Path: "/../x"}), false},
		{"desktop kind", spec(types.UIApp{Name: "desk", Port: 5900, Kind: types.UIAppKindDesktop}), true},
		{"novnc needs no kind", spec(types.UIApp{Name: "novnc", Port: 6080}), true},
		{"kind is case-sensitive", spec(types.UIApp{Name: "desk", Port: 5900, Kind: "Desktop"}), false},
		{"unknown kind", spec(types.UIApp{Name: "desk", Port: 5900, Kind: "vnc"}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePolicySpec(tc.spec)
			if tc.ok && err != nil {
				t.Fatalf("want accepted, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("want rejected, got nil error")
			}
		})
	}

	for _, kind := range []string{"Desktop", "vnc"} {
		err := validatePolicySpec(spec(types.UIApp{Name: "desk", Port: 5900, Kind: kind}))
		if err == nil || !strings.Contains(err.Error(), "invalid kind") {
			t.Errorf("kind %q: err = %v, want one containing %q", kind, err, "invalid kind")
		}
	}

	over := make([]types.UIApp, 0, maxUIAppsPerPolicy+1)
	for i := range maxUIAppsPerPolicy + 1 {
		over = append(over, types.UIApp{Name: fmt.Sprintf("app%d", i), Port: 8000 + i})
	}
	if err := validatePolicySpec(spec(over...)); err == nil {
		t.Fatalf("want %d apps rejected (max %d)", len(over), maxUIAppsPerPolicy)
	}
}

// TestUIApp_PathOrRoot pins the empty-path default the gateway lands on.
func TestUIApp_PathOrRoot(t *testing.T) {
	if got := (types.UIApp{}).PathOrRoot(); got != "/" {
		t.Fatalf("empty path -> %q, want /", got)
	}
	if got := (types.UIApp{Path: "/ide"}).PathOrRoot(); got != "/ide" {
		t.Fatalf("set path -> %q", got)
	}
}

// A blank allowed_methods entry is refused at the door: it would be stored as a
// restriction that names no method.
func TestValidatePolicySpecRefusesABlankAllowedMethod(t *testing.T) {
	spec := types.RunPolicySpec{MinConfinementClass: types.CC2, AllowedMethods: []string{"GET", " "}}
	if err := validatePolicySpec(spec); err == nil || !strings.Contains(err.Error(), "allowed_methods[1]") {
		t.Errorf("err = %v, want one naming allowed_methods[1]", err)
	}
	spec.AllowedMethods = []string{"GET", "post"}
	if err := validatePolicySpec(spec); err != nil {
		t.Errorf("a named method list: %v", err)
	}
}

// An entry that is not an HTTP method token ("GET /") can never equal a request method, so it is
// refused; an extension method is still a legal token.
func TestValidatePolicySpecRefusesANonTokenAllowedMethod(t *testing.T) {
	spec := types.RunPolicySpec{MinConfinementClass: types.CC2, AllowedMethods: []string{"GET", "GET /"}}
	if err := validatePolicySpec(spec); err == nil || !strings.Contains(err.Error(), "allowed_methods[1]") {
		t.Errorf("err = %v, want one naming allowed_methods[1]", err)
	}
	spec.AllowedMethods = []string{"GET", "gte", "M-SEARCH"}
	if err := validatePolicySpec(spec); err != nil {
		t.Errorf("extension method tokens: %v", err)
	}
}

// A policy name is a bounded handle: too long, or carrying a control character, is a 400 before any store read.
func TestCreatePolicy_NameIsBounded(t *testing.T) {
	spec := `"spec":{"min_confinement_class":"CC2","first_use_approval":"always_deny"}`
	for name, nm := range map[string]string{"too long": strings.Repeat("a", maxGovernanceUnitNameLen+1), "control character": `a\u0007b`} {
		w := httptest.NewRecorder()
		(&Server{}).handleCreatePolicy(w, httptest.NewRequest(http.MethodPost, "/api/v1/policies", strings.NewReader(`{"name":"`+nm+`",`+spec+`}`)))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "name is invalid") {
			t.Errorf("%s: %d %s, want 400 name is invalid", name, w.Code, w.Body.String())
		}
	}
}
