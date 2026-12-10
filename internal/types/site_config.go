// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package types defines Wardyn's core domain vocabulary: the four nouns
// (AgentRun, RunPolicy, CredentialGrant, ApprovalRequest) plus the audit
// event shape. These types are the single source of truth shared by the
// control plane, runners, sidecars, and (on Kubernetes) the CRD layer.

package types

import (
	"slices"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
)

// The site-config family: SiteConfig and the value types its fields carry.
// Split out of types.go by seam in 0.7.2; nothing here changed meaning.

// SiteConfig is the operator-wide, admin-authored baseline every run
// inherits: a corporate upstream proxy, egress redirects (package-registry
// mirrors and any outbound URL/host/IP redirect), and default SCM hosts. One
// singleton per operator; GetSiteConfig returns the zero value
// ("unconfigured") when none has been written yet.
//
// SECURITY: secret VALUES never live here — only secret NAMES (refs) the
// broker/proxy resolve at dispatch/injection time, mirroring GrantSpec.Scope.
type SiteConfig struct {
	// Runners defaults off. PUT /site-config retains the stored value; the
	// dedicated audited runner enablement operation owns changes.
	Runners *RunnerSettings `json:"runners,omitempty"`
	// Assistant is the organisation's assistant block: which purposes are on, which model providers may
	// serve them, and what is never sent. PUT /site-config retains the stored value; PUT
	// /assistant/settings owns changes. Absent means every purpose is off.
	Assistant *AssistantSettings `json:"assistant,omitempty"`
	// UpstreamProxySecretRef names a secret holding the corporate upstream
	// proxy URL, or "" for none. UpstreamProxyURL wins if both are set (not
	// rejected, so an operator can migrate between the two).
	UpstreamProxySecretRef string `json:"upstream_proxy_secret_ref,omitempty"`
	// UpstreamProxyURL is the corporate upstream proxy URL written IN THE
	// CLEAR (http only) — topology, not a credential. MUST NOT embed
	// userinfo (validateSiteConfig rejects that).
	UpstreamProxyURL string `json:"upstream_proxy_url,omitempty"`
	// UpstreamProxyNoProxy is the upstream proxy's BYPASS list (like
	// NO_PROXY): destinations wardyn-proxy dials DIRECTLY, matched by
	// host/domain-suffix or CIDR. Exists for a private-endpoint estate whose
	// corporate forward proxy has no route to the endpoint but this sidecar
	// does: an entry is for a host the sidecar can itself resolve and reach.
	// Where the corporate proxy is the only route, leave the host off this
	// list and declare it in InternalHosts alone.
	//
	// SECURITY: a bypassed dial still hits the unconditional private/
	// reserved-IP SSRF guard (InternalHosts is the only lift) and grants no
	// policy allow. "*" is REFUSED at write time; empty (default) is
	// unchanged behavior.
	UpstreamProxyNoProxy []string `json:"upstream_proxy_no_proxy,omitempty"`
	// EgressRedirects is the operator's outbound redirect list: FROM a
	// public/upstream URL or host TO a corporate-internal replacement.
	// Ecosystem set gets the full behavior (config file + substitution +
	// token injection); Ecosystem "" is network-only (no config file).
	EgressRedirects []EgressRedirect `json:"egress_redirects,omitempty"`
	// ScmHosts are the operator's default SCM hosts (e.g. "dev.azure.com",
	// "github.example.com") the SCM Provider step / egress bundling consult.
	ScmHosts []string `json:"scm_hosts,omitempty"`
	// Integrations are the operator-configured external connections (AI
	// providers, SCM hosts, generic connections), the generalized
	// replacement the legacy fields above are migrating toward. Both are
	// read; nothing removes the legacy fields yet.
	Integrations IntegrationList `json:"integrations,omitempty"`
	// InternalHosts declares an internal hostname the proxy's unconditional
	// private/reserved-IP SSRF guard would otherwise refuse; each entry
	// LIFTS the guard for matching addresses.
	//
	// SECURITY: leave CIDRs empty unless you know the sandbox's actual
	// addresses — empty is the full liftable set, the safe default.
	// Loopback/link-local/metadata/multicast/NAT64 stay denied regardless.
	// This only lifts the SSRF builtin; policy still decides reachability.
	// Admin-only, validated against ipguard.Liftable. Empty => no lift.
	InternalHosts []InternalHost `json:"internal_hosts,omitempty"`
	// Egress is the org's egress-grading policy. A POINTER for the same
	// byte-identical-GET reason as the provider blocks. Written ONLY through
	// PUT /governance/egress-baseline (a governance write); PUT /site-config
	// carries an absent or unchanged block forward and refuses a changed one.
	Egress *SiteEgress `json:"egress,omitempty"`
	// WorkspaceProviders is the org's workspace-provider POLICY: which git
	// hosts a run may clone from, with which credential lanes, plus storage
	// ceilings. A POINTER since a value struct's omitempty is a no-op
	// (would break the byte-identical-GET claim). Nil is legacy open mode;
	// PUT /site-config's absent-key/explicit-{} makes it MDM-deliverable.
	WorkspaceProviders *WorkspaceProviders `json:"workspace_providers,omitempty"`
	// AgentProviders is the org's agent-enablement POLICY: which coding
	// agents this deployment offers, each one's model-access lane, and
	// whether that credential is shared or per-person. A POINTER for the
	// same byte-identical-GET reason as WorkspaceProviders, with the same
	// absent-key/explicit-{} write terms. Nil is legacy open mode.
	AgentProviders *AgentProviders `json:"agent_providers,omitempty"`
	// ModelProviders is the org's model-provider configuration — a POINTER
	// for the same byte-identical-GET reason. Nil keeps today's
	// lane-resolution path.
	ModelProviders *ModelProviders `json:"model_providers,omitempty"`
	// SignInHelpText and SignInHelpURL are the admin's "what to do next",
	// shown on the sign-in page for refusals a person can't clear alone.
	//
	// SECURITY: PUBLIC — the anonymous /healthz publishes both, so they must
	// never name internal systems. Text <=1,000 chars, no control chars;
	// URL is http(s) only.
	SignInHelpText string `json:"sign_in_help_text,omitempty"`
	SignInHelpURL  string `json:"sign_in_help_url,omitempty"`
	// PolicyHelp is the contact a signed-in person is shown when a deployment-wide
	// rule (no profile binds them) refuses them. A POINTER for the same
	// byte-identical-GET reason as the provider blocks.
	//
	// NOT public: unlike the sign-in help pair, /healthz never publishes it.
	// Validated by policyref.Validate at PUT; a stored value is re-validated by
	// policyref.Project on every read.
	PolicyHelp *policyref.Contact `json:"policy_help,omitempty"`
	// GovernanceMaxDepth is the longest unit path from the top (Default and every parent-less
	// unit are depth 1): 1..64. A pointer so PUT can tell its three answers apart: 0 resets
	// to the default, 16; null or absent keeps the stored value. PUT /site-config refuses a value
	// below the deepest unit path that exists.
	GovernanceMaxDepth *int `json:"governance_max_depth,omitempty"`
	// Branding is the part of the console branding (#1215) a site config can
	// carry: today only the logo, as a file wardynd reads when this document is
	// applied. A POINTER for the same byte-identical-GET reason as the provider
	// blocks; nil is "the site config says nothing about branding". Name and
	// colours stay with the Branding card (PUT /branding/settings).
	Branding *SiteBranding `json:"branding,omitempty"`
	// Components is the org's custom-component POLICY. A POINTER for the same
	// byte-identical-GET reason as the provider blocks. Nil — never set, or a
	// document stored before the block existed — is the owner-decided default:
	// no autonomy cap, env-var and file delivery allowed, no CC3 floor for
	// component credentials.
	Components *ComponentSettings `json:"components,omitempty"`
	// Recording is the organisation's recording level and whether it is a locked minimum. A POINTER
	// for the same byte-identical-GET reason as the provider blocks; nil is today's behaviour: terminal
	// sessions recorded, and a policy may choose another level.
	Recording *SiteRecording `json:"recording,omitempty"`
	// MacOSVM is the organisation's macOS VM sandbox settings. A POINTER for the same byte-identical-GET
	// reason as the provider blocks; nil, or a zero max, sets no maximum.
	MacOSVM *SiteMacOSVM `json:"macos_vm,omitempty"`
	// DesktopWatermark is whether every desktop view must show the viewer's name and the run id. A POINTER for the same
	// byte-identical-GET reason as the provider blocks; nil is not required.
	DesktopWatermark *SiteDesktopWatermark `json:"desktop_watermark,omitempty"`
	// Images is the org's image rules. Absent reads as every rule off.
	Images *SiteImages `json:"images,omitempty"`
	// Sessions is how open sessions behave while Wardyn cannot check access (#4057). A POINTER for the same
	// byte-identical-GET reason as the provider blocks; nil reads as the defaults.
	Sessions *SiteSessions `json:"sessions,omitempty"`
	// FeatureSwitches is the features block (site_features.go): the features new in 0.11, each off until an admin
	// turns it on. Read it only through internal/api's siteFeatureOn and siteFeatureSettings.
	FeatureSwitches *SiteFeatureSwitches `json:"features,omitempty"`
	// EffectiveScmHosts is READ-ONLY, SERVER-OWNED: ScmHosts minus hosts a
	// provider row claims, union enabled providers' hosts. A real field
	// (not a wrapper key) so a get|set round trip still decodes under
	// DisallowUnknownFields. PUT ignores a submitted value; never stored.
	EffectiveScmHosts []string `json:"effective_scm_hosts,omitempty"`
	// WithheldScmHosts is READ-ONLY, SERVER-OWNED, on the same terms as
	// EffectiveScmHosts: each host a DISABLED provider row claims that
	// EffectiveScmHosts therefore leaves out, with the row that withholds it, so
	// an admin is told why a host is missing rather than left to look for it.
	// Projected on read, ignored on PUT, never stored.
	WithheldScmHosts []WithheldScmHost `json:"withheld_scm_hosts,omitempty"`
	// OnboardingCompletedAt records when an operator finished (or left) the
	// Getting Started funnel on THIS INSTALL. Nil until then.
	//
	// Server-side because a localStorage flag outlived a wiped database and
	// was scoped per-origin (127.0.0.1 vs localhost disagreed).
	//
	// NOT settable via PUT /site-config — the handler ignores a submitted
	// value and carries the stored one forward; a dropped value is reported
	// as onboarding_completed_at_ignored.
	OnboardingCompletedAt *time.Time `json:"onboarding_completed_at,omitempty"`
	// OutageAllowanceMinutes is how long a run's network keeps serving while Wardyn cannot be reached (#4082): 0 for
	// the default, 60, else 60 to 1440. A policy can only shorten it (OutageControls). A pointer, as GovernanceMaxDepth
	// is, so an explicit 0 (the reset) stays on the wire: nil is absent and keeps the stored value.
	OutageAllowanceMinutes *int `json:"outage_allowance_minutes,omitempty"`
}

// OutageAllowance is the site's outage allowance in minutes as stored: 0, the default, when it is unset.
func (c SiteConfig) OutageAllowance() int {
	if c.OutageAllowanceMinutes == nil {
		return 0
	}
	return *c.OutageAllowanceMinutes
}

// SiteMacOSVM is SiteConfig.MacOSVM.
type SiteMacOSVM struct {
	// MaxBaseAgeDays refuses a macOS VM run on a Mac whose base was prepared more than this many days ago,
	// so a base gets patched. 0 or absent: no maximum. A runner that does not report its base's age is
	// refused while a maximum is set.
	MaxBaseAgeDays int `json:"max_base_age_days,omitempty"`
	// AllowBackgroundWatch lets a person watch a background macOS run's desktop, view only. A pointer
	// so an explicit false survives omitempty: absent reads allowed, only false turns it off for the
	// whole install. A governance profile can still deny it (GovernanceLimits.DenyBackgroundDesktopWatch).
	AllowBackgroundWatch *bool `json:"allow_background_watch,omitempty"`
	// AllowAttendedWindow lets a person open a keyboard-and-pointer window onto their own macOS VM run
	// from the Mac it runs on. A pointer so an explicit false survives omitempty. Unlike the watch it
	// is off when absent: only true turns it on for the whole install.
	AllowAttendedWindow *bool `json:"allow_attended_window,omitempty"`
	// AllowKeptMachines lets a person keep a macOS VM between their own interactive runs on their own Mac.
	// A pointer so an explicit false survives omitempty. Off when absent, like the window: only true turns
	// it on for the whole install, so an untouched install keeps "deleted when the run ends".
	AllowKeptMachines *bool `json:"allow_kept_machines,omitempty"`
	// KeptMachineIdleDays deletes a kept machine nobody has used for this many days. 1 to 90; 0 or absent
	// reads KeptMachineIdleDaysDefault.
	KeptMachineIdleDays int `json:"kept_machine_idle_days,omitempty"`
	// MaxKeptMachinesPerPerson caps how many machines one person keeps. 1 to 4; 0 or absent reads
	// MaxKeptMachinesPerPersonDefault.
	MaxKeptMachinesPerPerson int `json:"max_kept_machines_per_person,omitempty"`
}

// SiteDesktopWatermark is the organisation's desktop watermark rule.
type SiteDesktopWatermark struct {
	Required bool `json:"required,omitempty"`
}

// The kept-machine limits' defaults and bounds (macos_vm.kept_machine_idle_days and
// macos_vm.max_kept_machines_per_person).
const (
	KeptMachineIdleDaysDefault      = 30
	KeptMachineIdleDaysMax          = 90
	MaxKeptMachinesPerPersonDefault = 1
	MaxKeptMachinesPerPersonMax     = 4
)

// BackgroundWatchAllowed reads the switch: a nil block or an absent field is allowed.
func (m *SiteMacOSVM) BackgroundWatchAllowed() bool {
	return m == nil || m.AllowBackgroundWatch == nil || *m.AllowBackgroundWatch
}

// AttendedWindowAllowed reads the window switch: a nil block or an absent field is off.
func (m *SiteMacOSVM) AttendedWindowAllowed() bool {
	return m != nil && m.AllowAttendedWindow != nil && *m.AllowAttendedWindow
}

// KeptMachinesAllowed reads the keep switch: a nil block or an absent field is off.
func (m *SiteMacOSVM) KeptMachinesAllowed() bool {
	return m != nil && m.AllowKeptMachines != nil && *m.AllowKeptMachines
}

// KeptMachineIdleDaysOrDefault is the idle limit in days: the stored value, or the default when the block or
// the field is absent.
func (m *SiteMacOSVM) KeptMachineIdleDaysOrDefault() int {
	if m == nil || m.KeptMachineIdleDays <= 0 {
		return KeptMachineIdleDaysDefault
	}
	return m.KeptMachineIdleDays
}

// MaxKeptMachinesPerPersonOrDefault is the per-person cap: the stored value, or the default when the block or
// the field is absent.
func (m *SiteMacOSVM) MaxKeptMachinesPerPersonOrDefault() int {
	if m == nil || m.MaxKeptMachinesPerPerson <= 0 {
		return MaxKeptMachinesPerPersonDefault
	}
	return m.MaxKeptMachinesPerPerson
}

// SiteEgress is SiteConfig.Egress.
type SiteEgress struct {
	// BaselineHosts are exact hostnames the composer grades as baseline egress,
	// beside its built-in public set: an allowlist holding only these is not
	// graded OPEN, and an api_key to one does not raise the CC3 floor.
	//
	// SECURITY: this LOWERS the egress grade and the confinement floor, so it is
	// a governance write — security operators only, held for a second human where
	// WARDYN_GOVERNANCE_SECOND_HUMAN is on, audited with the before/after sets,
	// like the InternalHost.Baseline marks it shares one writer with.
	// Exact lowercase hostnames only: no wildcard, scheme, port or IP. It grades;
	// it never allows — a host must still pass allowed_domains.
	BaselineHosts []string `json:"baseline_hosts,omitempty"`
	// TLS is the organisation's egress TLS policy; nil is the default (report).
	TLS *SiteEgressTLS `json:"tls,omitempty"`
}

// SiteEgressTLS is SiteEgress.TLS.
type SiteEgressTLS struct {
	// PostQuantum is egress.tls.post_quantum: report (the default; stored as empty) records each egress
	// leg's key-exchange group; require makes every run's proxy, and each of its MCP sandboxes' proxies,
	// refuse an origin it cannot see negotiate a hybrid post-quantum group, which leaves only the hosts the
	// proxy terminates reachable over CONNECT.
	// A governance write, like BaselineHosts: lifting it lowers what the proxy refuses.
	PostQuantum string `json:"post_quantum,omitempty"`
}

// EgressPostQuantum is sc's egress.tls.post_quantum: "require" only when the stored value is exactly require,
// else "" (the default, report). It is the one reader every gate calls, so a stray stored value is never read as require.
func (sc SiteConfig) EgressPostQuantum() string {
	if sc.Egress == nil || sc.Egress.TLS == nil {
		return ""
	}
	if sc.Egress.TLS.PostQuantum != "require" {
		return ""
	}
	return "require"
}

// SiteBranding is SiteConfig.Branding. LogoPath is an absolute path on the
// wardynd host to an SVG or PNG file; it is read, checked as a console upload
// is, and stored as the branding logo at every apply. Naming it makes the file
// the logo's owner: the console offers no Remove logo while it is set. Taking
// it out of the document (and applying) removes the logo it delivered.
type SiteBranding struct {
	LogoPath string `json:"logo_path,omitempty"`
}

// SiteImages is SiteConfig.Images.
type SiteImages struct {
	// RequireDigest refuses a member's run whose image is not pinned by digest
	// (image@sha256:<digest>), whatever the image grants say: a grant names what an
	// admin approved, and only a digest makes that what runs. Off by default.
	// Operators are not bound by it (their runs are marked in the audit row).
	RequireDigest bool `json:"require_digest,omitempty"`
	// Admission is signature admission for member-chosen images (SiteImageAdmission). Absent reads off.
	Admission *SiteImageAdmission `json:"admission,omitempty"`
}

// ComponentSettings is SiteConfig.Components. Every field's zero value is the
// owner-decided default, so an absent block and an all-zero one mean the same
// thing (PUT /site-config stores the latter as the former).
type ComponentSettings struct {
	// RequireVaultForCredentials restores the CC3 confinement floor for a
	// component's header credential to a non-baseline host, org and person rows
	// alike. False (default) lifts the floor for component-authored grants only.
	RequireVaultForCredentials bool `json:"require_vault_for_credentials,omitempty"`
	// DenyResidentDelivery refuses env-var and file delivery DEPLOYMENT-WIDE,
	// for org and person rows alike; header delivery keeps working.
	DenyResidentDelivery bool `json:"deny_resident_delivery,omitempty"`
	// AutonomyCap caps a run carrying a SELF-DEFINED component, with or without
	// a governance profile: "" no cap (default), "L1" holds tool calls, "L0"
	// refuses unattended runs. No other value is accepted: the cap only tightens.
	AutonomyCap AutonomyLevel `json:"autonomy_cap,omitempty"`
	// LocalMCPServers is the organisation's Local MCP servers setting: "off" refuses an MCP server that
	// starts from a command; "on", "" and an absent key read on. A pointer, so a write that leaves the key
	// out keeps the stored value.
	LocalMCPServers *LocalMCPSetting `json:"local_mcp_servers,omitempty"`
}

// LocalMCPSetting is ComponentSettings.LocalMCPServers.
type LocalMCPSetting string

// The Local MCP servers values.
const (
	LocalMCPOff LocalMCPSetting = "off"
	LocalMCPOn  LocalMCPSetting = "on"
)

// InternalHost is one SiteConfig.InternalHosts entry — see that field's doc.
type InternalHost struct {
	// HostSuffix matches a request host by label suffix: itself, or any host
	// ending in "."+HostSuffix (never a mid-label substring match).
	HostSuffix string `json:"host_suffix"`
	// CIDRs scopes the lift to these ranges only, each inside RFC1918,
	// fc00::/7, or 100.64.0.0/10 (ipguard.Liftable) — never loopback/
	// link-local/metadata/multicast/NAT64. Empty lifts the full Liftable set.
	CIDRs []string `json:"cidrs,omitempty"`
	// Baseline grades this entry's own host as baseline egress, the exact host
	// only and never a subdomain of it, as SiteEgress.BaselineHosts does. Default false, so declaring an
	// internal host never changes a grade unless the operator says so. Set only
	// through PUT /governance/egress-baseline (or the boot seed on an empty
	// document): PUT /site-config refuses a changed set of marks.
	Baseline bool `json:"baseline,omitempty"`
}

// EgressRedirect is one outbound redirect: requests to From are substituted
// to To (From's host dropped from egress, To's host allowed), with an
// optional token injected proxy-side for To's host. From/To share one
// validation discipline — keep any future change
// there in sync, since hostrules.EmitArtifactConfig relies on it for raw
// string interpolation into .npmrc/settings.xml/etc.
type EgressRedirect struct {
	// From is the public/upstream URL or host being redirected away from.
	From string `json:"from"`
	// To is the corporate-internal URL or host every matching run's egress
	// substitutes to; for an Ecosystem row it's also emitted into that
	// ecosystem's config file.
	To string `json:"to"`
	// TokenSecretRef optionally names a secret injected proxy-side as a
	// Bearer token for To's host (the sandbox never holds it). Mutually
	// exclusive with TokenIntegrationRef.
	TokenSecretRef string `json:"token_secret_ref,omitempty"`
	// TokenIntegrationRef optionally names an Integration
	// (SiteConfig.Integrations[i].ID) to take this redirect's token FROM
	// instead of a bare secret. The redirect points AT the integration
	// rather than restating its secret, inheriting its Header/Format so a
	// feed authenticating with something other than "Authorization: Bearer"
	// finally can. Naming nothing, a disabled row, or one with no header
	// credential degrades to redirect-without-token.
	TokenIntegrationRef string `json:"token_integration_ref,omitempty"`
	// Ecosystem, when set, is one of six package-manager ecosystems
	// ("npm"|"pip"|"cargo"|"maven"|"go"|"nuget") this redirect ALSO emits a
	// config file for. Empty means NETWORK-ONLY: no config file is emitted.
	Ecosystem string `json:"ecosystem,omitempty"`
	// GoChecksumDBOff, on a go row only, turns Go checksum-database verification off for runs
	// (GOSUMDB=off). Left false, the checksum database is reached through this mirror's /sumdb/ path,
	// so a mirror that does not proxy it breaks module fetches until this is set. Shown as a warning in
	// setup status and recorded in site_config.write.
	GoChecksumDBOff bool `json:"go_checksum_db_off,omitempty"`
}

// WithheldScmHost is one entry of SiteConfig.WithheldScmHosts: a host kept out
// of the effective set because the named provider row is turned off. The row is
// named the way a refused clone names it, by kind and id.
type WithheldScmHost struct {
	Host         string          `json:"host"`
	ProviderID   string          `json:"provider_id"`
	ProviderKind GitProviderKind `json:"provider_kind"`
}

// RunnerSettings controls admission to runner routes. Nil and false both deny.
type RunnerSettings struct {
	Enabled bool `json:"enabled"`
	// RequireManagedDevice refuses a new local run on a runner whose trust class is personal, so only a
	// runner a security operator marked managed_device (or an organisation's cluster runner) takes one.
	// Default off: an existing install keeps placing on personal runners until an admin turns this on.
	// Runs already in flight are untouched. It is set only by PUT /runners/settings, never PUT /site-config.
	// Always on the wire, false included, so GET /runners/settings states it when it is off.
	RequireManagedDevice bool `json:"require_managed_device"`
	// MDMDeviceCAPEM is the organisation's MDM CA bundle (PEM, CA certificates only). It must hold the CA that
	// issues the device certificates and signs the CRL. When set, a macOS sandbox needs a device certificate
	// that chains to it and is not on MDMDeviceCRLURL's current CRL. Empty: no certificate check (the v0.10.2
	// behaviour). Set only by PUT /runners/settings; not sent to runners.
	MDMDeviceCAPEM string `json:"mdm_device_ca_pem,omitempty"`
	// MDMDeviceCRLURL is where the control plane fetches that CA's full CRL (https recommended; http works,
	// since the CRL is signature-checked). Required exactly when MDMDeviceCAPEM is set.
	MDMDeviceCRLURL string `json:"mdm_device_crl_url,omitempty"`
	// MDMDeviceCRLURLs are further CRL URLs, for a bundle that holds more than one issuing CA: list each CA's CRL
	// here or in MDMDeviceCRLURL. A list is matched to its CA by its signature, so a URL may also be a second copy
	// of one CA's CRL. At most 7, each checked like MDMDeviceCRLURL, and only with a CA set. Omitted when none.
	MDMDeviceCRLURLs []string `json:"mdm_device_crl_urls,omitempty"`
	// MDMDeviceCertRequired refuses a macOS sandbox, at placement and at each renewal or recovery of its run token,
	// while no MDM device CA is set, so the device-certificate check is never skipped. Default off. Turning it on, or
	// clearing the CA while it is on, is refused. Set only by PUT /runners/settings. Omitted when off.
	MDMDeviceCertRequired bool `json:"mdm_device_cert_required,omitempty"`
	// MDMDeviceCertMatch narrows which device certificates from the CA pass. Nil: any that chains to it. Set only
	// by PUT /runners/settings, and only with a CA set. Omitted when unset.
	MDMDeviceCertMatch *MDMDeviceCertMatch `json:"mdm_device_cert_match,omitempty"`
	// MachineKindDenials refuses a new local run of a machine kind on runners of a trust class (#2950).
	// Deny-only, so it only narrows; a macOS VM needs a managed_device runner whatever it says. Set only
	// by PUT /runners/settings, never PUT /site-config. Always on the wire, [] when none.
	MachineKindDenials []MachineKindDenial `json:"machine_kind_denials"`
}

// MDMDeviceCertMatch is RunnerSettings.MDMDeviceCertMatch, checked on a device certificate once its chain to the
// MDM CA verifies and before its revocation. A part left empty or false checks nothing. Names match exactly, case
// included.
type MDMDeviceCertMatch struct {
	// ClientAuthRequired requires the certificate to list the client-auth extended key usage itself. Without it,
	// one with no extended key usage also passes.
	ClientAuthRequired bool `json:"client_auth_required,omitempty"`
	// SubjectO, when set, requires one of the certificate's subject organisation (O) values to be in it.
	SubjectO []string `json:"subject_o,omitempty"`
	// SubjectOU, when set, requires one of its subject organisational unit (OU) values to be in it.
	SubjectOU []string `json:"subject_ou,omitempty"`
}

// IsZero is whether m checks nothing.
func (m *MDMDeviceCertMatch) IsZero() bool {
	return m == nil || (!m.ClientAuthRequired && len(m.SubjectO) == 0 && len(m.SubjectOU) == 0)
}

// Clone is a copy of m that shares no list with it; nil for nil.
func (m *MDMDeviceCertMatch) Clone() *MDMDeviceCertMatch {
	if m == nil {
		return nil
	}
	return &MDMDeviceCertMatch{ClientAuthRequired: m.ClientAuthRequired, SubjectO: slices.Clone(m.SubjectO), SubjectOU: slices.Clone(m.SubjectOU)}
}

// SiteSessions is SiteConfig.Sessions.
type SiteSessions struct {
	// UnconfirmedBudgetSec is how long an open terminal, desktop, window, app or SSH connection keeps going, asking
	// again every few seconds, while no check of the person's access gets an answer: 0 to SessionBudgetMaxSec. 0 ends
	// it at the first check that gets none. A pointer so 0 survives omitempty: absent reads SessionBudgetDefaultSec.
	UnconfirmedBudgetSec *int `json:"unconfirmed_budget_s,omitempty"`
}

// SessionBudgetDefaultSec and SessionBudgetMaxSec are UnconfirmedBudgetSec's default and its largest value.
const (
	SessionBudgetDefaultSec = 30
	SessionBudgetMaxSec     = 120
)

// UnconfirmedBudget is the budget s sets: the default when s or its field is nil.
func (s *SiteSessions) UnconfirmedBudget() time.Duration {
	if s == nil || s.UnconfirmedBudgetSec == nil {
		return SessionBudgetDefaultSec * time.Second
	}
	return time.Duration(*s.UnconfirmedBudgetSec) * time.Second
}
