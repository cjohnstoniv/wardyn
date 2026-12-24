// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/identity/embedded"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// bootFlags holds every wardynd CLI flag / env pair, resolved by parseBootFlags.
// Extracted from run() so the boot sequence reads as phases instead of a single
// god-function; the flag semantics are unchanged and each usage string is still
// the single source of truth for its knob.
type bootFlags struct {
	dsn                  *string
	migrateDSN           *string
	migrateTimeout       *time.Duration
	listen               *string
	tlsCert              *string
	tlsKey               *string
	tlsTerminated        *bool
	allowPlaintextListen *bool
	adminToken           *string
	localMode            *bool
	localOperator        *string
	localTrustFwd        *bool
	localTrustedPeers    *string
	// allowLocalModeWithOIDC is the escape hatch (see validateOperatorPosture's
	// allowOIDCNoOperatorList for the sibling pattern) for the refusal in
	// resolveLocalMode: an explicit -local-mode alongside a configured
	// -oidc-issuer is refused by default, because humanOrAdminAuth branches on
	// LocalMode FIRST and bypasses OIDC entirely without ever consulting it
	// (bug-rbac-1) — a configured SSO deployment must not silently lose its
	// RBAC to one stray env var.
	allowLocalModeWithOIDC *bool
	// allowUISharedOrigin is WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN, the hatch for
	// validateUISandboxSharedOrigin: with SSO configured, the UI-sandbox gateway boots
	// without a per-run origin template only when it is set.
	allowUISharedOrigin *bool
	// MEMBER-MODE DESKTOP (W-MEMB, docs/design/member-role-desktop.md). memberMode
	// asserts the topology in which the human at the keyboard is a MEMBER and the
	// operator authority lives elsewhere (an org IdP / MDM): it refuses to start
	// unless that is actually true. The four member*Roots knobs bound what a
	// member may bind into a sandbox from their own machine — parsed by
	// runner.ParseUserMountPolicy, which fails boot closed on a malformed value
	// and returns the O4 posture warnings.
	memberMode          *bool
	memberRoots         *string
	memberRootsMap      *string
	memberWritableRoots *string
	memberWritableDeny  *string
	// HYBRID BOOT (issue #100, docs/design/0.8/PLAN.md). orgURL is the org
	// control plane a managed laptop belongs to — the missing half of
	// member-mode desktop, which asserts the human is a member but never said
	// WHICH org. Unset (the default) means no hybrid posture at all, and
	// validateHybridPosture (boot_posture.go) is a no-op. orgEnrolToken is
	// meaningless without it.
	orgURL         *string
	runnerOrgURL   *string
	runnerPerAddr  *int
	trustedProxies *string
	// orgEnrolToken is WARDYN_ORG_ENROLMENT_TOKEN — a secret, so never logged
	// and never echoed in a boot refusal.
	orgEnrolToken *string
	// scimToken and scimTokenNext are WARDYN_SCIM_TOKEN and WARDYN_SCIM_TOKEN_NEXT, secrets with
	// _FILE twins: the bearers the SCIM Users routes accept. Both empty (the default) mounts no
	// SCIM route. scimConfig (boot_scim.go) is the refusal list.
	scimToken, scimTokenNext *string
	// scimPurgeAfter is WARDYN_SCIM_PURGE_AFTER, scimLeaverWorkspaces WARDYN_SCIM_LEAVER_WORKSPACES:
	// what a purge does after SCIM suspends a person. Read only when a SCIM token is set.
	scimPurgeAfter       *time.Duration
	scimLeaverWorkspaces *string
	// portalInternalHosts is WARDYN_PORTAL_INTERNAL_ISSUER_HOSTS, comma-separated host[:port]: the only hosts
	// an issuer portal's internal_issuer may name, and the only ones its fetches may dial at a private
	// address. portalInternalCAFile is WARDYN_PORTAL_INTERNAL_ISSUER_CA_FILE, a PEM bundle trusted for those
	// hosts and no others. See portalIssuerOptions (boot_portal.go).
	portalInternalHosts, portalInternalCAFile *string
	// portalProxiedIssuerCAFile is WARDYN_PORTAL_PROXIED_ISSUER_CA_FILE, the only roots an issuer portal's
	// issuer is trusted under when its fetches go through the daemon proxy. See portalProxiedIssuerRoots.
	portalProxiedIssuerCAFile *string
	// userDriveHostRoots is the SAME class of knob one level up: where an ADMIN
	// may point a host_path user drive, whose per-person subdirectories Wardyn
	// then binds into OTHER PEOPLE's sandboxes. Parsed by
	// runner.ParseUserDriveHostRoots — same CSV shape, same refuse-boot on a
	// malformed entry, same WARN on a root so wide it bounds nothing — and
	// unset means no host_path drive may be authored at all.
	userDriveHostRoots *string
	// ssoOnly is WARDYN_SSO_ONLY (flag -sso-only): the operator's declaration
	// that SSO is the ONLY way into this console. validateSSOOnlyPosture
	// (boot_posture.go) enforces the precondition — OIDC configured, and the
	// admin token / local mode / member mode / no-operator-list override all
	// absent — before this ever reaches api.Config.SSOOnly, which /healthz
	// publishes as sso_only so the sign-in screen stops offering a form that
	// cannot work.
	ssoOnly   *bool
	uiDir     *string
	basePath  *string
	runnerSel *string
	// governAdminRuns is WARDYN_GOVERN_ADMIN_RUNS (flag -govern-admin-runs):
	// govern every run an SSO admin or an admin-role personal token launches.
	// The admin token and local mode stay break-glass (api.Server.runUngoverned).
	governAdminRuns *bool
	// governAdminRunsExempt is WARDYN_GOVERN_ADMIN_RUNS_EXEMPT: the lanes left
	// ungoverned under the switch. The only value is "recording".
	governAdminRunsExempt *string
	// egressPortRule is WARDYN_EGRESS_PORT_RULE (boot_egress.go).
	egressPortRule     *string
	desktopSignins     *string // WARDYN_DESKTOP_SIGNINS (boot_desktop_signins.go).
	browserLockdown    *string // WARDYN_BROWSER_LOCKDOWN (boot_browser_lockdown.go).
	browserPolicyFile  *string // WARDYN_BROWSER_POLICY_FILE (boot_browser_lockdown.go).
	browserPolicy      []byte  // the rendered policy, set by exitOnBadBrowserLockdown; nil when off
	startAfterReadback *string // WARDYN_START_AFTER_READBACK (boot_start_after_readback.go).
	runUsage           *string // WARDYN_RUN_USAGE (boot_run_usage.go).
	// runnerTargetOverride is WARDYN_RUNNER_TARGET, and it is a TEST-HARNESS
	// knob: the substrate name STORED objects validate against while -runner is
	// "none". A runner-less daemon resolves the target "none", which no drive
	// backend can name (types.DriveBackend.RunnerTarget answers "docker" or
	// "k8s"), so types.ValidateUserDrive refuses EVERY backend and the
	// Playwright backend (scripts/e2e-backend.sh) cannot register a drive by any
	// route. It moves the REGISTRATION boundary only: the runner is still nil,
	// so nothing is dispatched and every run still stays PENDING. Ignored
	// whenever a runner IS configured — there the resolved substrate's own name
	// is the only truthful target. Unknown value = boot refusal, not a guess.
	runnerTargetOverride *string
	identitySel          *string
	secretStoreSel       *string
	recordingSel         *string
	execOutputTail       *bool
	execOutputTailTTL    *time.Duration
	runOutputTailBytes   *int
	runOutputPersist     *bool
	runOutputRetention   *int
	confinementMap       *string
	trustDomain          *string
	controlURL           *string
	// internalListen is the proxy-facing TLS listener (internal_tls.go); it
	// runs whenever controlURL is https.
	internalListen *string
	policyPath     *string
	// internalMTLS is WARDYN_INTERNAL_MTLS: the internal listener also asks each run's proxy for its run
	// certificate, which internalAuth then requires (internal_mtls.go). Off by default.
	internalMTLS *bool
	// siteConfigSeedFile is WARDYN_SITE_CONFIG_SEED_FILE: a PATH to the network
	// settings restored into an empty site config at boot (api.LoadSiteConfigSeed).
	siteConfigSeedFile *string
	// trustedCAFile is WARDYN_TRUSTED_CA_FILE (see trusted_ca.go): a PATH to a
	// PEM bundle of additional roots a corporate TLS-inspecting middlebox signs
	// with. Same shape as policyPath above (a path read once at boot, not a
	// value) — precedent WARDYN_DEFAULT_POLICY. Empty = unset = every outbound
	// TLS client in this process trusts exactly the system roots, as today.
	trustedCAFile *string
	// refuseWritableCA is WARDYN_TRUSTED_CA_REFUSE_WRITABLE: refuse boot, rather than warn,
	// when that bundle is group- or world-writable (readTrustedCAFile).
	refuseWritableCA *bool
	// daemonProxyURL / daemonNoProxy / daemonProxyAlways are WARDYN_DAEMON_PROXY_URL / _NO_PROXY /
	// _ALWAYS (see daemon_proxy.go): a forward proxy for wardynd's OWN outbound HTTP calls (OIDC
	// discovery/JWKS, audit webhooks, GitHub App minting, AWS SSO CreateToken renewal, Entra sync) —
	// the supported replacement for setting HTTPS_PROXY on wardynd, which stays unsupported (Go's
	// net/http would also re-point the Kubernetes client and every http.ProxyFromEnvironment reader
	// process-wide); _ALWAYS names the hosts a service grant's token request sends through it even
	// past the bypass list. Same posture class as trustedCAFile above: control-plane-authored only,
	// never a SiteConfig field. Empty daemonProxyURL = the shared http.DefaultTransport is untouched.
	daemonProxyURL    *string
	daemonNoProxy     *string
	daemonProxyAlways *string
	// daemonProxySecretFile is WARDYN_DAEMON_PROXY_SECRET (see
	// installDaemonProxySecret, daemon_proxy.go): a PATH to a file holding one
	// proxy URL that MAY embed user:pass@ — the credentialed form
	// daemonProxyURL above refuses. Same shape as trustedCAFile: a path read
	// once at boot, control-plane-authored only. Mutually exclusive with
	// daemonProxyURL (bootDaemonProxy refuses boot if both are set).
	daemonProxySecretFile *string
	// cliArtifactBase is WARDYN_CLI_ARTIFACT_BASE (see
	// internal/api/cli_artifact_base.go): the operator's internal mirror of the
	// release assets, published on /healthz. Empty (default) = none.
	cliArtifactBase *string
	// orgCAFingerprints is WARDYN_ORG_CA_FINGERPRINTS (see
	// internal/api/org_ca_fingerprints.go): published on /healthz for
	// `wardyn ca add` to be compared against. Empty (default) = none.
	orgCAFingerprints *string
	// demoVideoBaseURL is WARDYN_DEMO_VIDEO_BASE_URL (see
	// internal/api/llm_gateway.go's ValidateDemoVideoBaseURL): an
	// operator-run mirror re-pointing the Getting Started demo episodes for
	// an air-gapped deployment, where github.com is unreachable. Empty
	// (default) = the two hardcoded GitHub hosts, byte-identical to today.
	// Same posture class as anthropicBaseURL/openaiBaseURL above —
	// control-plane-authored, never a SiteConfig field, never
	// agent-reachable.
	demoVideoBaseURL *string
	ageKey           *string
	platformKeyFile  *string
	proxyImage       *string
	proxyImageAMD64  *string
	proxyImageARM64  *string
	driveProbeImage  *string

	recordingDir       *string
	recordingRetention *int
	auditSinks         *string
	approvalNotify     *string
	auditSpool         *string
	auditSource        *string
	// runHistoryRetention is WARDYN_RUN_HISTORY_RETENTION_DAYS (0 = keep forever); see run_retention.go.
	runHistoryRetention *int
	// auditSeal is WARDYN_AUDIT_SEAL (off|fields|full): whether personal audit fields are stored sealed under the person's own key.
	auditSeal *string
	// auditStrict is WARDYN_AUDIT_STRICT: a covered change is refused if its audit intent row cannot be written first.
	auditStrict *bool

	// auditRetentionDays is WARDYN_AUDIT_RETENTION_DAYS (0 = keep forever): the audit log's retention window,
	// persisted in audit_partition_meta at boot through audit_retention_set_policy. A decrease, 0 to any
	// finite value included, takes effect 30 days after the boot that first saw it. auditRetentionAutodrop
	// is WARDYN_AUDIT_RETENTION_AUTODROP: the leader sweeper drops eligible oldest partitions itself,
	// unattested. See audit_retention.go.
	auditRetentionDays     *int
	auditRetentionAutodrop *bool

	oidcIssuer      *string
	oidcInternalIss *string
	// oidcInternalIssPlain is the one opt-out of the plaintext internal issuer refusal: "mesh".
	oidcInternalIssPlain *string
	oidcClientID         *string
	oidcClientSecret     *string
	oidcRedirectURL      *string
	oidcEmailDomains     *string
	// oidcRequireEmailVerified feeds oidc.Config.RequireEmailVerified
	// (WARDYN_OIDC_REQUIRE_EMAIL_VERIFIED, default false): the email_verified
	// gate without a domain allowlist.
	oidcRequireEmailVerified *bool
	// oidcExtraScopes feeds oidc.Config.ExtraScopes (WARDYN_OIDC_EXTRA_SCOPES,
	// CSV, default empty): scopes appended to the fixed authorization request,
	// validated against the provider's discovery scopes_supported at boot.
	oidcExtraScopes *string
	// oidcOperatorEmails is the minimal member/admin role gate's allowlist
	// (api.Config.OperatorEmails). Empty = every authenticated human is an
	// operator, i.e. exactly the pre-existing behavior — which is REFUSED at boot
	// when OIDC is configured unless allowOIDCNoOperatorList overrides it (see
	// validateOperatorPosture).
	oidcOperatorEmails      *string
	allowOIDCNoOperatorList *bool
	// oidcRoleMap / oidcDefaultRole feed oidc.Config.RoleMap / DefaultRole (the
	// admin/member role gate the derivation layer computes — see
	// internal/auth/oidc's deriveRole). Both empty means claim-based
	// derivation is off: oidcOperatorEmails alone then splits admin (listed)
	// from user, and with that list empty too every signed-in human keeps
	// role "admin". Parsed and validated in buildOptionalFeatures (bad role
	// value in either fails boot closed).
	oidcRoleMap     *string
	oidcDefaultRole *string
	// oidcAllowEmailMappings feeds api.Config.AllowEmailMappings — it gates a
	// CONSOLE write (POST /access/mappings refusing an email-shaped value),
	// not a boot-time derivation input, so unlike oidcRoleMap/oidcDefaultRole
	// above it belongs on api.Config rather than oidc.Config. Default false:
	// an SSO/Entra deployment's default posture steers admins to App
	// Role/group keys, which env WARDYN_OIDC_ROLE_MAP email keys were never
	// gated on (legacy, still boot-warned separately).
	oidcAllowEmailMappings *bool
	// Three tightenings, each default on; api.Config takes their inverse
	// (unverifiedEmailGrants, unitPutCreates, hostPortGrantsMatch).
	capabilityGrantsVerifiedEmail *bool
	governanceUnitPutExistingOnly *bool
	egressHostPortGrantsInert     *bool

	// Directory autocomplete (§I / PF-29), strictly OPT-IN. dirProvider empty is
	// the whole feature off: no connector, no Graph reach, every "who" field
	// stays free text. The other three are the DEDICATED app-registration
	// override; unset, the credentials are derived from the OIDC ones above
	// (tenant from the issuer), which is why the common case is one variable.
	// resolveDirectoryConfig (boot_posture.go) resolves the pair and REFUSES
	// boot when neither source can do client credentials — the connector itself
	// can only 503 lazily at first search, which is not a refusal.
	dirProvider *string
	dirTenant   *string
	dirClientID *string
	dirSecret   *string

	autoStopInterval *time.Duration

	approvalExpiryInterval *time.Duration
	approvalExpiryAfter    *time.Duration
	endedRunGrace          *time.Duration
	auditCoalesceWindow    *time.Duration
	// auditCheckpointInterval is how often wardynd signs a checkpoint over new audit rows (audit_checkpoint.go).
	auditCheckpointInterval *time.Duration
	// auditRequireHybrid writes no Ed25519-only audit checkpoint (audit_checkpoint.go); refused at boot in FIPS mode.
	auditRequireHybrid *bool

	envbuild     *bool
	envbuildImg  *string
	envbuildRepo *string

	agentImagesJSON    *string
	scanAIAdvisor      *bool
	requireOpSetEgress *bool
	gitPATBroker       *string
	// gitPATBrokerOffRefused extends the member-run refusal of a resident PAT
	// (broker off) to operators' runs: the staged retirement of `off` (on by
	// default since 0.11.0).
	gitPATBrokerOffRefused *bool
	// multiAgentTasks lets a background agent task run several agents side by side
	// (off by default in 0.10.0).
	multiAgentTasks *bool
	// pushHoldRemovals holds a push that removes a require_review_paths file from a
	// branch it updates, on GitHub and Azure DevOps (on by default).
	pushHoldRemovals *bool
	// proxyResponseScrub has every run's proxy replace a value it injected when a
	// relayed response echoes it back (on by default since 0.11.0).
	proxyResponseScrub *bool
	// sandboxJavaTrust gives a sandbox's JVMs a trust store holding the run's CA, through JAVA_TOOL_OPTIONS (on by default since 0.11.0).
	sandboxJavaTrust *bool
	// pushHoldCanonicalRepos keys a held git_pat push to github.com on one
	// spelling of its repository (off by default in 0.10.0).
	pushHoldCanonicalRepos *bool
	// attachLocal lets a person's CLI attach to their run on their own runner's computer (on by
	// default; only "on" enables it, so any other value is off).
	attachLocal *string
	// envSecretPlaceholders / fileSecretPlaceholders keep a host-bound env or
	// file secret's value at the proxy (on by default since 0.11.0).
	envSecretPlaceholders  *bool
	fileSecretPlaceholders *bool
	// runnerSecretPlaceholders keeps a runner_resident env or file secret's
	// value at the organisation (on by default since 0.11.0).
	runnerSecretPlaceholders *bool
	// ignoreVMBoundary stops a VM run's own boundary meeting a confinement class, for every run.
	ignoreVMBoundary *bool

	// awsSSOEndpointOverride / allowTestEndpoints are the TEST hatch that makes
	// "a member signs in on Kubernetes and their Bedrock run gets per-user
	// credentials" provable without a real AWS tenant: one URL re-points BOTH
	// AWS IAM Identity Center services (see api.Config.AWSSSOEndpointOverride
	// for the five derivations it moves). Refused unless allowTestEndpoints is
	// explicitly true — the same two-deliberate-acts shape as
	// allowLocalModeWithOIDC, and for the same reason.
	awsSSOEndpointOverride *string
	// awsSSOProxyInject was the PHASE B kill switch; its `off` (the token written
	// into the sandbox) is retired and refused by refuseAWSSSOProxyInjectOff. A
	// STRING, not a bool flag, so an unrecognised value still takes the default.
	awsSSOProxyInject *string
	// awsSigV4AtProxy is AWS re-signing at the proxy, on by default since 0.11.0
	// (api.ResolveAWSSigV4AtProxy): only off, false, 0 or no turns it off.
	awsSigV4AtProxy *string
	// awsSigV4Required is WARDYN_AWS_SIGV4_REQUIRED, the placements whose AWS lanes must be re-signed at the
	// proxy (api.ParseAWSSigV4Required, resolveAWSSigV4Required).
	awsSigV4Required *string
	// awsSignIn is WARDYN_AWS_SIGNIN, where an AWS sign-in runs: server (in wardynd) or sandbox
	// (api.ResolveAWSSignIn, resolveAWSSignIn).
	awsSignIn          *string
	allowTestEndpoints *bool
	// ssoRefresh is the AWS SSO renewal tuning, validated at boot.
	ssoRefresh awsSSORefreshFlags

	// harnessLoginCPUMillis/harnessLoginMemoryMiB (#1100) size the sign-in
	// sandbox itself — see api.Config.HarnessLoginCPUMillis/HarnessLoginMemoryMiB.
	harnessLoginCPUMillis *int
	harnessLoginMemoryMiB *int

	// sandboxDefault*/proxy* size the default sandbox and the wardyn-proxy sidecar: see runner.SetDefaultLimits/SetProxyLimits.
	sandboxDefaultCPUMillis *int
	sandboxDefaultMemoryMiB *int
	proxyCPUMillis          *int
	proxyMemoryMiB          *int
	// sandboxRequestRatio is a string so "unset" and an explicit 0 differ: see parseRequestRatio.
	sandboxRequestRatio *string

	proxyURL *string

	printGroundtruthToken *bool
	genAgeKey             *bool
	// rotateAgeKey is the one knob in this struct with NO WARDYN_* env pair, on
	// purpose: it is a destructive maintenance mode that rewraps every
	// stored secret, so it must be an explicit act on a command line. Its
	// early-exit siblings above are print-and-quit and harmless if an env var
	// turns them on; a stray WARDYN_ROTATE_AGE_KEY left in a compose .env would
	// rotate the store on EVERY boot. See rotateAgeKeyMode (rekey.go).
	rotateAgeKey *string
	// rotateGatewayIdentityKey is `wardynd -rotate-gateway-identity-key`
	// (rotate_gateway_identity_key.go), rotateAuditReceiptKey is
	// `wardynd -rotate-audit-receipt-key` (rotate_audit_receipt_key.go), and
	// retirePrevious either one's recovery from a stolen key. Destructive like
	// rotateAgeKey, and like it they have NO env pair: an explicit act on a
	// command line, never on every boot.
	rotateGatewayIdentityKey *bool
	rotateAuditReceiptKey    *bool
	retirePrevious           *bool
	// migrateSecrets, migrateTo and reconcile are the store-mode maintenance
	// modes (migrate_secrets.go); like rotateAgeKey they have NO env pair.
	migrateSecrets *bool
	migrateTo      *string
	reconcile      *bool
	// migrateOnly is `wardynd -migrate-only` (migrate_only.go): no env pair, like
	// the other modes, so a stray variable cannot turn every boot into a migration run.
	migrateOnly *bool
	// auditSplitLegacy is `wardynd -audit-split-legacy` (audit_split_legacy.go): no env pair, for the same reason.
	auditSplitLegacy *bool
	// rewrap is `wardynd -rewrap` (rewrap.go): no env pair, like the above.
	rewrap *bool
	// rewrapRetirePlatformKey is `wardynd -rewrap -rewrap-retire-platform-key`:
	// no env pair either.
	rewrapRetirePlatformKey *bool
	// rewrapAdoptBootKeys is `wardynd -rewrap -rewrap-adopt-boot-keys`: no
	// env pair either, so a stray variable cannot arm an adoption.
	rewrapAdoptBootKeys *bool
	// rewrapPrincipalKeys is `wardynd -rewrap-principal-keys` (rewrap_principal_keys.go):
	// no env pair, like -rewrap.
	rewrapPrincipalKeys *bool
	// recoveryInventory, recoveryManifest, recoveryVerify and recoveryRehearse are the recovery-set verbs
	// (recovery_inventory.go, recovery_manifest.go), and recoverySet is the set directory they
	// work on. No env pair, like the modes above.
	recoveryInventory, recoveryManifest, recoveryVerify, recoveryRehearse *bool
	recoverySet                                                           *string
	// vault configures the Vault KV v2 external store, azure the Azure Key
	// Vault one (secret_store.go).
	vault vaultFlags
	azure azureFlags

	hostCapacity hostCapacityFlags

	preflightRatePerMin     *int
	policyPreviewRatePerMin *int

	// ha is WARDYN_HA, the runtime half of the chart's ha.enabled: it skips the
	// single-instance boot lock (claimSingleInstance) and is refused unless the
	// runner is Kubernetes and the recording store is pg or off
	// (validateHAPosture). It has an env pair because the chart sets it there.
	ha *bool
	// allowMultiInstance is the REMOVED -allow-multi-instance flag. It stays
	// declared only so a stale command line gets validateHAPosture's pointer to
	// WARDYN_HA instead of the flag package's bare "flag provided but not
	// defined". It has no env pair and nothing reads it but that refusal.
	allowMultiInstance *bool

	// SSH gateway (C2/C3): sshListen empty = off = no listener, no new surface
	// (see resolveSSHGateway). sshAdvertise is purely advisory copy for the
	// run-detail pane's `ssh` command — never read by the gateway itself;
	// sshProxyCommand is advisory copy too: the daemon never runs it.
	// sshRoleTTL (migration 0046) bounds how stale a key's admin-override
	// stamp may be — see api.Config.SSHRoleTTL.
	sshListen       *string
	sshAdvertise    *string
	sshProxyCommand *string
	sshRoleTTL      *time.Duration
	sshTickets      *bool   // WARDYN_SSH_TICKETS (api.Config.SSHTickets)
	sshPostQuantum  *string // WARDYN_SSH_POST_QUANTUM (api.Config.SSHPostQuantum), checked by pqposture.CheckSSHMode

	// sshBindEarly binds the gateway before the background workers start and, when the port is taken, keeps booting
	// with SSH left out of /healthz. Off (default) keeps the log-only bind failure inside ServeSSHGateway.
	sshBindEarly *bool

	// sshMaxSessionsPerRun is api.Config.SSHMaxSessionsPerRun, validated by
	// validateSSHMaxSessionsPerRun.
	sshMaxSessionsPerRun *int
	sshChannels          *string // validated by parseSSHChannels
	// sshMaxConns and sshPerSource are the gateway's established-connection
	// ceiling and per-source handshake bound; sshMaxHandshakes is the handshake total.
	sshMaxConns      *int
	sshPerSource     *int
	sshMaxHandshakes *int
	// sshPerPrincipal is one person's share of sshMaxConns; 0 = the default.
	sshPerPrincipal *int
	// syncDeny is api.Config.SyncDeny before ParseSyncDeny splits and checks it.
	syncDeny *string
	// localFolderSeedWait is api.Config.LocalFolderSeedWait.
	localFolderSeedWait *time.Duration
	// computerFolders is api.Config.ComputerFolders.
	computerFolders *bool
	// apiTokenMaxTTL caps a newly minted API token's lifetime — see
	// api.Config.APITokenMaxTTL.
	apiTokenMaxTTL *time.Duration
	// serviceTokenMaxTTL caps a service identity's newly minted tokens in place of apiTokenMaxTTL when
	// set — see api.Config.ServiceTokenMaxTTL. Zero is off.
	serviceTokenMaxTTL *time.Duration
	// serviceTokenWarnDays is how many days before a service identity's API token expires its expiry sweep
	// writes the token's service_identity.token.expiring row (startServiceTokenExpirySweeper). Zero is off.
	serviceTokenWarnDays *int
	// roleStampTTL bounds how old an API token's or console session's role
	// stamp may be — see api.Config.RoleStampTTL. Zero is off.
	roleStampTTL *time.Duration
	// oidcSessionTTL replaces the ID token's expiry as a console session's lifetime — see
	// oidc.Config.SessionTTL. Zero keeps the ID token's expiry.
	oidcSessionTTL *time.Duration
	// sessionLife is the console session-lifetime behaviours, each off by default.
	sessionLife sessionLifeFlags
	// outage is the control-plane outage behaviours (lapse sweep rule M, orphan-sweep hold).
	outage outageFlags
	// cliSignIn is CLI sign-in (wardyn login), off by default.
	cliSignIn cliSignInFlags
	// governanceChangeTTL is how long a governance change held for a second human waits — see
	// api.Config.GovernanceChangeTTL.
	governanceChangeTTL *time.Duration
	// governanceMinApprovals is the fewest people who must approve a held governance change — see
	// api.Config.GovernanceMinApprovals.
	governanceMinApprovals *int

	// UI-sandbox gateway (pillar 4): uiListen empty = off = no listener, no new
	// surface, exactly like sshListen. uiAdvertise/uiOriginTemplate are the
	// externally-reachable form of that listener — the console reads whichever
	// one /healthz publishes and never composes the origin itself.
	uiListen         *string
	uiAdvertise      *string
	uiOriginTemplate *string
	// uiListenTyped is -ui-sandbox-listen as written, kept by pinListenFlags before it pins uiListen. The
	// gateway's fallback URLs (api.Config.UIListenAddr) name that host, so a browser on localhost stays
	// same-site with a console on localhost; the socket is bound at the pinned uiListen.
	uiListenTyped string
	// uiSessionTTL bounds the relay session cookie — see api.Config.UISessionTTL.
	uiSessionTTL *time.Duration
	// uiStripCookies is the relay's inbound cookie policy — see
	// api.Config.UICookiePolicy.
	uiStripCookies *string

	// metricsListen is the dedicated, unauthenticated GET /metrics listener
	// (boot_metrics.go). Empty = off = no listener, like sshListen.
	metricsListen *string

	// allowUnknownMigrations is the break-glass past db.Migrate's downgrade
	// refusal (a database a newer wardynd migrated) — see connectAndMigrate.
	allowUnknownMigrations *bool

	// lockPoolMaxConns is WARDYN_LOCK_POOL_MAX_CONNS (boot_lock_pool.go).
	lockPoolMaxConns *int
	// peerURL is WARDYN_PEER_URL, this replica's internal address for the runner peer door (boot_runner_peer.go).
	peerURL *string
}

// parseBootFlags declares every wardynd flag (with its WARDYN_* env fallback)
// and parses the command line. Moved verbatim out of run(); the usage strings
// carry the operator-facing documentation for each knob.
//
//nolint:funlen // A flat table, one line per knob: its length is the knob count, not complexity.
func parseBootFlags() *bootFlags {
	f := &bootFlags{
		dsn:            flagEnv("dsn", "WARDYN_PG_DSN", "", "Postgres connection string (required)"),
		migrateDSN:     flagEnv("migrate-dsn", "WARDYN_PG_MIGRATE_DSN", "", "Postgres DSN for a migrator role, used only to run migrations; when set, the main DSN is used only for the least-privilege runtime pool. Empty (default) runs migrations on the main DSN directly"),
		migrateTimeout: flagDuration("migrate-timeout", "WARDYN_MIGRATE_TIMEOUT", 5*time.Minute, "how long db.Migrate may run before boot fails closed (duration)"),
		listen:         flagEnv("listen", "WARDYN_LISTEN", defaultListenAddr, "HTTP listen address"),
		tlsCert:        flagEnv("tls-cert", "WARDYN_TLS_CERT", "", "path to the TLS certificate PEM file; enables built-in TLS together with -tls-key"),
		tlsKey:         flagEnv("tls-key", "WARDYN_TLS_KEY", "", "path to the TLS private key PEM file; enables built-in TLS together with -tls-cert"),
		tlsTerminated:  flagBool("tls-terminated", "WARDYN_TLS_TERMINATED", false, "set when TLS terminates at an upstream reverse proxy; marks session cookies Secure even though wardynd itself serves plain HTTP (default false)"),
		// Refused by default (validateConfig) when NO TLS posture is configured and
		// the bind is a specific non-loopback interface — see listenBindsSpecificRoutable.
		// Loopback and the unspecified bind (":8080", the compose topology) are
		// already warn-only, unaffected by this flag.
		allowPlaintextListen:   flagBool("allow-plaintext-listen", "WARDYN_LISTEN_ALLOW_PLAINTEXT", false, "allow boot on a specific non-loopback bind serving plain HTTP with no TLS configured, normally refused; it also allows a plain http:// WARDYN_ORG_URL on a non-loopback host, which sends the device credential in cleartext (default false)"),
		adminToken:             flagEnv("admin-token", "WARDYN_ADMIN_TOKEN", "", "admin bearer token gating the public API"),
		localMode:              flagBool("local-mode", "WARDYN_LOCAL_MODE", false, "bypass public-API auth (no SSO/token) and attribute actions to the local operator; single-developer localhost use only, refused on a publicly-routable bind. Auto-enabled when no auth is configured and the bind is loopback (default false)"),
		localOperator:          flagEnv("local-operator", "WARDYN_LOCAL_OPERATOR", "", "operator principal stamped on runs/approvals/audit in -local-mode (default local:<os-user>)"),
		localTrustedPeers:      flagEnv("local-trusted-peers", "WARDYN_LOCAL_TRUSTED_PEERS", "", "with -local-trust-forwarder, the only non-loopback peers trusted (IPs or CIDRs, comma-separated); empty resolves them at boot: the default route's gateway and wardynd's own addresses"),
		localTrustFwd:          flagBool("local-trust-forwarder", "WARDYN_LOCAL_TRUST_FORWARDER", false, "in -local-mode, also accept the forwarder peers -local-trusted-peers names (by default the gateway and own addresses resolved at boot) beside a loopback TCP peer; safe only when the port is published loopback-only, e.g. 127.0.0.1:PORT; never set on a directly-bound host-mode wardynd, which re-opens no-auth LAN access (default false)"),
		allowLocalModeWithOIDC: flagBool("allow-local-mode-with-oidc", "WARDYN_ALLOW_LOCAL_MODE_WITH_OIDC", false, "allow boot with -local-mode explicitly set alongside a configured -oidc-issuer, which disables the configured SSO/RBAC deployment; normally refused (default false)"),
		allowUISharedOrigin:    flagBool("allow-ui-sandbox-shared-origin", "WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN", false, "allow the UI-sandbox gateway to run with SSO configured and no WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE, so every run's apps share one origin; normally refused (default false)"),
		memberMode:             flagBool("member-mode", "WARDYN_USER_DESKTOP", false, "assert that the human using this daemon is a MEMBER and operator authority lives elsewhere, e.g. an org IdP/MDM; refuses to start unless -local-mode is off and OIDC is configured (default false)"),
		memberRoots:            flagEnv("member-workspace-roots", "WARDYN_USER_WORKSPACE_ROOTS", "", "comma-separated absolute host directories a member's own local_dir workspace source may live under. Empty (default) means members may not mount host directories at all; point it at a dedicated projects directory, never $HOME"),
		memberRootsMap:         flagEnv("member-workspace-roots-map", "WARDYN_USER_WORKSPACE_ROOTS_MAP", "", `optional per-member override of -member-workspace-roots, as JSON {"<principal>": ["/abs/root", ...]} keyed by OIDC sub, never by email; a listed principal's entry replaces the shared list rather than adding to it`),
		memberWritableRoots:    flagEnv("member-writable-roots", "WARDYN_USER_WRITABLE_ROOTS", "", "comma-separated absolute host directories where a member may mark their own mount writable. Empty (default) means member mounts are read-only"),
		memberWritableDeny:     flagEnv("member-writable-deny", "WARDYN_USER_WRITABLE_DENY", "", "comma-separated absolute host directories carved out of -member-writable-roots; deny wins over allow"),
		orgURL:                 flagEnv("org-url", "WARDYN_ORG_URL", "", "org control plane this managed laptop belongs to (https://, or a plain http:// loopback URL for local testing). Empty (default) means no hybrid posture; requires -member-mode when set"),
		trustedProxies:         flagEnv("trusted-proxies", "WARDYN_TRUSTED_PROXIES", "", "comma-separated CIDRs of the reverse proxies in front of wardynd; a request from one of them takes its client address from X-Forwarded-For, read right to left to the first address outside the list. Empty (default) reads no forwarding header"),
		runnerPerAddr:          flagIntEnv("runner-stream-handshakes-per-address", "WARDYN_RUNNER_STREAM_HANDSHAKES_PER_ADDRESS", api.DefaultRunnerStreamHandshakesPerAddress, "most runner-stream connections one client address may hold between arrival and proving its runner key, per replica (integer, at least 1)"),
		runnerOrgURL:           flagEnv("runner-org-url", "WARDYN_RUNNER_ORG_URL", "", "public organisation URL bound into registered runner identities; HTTPS required except loopback HTTP for development, without userinfo, query or fragment. Unset disables runner registration and streams"),
		orgEnrolToken:          flagEnv("org-enrolment-token", "WARDYN_ORG_ENROLMENT_TOKEN", "", "secret enrolment token this device presents to -org-url; requires -org-url to also be set"),
		scimToken:              flagEnv("scim-token", "WARDYN_SCIM_TOKEN", "", "secret bearer the SCIM 2.0 Users routes (/scim/v2/Users) accept, at least 32 bytes; unset (default) mounts no SCIM route. Requires OIDC on a single-tenant Entra issuer and TLS"),
		scimTokenNext:          flagEnv("scim-token-next", "WARDYN_SCIM_TOKEN_NEXT", "", "secret second bearer the SCIM routes accept while the identity provider is switched to a new one; requires -scim-token and must differ from it"),
		scimPurgeAfter:         flagDuration("scim-purge-after", "WARDYN_SCIM_PURGE_AFTER", 720*time.Hour, "how long after SCIM suspends a person the purge sweeper purges them: credentials erased, workspaces reassigned, grants and assignments deleted (duration; 0 disables the automatic purge, a SCIM DELETE still purges)"),
		scimLeaverWorkspaces:   flagEnv("scim-leaver-workspaces", "WARDYN_SCIM_LEAVER_WORKSPACES", scimWorkspacesReassign, "what a purge does with the workspaces a purged person owns: reassign hands them to the operator (default), keep leaves them"),
		portalInternalHosts:    flagEnv("portal-internal-issuer-hosts", "WARDYN_PORTAL_INTERNAL_ISSUER_HOSTS", "", "comma-separated host[:port] list of the internal addresses an issuer portal's internal_issuer may name; only these hosts may be reached at a private address, and only for an issuer portal's discovery and keys. Empty (default) lists none"),
		portalInternalCAFile:   flagEnv("portal-internal-issuer-ca-file", "WARDYN_PORTAL_INTERNAL_ISSUER_CA_FILE", "", "path to a PEM CA bundle trusted, on top of the system roots, for the hosts of -portal-internal-issuer-hosts and no other host. There is no setting that skips verification"),
		userDriveHostRoots:     flagEnv("user-drive-host-roots", "WARDYN_USER_DRIVE_HOST_ROOTS", "", "comma-separated absolute host directories a host_path user drive may be registered inside, typically the mount point of a share the operator mounted host-side. Empty (default) means no host_path drive may be registered; never $HOME or /"),
		governAdminRuns:        flagBool("govern-admin-runs", "WARDYN_GOVERN_ADMIN_RUNS", false, "govern every run an SSO admin or an admin-role personal token launches, like a member's; the admin token and local mode stay ungoverned and are marked governance_exempt on run.create. With OIDC unset it binds nobody (default false)"),
		egressPortRule:         flagEnv("egress-port-rule", "WARDYN_EGRESS_PORT_RULE", "off", "container runs' egress port rule: off (default; a bare allowlist host is open on every port), dry_run (nothing refused; each allow the rule would refuse is marked port_rule=dry_run in the audit log) or on (ports 80 and 443 plus host:port allowlist entries). The proxy turns it on for runs dispatched as a desktop VM. Any other value is refused at boot"),
		runUsage:               flagEnv("run-usage", "WARDYN_RUN_USAGE", "on", "on (default): read each run's CPU time and peak memory from outside its sandbox every 30 seconds and at teardown. off: take no readings (the metrics still count runs as unmeasured). Any other value is refused at boot"),
		startAfterReadback:     flagEnv("start-after-readback", "WARDYN_START_AFTER_READBACK", "off", "on: a run stays STARTING, with no agent exec or attach, until its proxy confirms the policy it loaded, and fails if it does not; an interactive run with a task is refused. off (default): as before. Any other value is refused at boot"),
		desktopSignins:         flagEnv("desktop-signins", "WARDYN_DESKTOP_SIGNINS", "off", "desktop sign-ins: on lets a run's creator sign in to websites in a browser of their own inside the run's desktop (a run whose policy declares the novnc app, on the in-process Docker runner), with the agent stopped, and share one site's login with the agent; off (default) mounts no sign-in store and opens no sign-in lane. Any other value is refused at boot"),
		browserLockdown:        flagEnv("browser-lockdown", "WARDYN_BROWSER_LOCKDOWN", "off", "sandbox browser lockdown: on delivers one Chromium managed policy into every container and Linux VM run, which the agent cannot change: no extension but those -browser-policy-file allows (developer tools stay available); a run whose runner cannot deliver it, a macOS VM run, and a run whose image ships /etc/chromium/policies are refused. off (default) delivers nothing. Any other value is refused at boot"),
		browserPolicyFile:      flagEnv("browser-policy-file", "WARDYN_BROWSER_POLICY_FILE", "", "path to a JSON object of the organisation's own Chromium policies, added to the lockdown's (-browser-lockdown on only). A key the lockdown sets itself, ExtensionSettings, a proxy key, or an extension id that is not 32 letters a to p refuses boot. Empty (default): the lockdown's policies alone"),
		governAdminRunsExempt:  flagEnv("govern-admin-runs-exempt", "WARDYN_GOVERN_ADMIN_RUNS_EXEMPT", "", "comma-separated lanes left ungoverned under -govern-admin-runs; the only value is \"recording\" (Record Mode runs as before). Any other value is refused at boot; set without -govern-admin-runs it does nothing"),
		ssoOnly:                flagBool("sso-only", "WARDYN_SSO_ONLY", false, "declare SSO the only way into the console; refuses to start unless OIDC is configured and the admin token, local mode, member mode and no-operator-list override are all unset (default false)"),
		uiDir:                  flagEnv("ui-dir", "WARDYN_UI_DIR", "", "directory holding the built web UI (optional)"),
		basePath:               flagEnv("base-path", "WARDYN_BASE_PATH", "", `sub-path the console, API, sign-in and /healthz are served under behind a reverse proxy, e.g. "/wardyn": a leading slash, no trailing slash. Empty (default) serves them at the host root`),
		runnerSel:              flagEnv("runner", "WARDYN_RUNNER", "none", `runner substrate: "none" or a registered confinement substrate, e.g. "docker" in -tags docker builds`),
		runnerTargetOverride:   flagEnv("runner-target", "WARDYN_RUNNER_TARGET", "", `substrate name stored objects validate against when -runner is "none" ("docker" or "k8s"); test harnesses only, ignored whenever a runner is configured. Empty (default) refuses every drive backend`),
		identitySel:            flagEnv("identity", "WARDYN_IDENTITY", "embedded", "identity provider"),
		secretStoreSel:         flagEnv("secret-store", "WARDYN_SECRET_STORE", "pg", "secret store"),
		recordingSel:           flagEnv("recording-store", "WARDYN_RECORDING_STORE", "pg", `session recording store: "pg" (Postgres-backed, visible to every replica), "fs" (per-pod on-disk store) or "off" (no recording, no replay)`),
		execOutputTail:         flagBool("exec-output-tail", "WARDYN_EXEC_OUTPUT_TAIL", true, `keep the last -run-output-tail-bytes of each non-interactive run's output in memory for GET /runs/{id}/output, independent of the recording store; "off" keeps none`),
		execOutputTailTTL:      flagDuration("exec-output-tail-ttl", "WARDYN_EXEC_OUTPUT_TAIL_TTL", 24*time.Hour, "how long a run's output tail is kept after its last output (duration)"),
		runOutputTailBytes:     flagIntEnv("run-output-tail-bytes", "WARDYN_RUN_OUTPUT_TAIL_BYTES", 65536, "size of each non-interactive run's in-memory output tail and the cap on GET /runs/{id}/output?tail= (bytes, 1024 to 1048576)"),
		runOutputPersist:       flagBool("run-output-persist", "WARDYN_RUN_OUTPUT_PERSIST", true, `persist each run's final masked output tail in Postgres so it outlives a restart and is readable from any replica; "off" keeps it in memory only`),
		lockPoolMaxConns:       flagIntEnv("lock-pool-max-conns", "WARDYN_LOCK_POOL_MAX_CONNS", 8, "connections each replica holds for cross-replica locks at once, and guarded credential-write dials (1-64)"),
		peerURL:                flagEnv("peer-url", "WARDYN_PEER_URL", "", "with WARDYN_HA, this replica's internal TLS address (https://<pod IP>:8443) other replicas reach a registered runner through when this replica holds its session; unset serves only the runners whose sessions this replica holds. The Helm chart sets it from the pod IP"),
		runOutputRetention:     flagIntEnv("run-output-retention-days", "WARDYN_RUN_OUTPUT_RETENTION_DAYS", 30, "delete persisted run output older than this many days (0 keeps it forever)"),
		confinementMap:         flagEnv("confinement-map", "WARDYN_CONFINEMENT_MAP", "", `optional per-class substrate/runtime pins, e.g. "CC2=runsc;CC3=kata-qemu". Empty (default) uses the built-in defaults`),
		trustDomain:            flagEnv("trust-domain", "WARDYN_TRUST_DOMAIN", embedded.DefaultTrustDomain, "SPIFFE trust domain"),
		controlURL:             flagEnv("control-plane-url", "WARDYN_CONTROL_PLANE_URL", "https://wardynd:8443", "the URL every run's proxy dials to reach this daemon's internal TLS listener (-internal-listen); its host is the name wardynd's internal CA certifies. http:// is refused at boot unless the host is loopback (localhost, 127.0.0.0/8, ::1)"),
		internalListen:         flagEnv("internal-listen", "WARDYN_INTERNAL_LISTEN", ":8443", "listen address of the proxy-facing TLS listener (the /api/v1/internal/ routes and /healthz only), served with a certificate from wardynd's own internal CA. Runs whenever -control-plane-url is https"),
		internalMTLS:           flagBool("internal-mtls", "WARDYN_INTERNAL_MTLS", false, "require each run's proxy to present its run's SPIFFE certificate on the proxy-facing TLS listener, beside its run token; needs -identity spire, an https -control-plane-url and the Kubernetes runner (default false)"),
		policyPath:             flagEnv("default-policy", "WARDYN_DEFAULT_POLICY", "examples/policies/default.json", "path to the default RunPolicy spec JSON"),
		siteConfigSeedFile:     flagEnv("site-config-seed-file", "WARDYN_SITE_CONFIG_SEED_FILE", "", "path to a JSON file of network settings (upstream_proxy_url or upstream_proxy_secret_ref, upstream_proxy_no_proxy, internal_hosts) written at boot into a site config that does not have them; a setting the database has is never overwritten. Any other key, or a malformed file, refuses boot. Empty (default) seeds nothing"),
		trustedCAFile:          flagEnv("trusted-ca-file", "WARDYN_TRUSTED_CA_FILE", "", "path to a PEM bundle of additional trusted roots, e.g. a corporate TLS-inspecting proxy's CA; added to the system roots for wardynd's own outbound TLS, the proxy sidecar and every sandbox. Empty (default) trusts only the system roots"),
		refuseWritableCA:       flagBool("trusted-ca-refuse-writable", "WARDYN_TRUSTED_CA_REFUSE_WRITABLE", false, "refuse boot when the -trusted-ca-file bundle is group- or world-writable; off, boot logs a warning naming the file and mode (default false)"),
		daemonProxyURL:         flagEnv("daemon-proxy-url", "WARDYN_DAEMON_PROXY_URL", "", "forward proxy (http:// or https://, no user:pass@) for wardynd's own outbound HTTP calls: OIDC discovery/JWKS, audit webhooks, GitHub App token minting, AWS SSO token renewal and Entra directory sync. Empty (default) leaves the default transport untouched"),
		daemonNoProxy:          flagEnv("daemon-no-proxy", "WARDYN_DAEMON_NO_PROXY", "", "NO_PROXY-style bypass list for -daemon-proxy-url (host, .suffix, CIDR or *); ignored when the proxy URL is unset"),
		daemonProxyAlways:      flagEnv("daemon-proxy-always", "WARDYN_DAEMON_PROXY_ALWAYS", "", "comma-separated exact host names that a provider service grant's token request, and an issuer portal's discovery and key fetches, always send through the daemon proxy (-daemon-proxy-url, -daemon-proxy-secret-file or HTTPS_PROXY), even when -daemon-no-proxy covers them; bare host names, never a port, and no suffix or wildcard; no other call changes. A portal fetch connects to the address wardynd resolved and checked, and trusts only -portal-proxied-issuer-ca-file. Refused at boot for an IP address, localhost, a numeric name (a last label of all digits or starting with 0x), a host wardynd always reaches directly (a -portal-internal-issuer-hosts host included; compared in IDNA-ASCII form; a direct host that does not convert also refuses boot), when no daemon proxy is configured, or when that proxy's port is not 1 to 65535. Empty (default) lists none"),
		daemonProxySecretFile:  flagEnv("daemon-proxy-secret-file", "WARDYN_DAEMON_PROXY_SECRET", "", "path to a file holding one forward-proxy URL that may embed user:pass@, the credentialed form of -daemon-proxy-url; refused if group- or world-writable, or if other-readable and owned by wardynd's own non-root uid (group-read, as a Kubernetes Secret mount gives, is accepted). Mutually exclusive with -daemon-proxy-url"),
		cliArtifactBase:        flagEnv("cli-artifact-base", "WARDYN_CLI_ARTIFACT_BASE", "", "internal mirror (https://) of the release assets, published on the anonymous /healthz as cli_artifact_base so the console's install line and 'wardyn runner setup' fetch from it: <base>/v<version>/<asset>. Empty (default) publishes none"),
		orgCAFingerprints:      flagEnv("org-ca-fingerprints", "WARDYN_ORG_CA_FINGERPRINTS", "", "comma-separated sha256:<hex> fingerprints of the organisation's CA certificates, published on the anonymous /healthz as org_ca_fingerprints for people to compare with what 'wardyn ca add' prints. Empty (default) publishes none"),
		demoVideoBaseURL:       flagEnv("demo-video-base-url", "WARDYN_DEMO_VIDEO_BASE_URL", "", "mirror base URL (https://) re-pointing the Getting Started demo episodes for an air-gapped deployment where github.com is unreachable. Empty (default) uses the two GitHub hosts"),
		ageKey:                 flagEnv("age-key", "WARDYN_AGE_KEY", "", "age identity for the secret store: a hybrid post-quantum key (AGE-SECRET-KEY-PQ-1...) or an older X25519 one (AGE-SECRET-KEY-1...). Empty (default): an ephemeral one is generated and only its public recipient is logged, so stored secrets are lost on restart"),
		platformKeyFile:        flagEnv("platform-key-file", "WARDYN_PLATFORM_KEY_FILE", "", "path to a second age identity that alone protects wardynd's signing, session and SSH host keys, and the key that seals every run's stored proxy config, when secrets are sealed locally. Empty (default): WARDYN_AGE_KEY protects both. Set on an existing install, run wardynd -rewrap -rewrap-adopt-boot-keys once; see docs/operations/secrets-and-keys.md"),
		proxyImage:             flagEnv("proxy-image", "WARDYN_PROXY_IMAGE", "", "OCI image for the wardyn-proxy sidecar (docker runner)"),
		proxyImageAMD64:        flagEnv("proxy-image-amd64", "WARDYN_PROXY_IMAGE_AMD64", "", "OCI image for the wardyn-proxy sidecar handed to a self-hosted runner that reports amd64 when it registers; empty gives it -proxy-image"),
		proxyImageARM64:        flagEnv("proxy-image-arm64", "WARDYN_PROXY_IMAGE_ARM64", "", "OCI image for the wardyn-proxy sidecar handed to a self-hosted runner that reports arm64 when it registers; empty gives it -proxy-image"),

		portalProxiedIssuerCAFile: flagEnv("portal-proxied-issuer-ca-file", "WARDYN_PORTAL_PROXIED_ISSUER_CA_FILE", "", "path to a PEM bundle of the only root certificates an issuer portal's issuer is trusted under when its discovery and key fetches go through the daemon proxy (-daemon-proxy-always); the system roots and -trusted-ca-file are never used for them, so a TLS-inspecting proxy cannot stand in for the issuer. It is one pool for the whole installation: every root in it is trusted for every listed issuer, so list only roots you trust for all of them. An unreadable file, one with no certificate, or one sharing a public key with a certificate in -trusted-ca-file refuses boot. Empty (default): a proxied issuer portal is refused at its first exchange, with a warning at boot when -daemon-proxy-always is set"),

		driveProbeImage: flagEnv("drive-probe-image", "WARDYN_DRIVE_PROBE_IMAGE", "", "OCI image for the host_path drive-readability probe container (docker runner). Empty (default) keeps the pinned busybox-class default"),
		recordingDir:    flagEnv("recording-dir", "WARDYN_RECORDING_DIR", "./data/recordings", `directory for stored PTY session recordings (asciicast); used only by the "fs" recording store`),
		// OFF by default (0 = keep forever): a session recording is the governance
		// evidence this product exists to produce, so nothing deletes one unless
		// the operator asks for a retention window.
		recordingRetention: flagIntEnv("recording-retention-days", "WARDYN_RECORDING_RETENTION_DAYS", 0, "delete stored session recordings older than N days (default 0, keep forever)"),
		auditSinks:         flagEnv("audit-sinks", "WARDYN_AUDIT_SINKS", "", "audit sink config JSON (file/webhook/syslog); empty disables fanout"),
		approvalNotify:     flagEnv("approval-notify", "WARDYN_APPROVAL_NOTIFY", "", "approval notification config JSON (webhook channels); empty disables notifications"),
		auditSource:        flagEnv("audit-source", "WARDYN_AUDIT_SOURCE", "", `optional static string stamped as an extra "source" field on every audit event a sink serializes, so one SIEM index can tell multiple wardynd instances apart. Empty (default) adds no stamp`),
		auditSpool:         flagEnv("audit-spool", "WARDYN_AUDIT_SPOOL", "./data/audit-spool.jsonl", "local append-only JSONL fallback for audit events whose Postgres write fails; empty disables"),
		auditSeal:          flagEnv("audit-seal", "WARDYN_AUDIT_SEAL", "off", "off|fields|full: with fields, the personal fields of an audit row (docs/AUDIT-ACTIONS.md, Sealed fields) are stored, spooled and sent to sinks only as ciphertext under the person's own key, so erasing the person makes them unreadable everywhere they were copied. Rows written before it was turned on stay plaintext. full also stores a human actor as subject:<uuid>, so SIEM rules keyed on actor see subject ids (default off)"),
		auditStrict:        flagBool("audit-strict", "WARDYN_AUDIT_STRICT", false, "strict audit: a covered policy, governance, approval or grant change is refused (503 audit_unavailable) if its audit intent row cannot be written to the store first; the handler's own detailed row can still spool (default false)"),
		// OFF by default (0 = keep forever): a run's row is what its approvals, usage and audit trail hang from.
		runHistoryRetention: flagIntEnv("run-history-retention-days", "WARDYN_RUN_HISTORY_RETENTION_DAYS", 0, "delete ended runs, with their approvals and usage, whose end is older than N days (default 0, keep forever; otherwise 30 or more)"),

		// OFF by default (0 = keep forever), like recordingRetention above and for the same reason; unlike
		// it, the audit log is only ever trimmed a whole closed partition at a time, through an attested drop.
		auditRetentionDays:     flagIntEnv("audit-retention-days", "WARDYN_AUDIT_RETENTION_DAYS", 0, "audit retention window in days (default 0, keep forever); the oldest closed monthly partition older than it can then be dropped, attested and digest-checked. A decrease takes effect 30 days after the boot that first saw it; an increase at once"),
		auditRetentionAutodrop: flagBool("audit-retention-autodrop", "WARDYN_AUDIT_RETENTION_AUTODROP", false, "let the leader sweeper drop eligible oldest audit partitions itself, as the system actor (default false). UNATTESTED: no operator checked an export first"),

		oidcIssuer:           flagEnv("oidc-issuer", "WARDYN_OIDC_ISSUER", "", "OIDC public issuer URL, browser-facing, matches the id_token iss; enables human SSO when set"),
		oidcInternalIss:      flagEnv("oidc-internal-issuer", "WARDYN_OIDC_INTERNAL_ISSUER", "", "OIDC issuer URL reachable from wardynd for server-side calls, e.g. http://dex:5556; defaults to the public issuer"),
		oidcInternalIssPlain: flagEnv("oidc-internal-issuer-plaintext", "WARDYN_OIDC_INTERNAL_ISSUER_PLAINTEXT", "", `set to "mesh" to allow a plain http:// internal issuer on a non-loopback host while the console has a TLS posture, when a service mesh encrypts that traffic; boot warns. The public issuer has no opt-out`),
		oidcClientID:         flagEnv("oidc-client-id", "WARDYN_OIDC_CLIENT_ID", "", "OIDC client id"),
		oidcClientSecret:     flagEnv("oidc-client-secret", "WARDYN_OIDC_CLIENT_SECRET", "", "OIDC client secret"),
		oidcRedirectURL:      flagEnv("oidc-redirect-url", "WARDYN_OIDC_REDIRECT_URL", "", "OIDC redirect URL (<base>/auth/callback)"),
		oidcEmailDomains:     flagEnv("oidc-email-domains", "WARDYN_OIDC_EMAIL_DOMAINS", "", "comma-separated allowed email domains; requires email_verified=true when set. Empty (default) applies no domain or email_verified check unless -oidc-require-email-verified is set"), oidcExtraScopes: flagEnv("oidc-extra-scopes", "WARDYN_OIDC_EXTRA_SCOPES", "", `comma-separated scopes appended to the fixed "openid profile email" authorization request, e.g. "groups". Validated at boot against the provider's discovery scopes_supported; an unadvertised scope refuses boot by name. Empty (default) leaves the request unchanged`),
		oidcRequireEmailVerified: flagBool("oidc-require-email-verified", "WARDYN_OIDC_REQUIRE_EMAIL_VERIFIED", false, "refuse a sign-in whose id_token has no email_verified claim or has email_verified=false, without needing -oidc-email-domains; an absent claim counts as unverified, so an IdP that never sends it (Entra) locks every human out (default false)"),
		oidcOperatorEmails:       flagEnv("oidc-operator-emails", "WARDYN_OIDC_OPERATOR_EMAILS", "", "comma-separated operator (admin) emails; a signed-in human not listed is a standard user. Empty with OIDC configured is refused at boot unless -allow-oidc-no-operator-list is set"),
		// Refused by default (validateOperatorPosture) when OIDC SSO is configured
		// and the operator allowlist is empty — the same refuse-with-an-escape-hatch
		// shape as -allow-plaintext-listen above.
		allowOIDCNoOperatorList: flagBool("allow-oidc-no-operator-list", "WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST", false, "allow boot with OIDC SSO configured but -oidc-operator-emails empty, making every signed-in human admin-equivalent absent a role map; normally refused (default false)"),
		oidcRoleMap:             flagEnv("oidc-role-map", "WARDYN_OIDC_ROLE_MAP", "", `comma-separated "value=role" pairs mapping an App Role, group or email to "admin", "security_admin" or "user"; highest tier wins (user < security_admin < admin); this map is the only way to grant "security_admin". The pre-0.8 "member" is refused since 0.9. Empty (default) disables claim-based derivation: with -oidc-operator-emails set, a listed email is "admin" and every other signed-in human "user"; with neither set, every signed-in human is "admin"`),
		oidcDefaultRole:         flagEnv("oidc-default-role", "WARDYN_OIDC_DEFAULT_ROLE", "", `role ("admin", "user" or a user type id; the pre-0.8 "member" is refused since 0.9) assigned when -oidc-role-map is set but nothing matched; "security_admin" is refused here. Empty (default) denies that login instead. Ignored when -oidc-role-map is empty`),
		oidcAllowEmailMappings:  flagBool("oidc-allow-email-mappings", "WARDYN_OIDC_ALLOW_EMAIL_MAPPINGS", false, "allow an email-shaped value on a console People-step role mapping (POST /access/mappings); refused by default in favor of an App Role or group key (default false)"),
		capabilityGrantsVerifiedEmail: flagBool("capability-grants-verified-email", "WARDYN_CAPABILITY_GRANTS_VERIFIED_EMAIL", true,
			"a capability allow grant written for a person's email matches them only when sign-in verifies the email (WARDYN_OIDC_EMAIL_DOMAINS or WARDYN_OIDC_REQUIRE_EMAIL_VERIFIED) or WARDYN_OIDC_ALLOW_EMAIL_MAPPINGS is on; deny grants match either way (default true; false keeps the match, logged)"),
		governanceUnitPutExistingOnly: flagBool("governance-unit-put-existing-only", "WARDYN_GOVERNANCE_UNIT_PUT_EXISTING_ONLY", true,
			"PUT /api/v1/governance/units/{id} replaces an existing profile only and answers 404 for an id no profile holds; create through POST (default true; false lets a PUT create at the id, logged)"),
		egressHostPortGrantsInert: flagBool("egress-host-port-grants-inert", "WARDYN_EGRESS_HOST_PORT_GRANTS_INERT", true,
			"a stored egress_host allow grant whose value carries a :port is inert: marked on the Permissions read and never matched; deny grants keep matching (default true; false matches it by host, logged)"),

		dirProvider: flagEnv("directory-provider", "WARDYN_DIRECTORY_PROVIDER", "", `identity-directory connector for the console's "who" autocomplete: "entra" (Microsoft Graph) or empty. Empty (default) is the feature off; enabling it grants wardynd read of the whole directory`),
		dirTenant:   flagEnv("directory-tenant", "WARDYN_DIRECTORY_TENANT", "", "Entra tenant id/domain for the directory connector. Empty (default) derives it from -oidc-issuer; set together with -directory-client-id/-secret to use a dedicated app registration"),
		dirClientID: flagEnv("directory-client-id", "WARDYN_DIRECTORY_CLIENT_ID", "", "client id of the dedicated directory app registration. Empty (default) reuses -oidc-client-id; all three of tenant/client-id/secret are set together or not at all"),
		dirSecret:   flagEnv("directory-client-secret", "WARDYN_DIRECTORY_CLIENT_SECRET", "", "client secret of the dedicated directory app registration. Empty (default) reuses -oidc-client-secret"),

		autoStopInterval: flagDuration("autostop-interval", "WARDYN_AUTOSTOP_INTERVAL", time.Minute, "how often the lifecycle reaper scans for idle runs (duration; 0 disables)"),

		approvalExpiryInterval: flagDuration("approval-expiry-interval", "WARDYN_APPROVAL_EXPIRY_INTERVAL", 10*time.Minute, "how often to sweep stale PENDING approvals (duration; 0 disables)"),
		approvalExpiryAfter:    flagDuration("approval-expiry-after", "WARDYN_APPROVAL_EXPIRY_AFTER", 24*time.Hour, "PENDING approvals older than this transition to EXPIRED (duration; 0 or negative turns the sweeper off, with a boot warning)"),
		endedRunGrace:          flagDuration("ended-run-grace", "WARDYN_ENDED_RUN_GRACE", 7*24*time.Hour, "how long a run past its end keeps its files, stopped with no network and no broker credentials, before it is torn down (duration; 0 tears it down at its end)"),
		// A maximum GAP between two IDENTICAL consecutive auth.fail rows, not a
		// cap on how long a streak may run: the flood this bounds was one row a
		// minute forever from one retrying sidecar, which the auth.fail rate
		// limiter (1/sec) never trips. 0 disables it — every refusal is its own row.
		auditCoalesceWindow: flagDuration("audit-coalesce-window", "WARDYN_AUDIT_COALESCE_WINDOW", 5*time.Minute, "fold identical consecutive auth.fail audit rows into one summary row when the gap between them is under this window (duration; 0 disables folding)"),

		auditCheckpointInterval: flagDuration("audit-checkpoint-interval", "WARDYN_AUDIT_CHECKPOINT_INTERVAL", time.Minute, "how often wardynd signs a checkpoint over the audit rows appended since the last one, with the wardyn-audit-receipt-key boot key (duration; 0 turns signing off; 1s to 9s is refused)"),
		auditRequireHybrid:      flagBool("audit-require-hybrid", "WARDYN_AUDIT_REQUIRE_HYBRID", false, "sign no Ed25519-only audit checkpoint: while a hybrid Ed25519+ML-DSA-87 checkpoint cannot be written (a replica of an earlier release or a FIPS replica is live, or the hybrid key is unusable), signing waits and counts hybrid_unavailable; refused at boot in FIPS mode (default false)"),

		envbuild:     flagBool("envbuild", "WARDYN_ENVBUILD", false, "enable devcontainer image builds for create-run; requires -tags docker (default false)"),
		envbuildImg:  flagEnv("envbuild-image", "WARDYN_ENVBUILD_IMAGE", "", "envbuilder OCI image override. Empty (default) uses the upstream default"),
		envbuildRepo: flagEnv("envbuild-cache-repo", "WARDYN_ENVBUILD_CACHE_REPO", "", "optional OCI registry ref for the envbuilder layer cache; enables daemonless push mode"),

		// agentImagesJSON is a JSON object mapping agent names to OCI image refs
		// (e.g. '{"claude-code":"wardyn/agent-claude-code:local"}'). When set,
		// named agents use the specified image instead of the ghcr convention.
		// Must be valid JSON when non-empty; validated at boot (fail closed).
		agentImagesJSON: flagEnv("agent-images", "WARDYN_AGENT_IMAGES", "", "JSON map of agent-name -> OCI image ref, overriding the ghcr convention for named agents"),
		scanAIAdvisor:   flagBool("scan-ai-advisor", "WARDYN_SCAN_AI_ADVISOR", false, "enable the advisory AI workspace-scan fallback that gap-fills empty profile fields when the deterministic scanner is unsure; advisory-only and fail-open. Requires a resident claude CLI on the host PATH (default false, deterministic-only)"),
		// #12: the SAME provenance gate applyWorkspaceRequirements already
		// applies to a scan_seeded SECRET requirement (never auto-grant from
		// untrusted repo content), applied to a scan_seeded EGRESS requirement
		// too. Default ON since 0.7: a scan-seeded egress host is skipped at
		// launch until an operator sets it. An operator who accepts the exfil
		// risk inline_policy.go's filterUserGrants comment names, for the
		// convenience of auto-adding what a scan finds, opts out here.
		requireOpSetEgress:       flagBool("require-operator-set-egress", "WARDYN_REQUIRE_OPERATOR_SET_EGRESS", true, "require a workspace egress requirement's provenance to be operator_set before it is auto-added at launch; a scan_seeded egress host is skipped instead"),
		gitPATBroker:             flagEnv("git-pat-broker", "WARDYN_GIT_PAT_BROKER", "on", `never-resident git_pat lane: "on" mints a non-GitHub forge's PAT proxy-side so it never enters the sandbox; "off" mints it into the sandbox process instead, for a forge that misbehaves under the broker's rewrite`),
		envSecretPlaceholders:    flagBool("env-secret-placeholders", "WARDYN_ENV_SECRET_PLACEHOLDERS", true, "an env_secret grant whose scope names a host gets a placeholder in the sandbox, which the run's proxy replaces with the value on requests to that host (default true)"),
		fileSecretPlaceholders:   flagBool("file-secret-placeholders", "WARDYN_FILE_SECRET_PLACEHOLDERS", true, "a file_secret grant whose scope names a host gets a placeholder file in the sandbox, which the run's proxy replaces with the value on requests to that host (default true)"),
		runnerSecretPlaceholders: flagBool("runner-secret-placeholders", "WARDYN_RUNNER_SECRET_PLACEHOLDERS", true, "a runner_resident env_secret or file_secret grant whose scope names a host gets a placeholder on the runner, which the organisation's egress replaces with the value on requests to that host (default true)"),
		ignoreVMBoundary:         flagBool("confinement-ignore-vm-boundary", "WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY", false, "a virtual machine run's own boundary never meets a confinement class: every VM run, governed by a profile or not, is held to its runner's container classes and recorded at the class it launches at (default false)"),
		attachLocal:              flagEnv("attach-local", "WARDYN_ATTACH_LOCAL", "on", `"on" (the default): a person's CLI on their own runner's computer attaches to their run there, the terminal staying on that computer while the organisation keeps the admission, the writer lease, the recording and the audit; "off" (or any other value) keeps every attach on the relay`),
		pushHoldCanonicalRepos:   flagBool("push-hold-canonical-repos", "WARDYN_PUSH_HOLD_CANONICAL_REPOS", false, "have each run's egress proxy name a held git_pat push to github.com by its repository lowercased and without .git, so one admin decision covers every spelling; off names the path as git spelled it"),
		sandboxJavaTrust:         flagBool("sandbox-java-trust", "WARDYN_SANDBOX_JAVA_TRUST", true, "give JVMs in a sandbox a trust store holding this run's CA, through JAVA_TOOL_OPTIONS (default true)"),
		proxyResponseScrub:       flagBool("proxy-response-scrub", "WARDYN_PROXY_RESPONSE_SCRUB", true, "have each run's egress proxy replace a credential it added when an upstream response echoes it back to the sandbox (default true)"),
		pushHoldRemovals:         flagBool("push-hold-removals", "WARDYN_PUSH_HOLD_REMOVALS", true, "have each run's egress proxy hold a GitHub or Azure DevOps push that removes a require_review_paths file from a branch it updates, as it holds one that changes it (default true)"),
		gitPATBrokerOffRefused:   flagBool("git-pat-broker-off-refused", "WARDYN_GIT_PAT_BROKER_OFF_REFUSED", true, "while WARDYN_GIT_PAT_BROKER is off, refuse a run that would hold a resident PAT on operators' runs too; a member's run is refused it either way (default true)"),
		multiAgentTasks:          flagBool("multi-agent-tasks", "WARDYN_MULTI_AGENT_TASKS", false, "let a background agent task run several agents side by side in one sandbox, each on its own tools[].task: every agent's rules are met (strictest wins), the run ends when the last agent exits and fails if any failed; off refuses a request that gives an agent its own task"),

		awsSSOEndpointOverride: flagEnv("aws-sso-endpoint-override", "WARDYN_AWS_SSO_ENDPOINT_OVERRIDE", "", "TEST ONLY: re-point both AWS IAM Identity Center services (sso-oidc and the sso portal) at this base URL, so an AWS SSO walk can run with no real AWS tenant. Requires -allow-test-endpoints; warns at every boot. Empty (default) uses the real AWS endpoints"),
		awsSSOProxyInject:      flagEnv("aws-sso-proxy-inject", "WARDYN_AWS_SSO_PROXY_INJECT", api.AWSSSOProxyInjectFlagDefault(), `"on": inject a captured AWS SSO session proxy-side, leaving only a placeholder in the sandbox. "off" was removed in 0.10.0 and refuses boot; an unrecognised value takes the default`),
		awsSigV4AtProxy:        flagEnv("aws-sigv4-at-proxy", "WARDYN_AWS_SIGV4_AT_PROXY", api.AWSSigV4AtProxyFlagDefault, `"on" or "off": on, an AWS sign-in lane's sandbox holds a placeholder key pair and the proxy re-signs each AWS request with role credentials the sandbox never holds; a lane with a host the proxy cannot re-sign stays as it was. Applies to new dispatches only; anything but off, false, 0 or no is on`),
		awsSigV4Required:       flagEnv("aws-sigv4-required", "WARDYN_AWS_SIGV4_REQUIRED", "", `a comma list of placements, remote and local: a run on a listed placement whose AWS lane the proxy cannot re-sign is refused at dispatch instead of getting role credentials in its sandbox. Needs -aws-sigv4-at-proxy on. Empty (default) refuses nothing`),
		awsSignIn:              flagEnv("aws-signin", "WARDYN_AWS_SIGNIN", api.AWSSignInFlagDefault, `where an AWS sign-in runs: "server", wardynd asks AWS IAM Identity Center for the device code itself and needs to reach oidc.<region> and portal.sso.<region>, through -daemon-proxy-url where set; "sandbox", a sign-in sandbox runs the AWS CLI. Empty takes the default; any other value refuses boot`),
		ssoRefresh:             registerAWSSSORefreshFlags(),
		allowTestEndpoints:     flagBool("allow-test-endpoints", "WARDYN_ALLOW_TEST_ENDPOINTS", false, "acknowledge this is a TEST deployment; unlocks -aws-sso-endpoint-override and a model provider's unencrypted http:// bedrock.base_url, both refused otherwise. Never set on a deployment holding a real credential (default false)"),
		// harnessLoginCPUMillis/harnessLoginMemoryMiB (#1100): see api.Config.HarnessLoginCPUMillis/HarnessLoginMemoryMiB.
		harnessLoginCPUMillis:   flagIntEnv("harness-login-cpu-millis", "WARDYN_HARNESS_LOGIN_CPU_MILLIS", 500, "milli-CPU request/limit for the sign-in (harness-login) sandbox; still capped by the acting principal's governance ceiling"),
		harnessLoginMemoryMiB:   flagIntEnv("harness-login-memory-mib", "WARDYN_HARNESS_LOGIN_MEMORY_MIB", 512, "memory request/limit (MiB) for the sign-in (harness-login) sandbox; still capped by the acting principal's governance ceiling"),
		sandboxDefaultCPUMillis: flagIntEnv("sandbox-default-cpu-millis", "WARDYN_SANDBOX_DEFAULT_CPU_MILLIS", 0, "milli-CPU limit for a sandbox whose policy sets none (default 0 = compiled-in 2000)"),
		sandboxDefaultMemoryMiB: flagIntEnv("sandbox-default-memory-mib", "WARDYN_SANDBOX_DEFAULT_MEMORY_MIB", 0, "memory limit (MiB) for a sandbox whose policy sets none (default 0 = compiled-in 4096)"),
		proxyCPUMillis:          flagIntEnv("proxy-cpu-millis", "WARDYN_PROXY_CPU_MILLIS", 0, "milli-CPU limit for each run's wardyn-proxy sidecar, on every substrate (default 0 = compiled-in 500)"),
		proxyMemoryMiB:          flagIntEnv("proxy-memory-mib", "WARDYN_PROXY_MEMORY_MIB", 0, "memory limit (MiB) for each run's wardyn-proxy sidecar, on every substrate (default 0 = compiled-in 256)"),
		sandboxRequestRatio:     flagEnv("sandbox-request-ratio", "WARDYN_SANDBOX_REQUEST_RATIO", "", "Kubernetes agent-pod CPU/memory requests as a fraction of the limits, in (0, 1]; unset = requests equal limits. The proxy pod is unaffected"),

		// proxyURL overrides the WARDYN_PROXY_URL injected into sandbox env.
		// Defaults to "http://wardyn-proxy:3128" (per-run sidecar docker alias).
		proxyURL: flagEnv("proxy-url", "WARDYN_SANDBOX_PROXY_URL", "", "sandbox WARDYN_PROXY_URL override (default http://wardyn-proxy:3128)"),

		// printGroundtruthToken, when set, mints a host-sensor token
		// (aud="wardyn-groundtruth") for the eBPF/Tetragon ground-truth ingest
		// sidecar, prints it to stdout, and exits. This is how compose seeds
		// WARDYN_GROUNDTRUTH_TOKEN. The token grants ONLY audit-write on
		// POST /api/v1/internal/groundtruth — it can never mint or approve
		// (those endpoints verify aud="wardyn-internal"). Fail-closed: minting
		// requires the identity provider; the token has the provider's standard
		// 1h TTL (operators re-mint on rotation).
		printGroundtruthToken: flagBool("print-groundtruth-token", "WARDYN_PRINT_GROUNDTRUTH_TOKEN", false, "mint and print a host-sensor token for wardyn-tetragon-ingest, then exit (default false)"),

		// genAgeKey, when set, prints a freshly-generated hybrid post-quantum age
		// identity (AGE-SECRET-KEY-PQ-1...) to stdout and exits — BEFORE any DSN/DB work — so
		// `docker run --rm wardyn/wardynd:local -gen-age-key` can mint a durable
		// WARDYN_AGE_KEY with no Postgres.
		genAgeKey: flagBool("gen-age-key", "WARDYN_GEN_AGE_KEY", false, "generate a fresh hybrid post-quantum age identity (AGE-SECRET-KEY-PQ-1...) to stdout for WARDYN_AGE_KEY, then exit; no Postgres required (default false)"),

		ha: flagBool("ha", "WARDYN_HA", false, "multi-replica mode: skip the single-instance lock so several wardynd replicas can serve one database. Refused unless the runner is Kubernetes and the recording store is pg or off; the Helm chart sets it with ha.enabled (default false)"),

		// flag.Bool, NOT flagBool: removed, no env pair — see the struct field.
		allowMultiInstance: flag.Bool("allow-multi-instance", false, "removed in 0.8.6; boot is refused with a pointer to WARDYN_HA (default false)"),

		// flag.String, NOT flagEnv: no env pair by design — see the struct field.
		// The backquoted word is deliberate: flag.PrintDefaults renders the first
		// one in a usage string as the argument placeholder ("-rotate-age-key path").
		rotateAgeKey: flag.String("rotate-age-key", "", "maintenance mode, daemon must be stopped: mint a new age identity, rewrap every stored secret's data key from "+
			"WARDYN_AGE_KEY's key to it in one transaction, replace the key file at `path` (previous kept as <path>.bak), then exit. "+
			"That file must already hold the current identity as a bare AGE-SECRET-KEY-... line; see docs/operations/secrets-and-keys.md"),

		// flag.Bool, NOT flagBool: no env pair by design — see the struct field.
		rotateGatewayIdentityKey: flag.Bool("rotate-gateway-identity-key", false, "maintenance mode, every replica must be stopped: make a new AI gateway identity signing key and client certificate CA, "+
			"publish the old ones until what they signed has expired, write a secret.rekey audit row for each, then exit. See docs/operations/secrets-and-keys.md (default false)"),
		rotateAuditReceiptKey: flag.Bool("rotate-audit-receipt-key", false, "maintenance mode, every replica must be stopped: make a new audit checkpoint signing key, "+
			"keep every old public key so old checkpoints still verify, write a secret.rekey audit row, then exit (default false)"),
		retirePrevious: flag.Bool("retire-previous", false, "with -rotate-gateway-identity-key or -rotate-audit-receipt-key only, the recovery from a stolen key: "+
			"the gateway key publishes the new key alone from now on, so nothing the old keys signed verifies once a gateway refetches (calls in flight fail until then); "+
			"the audit key marks the replaced key retired, so wardyn audit verify fails every checkpoint it signed. See docs/operations/secrets-and-keys.md (default false)"),

		// flag.Bool/flag.String, NOT the env helpers: no env pair by design.
		migrateSecrets: flag.Bool("migrate-secrets", false, "maintenance mode, safe while a daemon serves: move every stored secret to the store -to names, one row at a time, then exit; idempotent and resumable. See docs/operations/secrets-and-keys.md (default false)"),
		migrateTo:      flag.String("to", "", `target of -migrate-secrets: "vaultkv", "azurekv" or "local"`),
		reconcile:      flag.Bool("reconcile", false, "maintenance mode: list the pointer rows and the external store side by side, report pointers without values and values without pointers, then exit, non-zero on any; deletes nothing (default false)"),
		migrateOnly: flag.Bool("migrate-only", false, "maintenance mode, every other wardynd must be stopped: run the schema migration alone on the connection that holds the single-instance lock, then exit without serving. "+
			"Refuses (exit 3) while that lock is held or any other client is connected to the database; exit 1 when the migration fails. "+
			"Connects with WARDYN_PG_MIGRATE_DSN when set, bounded by WARDYN_MIGRATE_TIMEOUT. See docs/OPERATIONS.md, \"Stopped-writer upgrade\" (default false)"),
		auditSplitLegacy: flag.Bool("audit-split-legacy", false, "maintenance mode, every other wardynd must be stopped: split the one legacy audit partition that holds all pre-0.8.6 history into seq-contiguous monthly ranges that retention can drop one at a time, without changing a row hash, then exit without serving. "+
			"Dump the database first. Refuses (exit 3) while the single-instance lock is held, any other client is connected, or the connected role is not the migrator; "+
			"exit 1 when the split fails, and then nothing was changed. Connects with WARDYN_PG_MIGRATE_DSN when set, bounded by WARDYN_MIGRATE_TIMEOUT. See docs/OPERATIONS.md, \"Split the pre-0.8.6 audit history\" (default false)"),
		rewrap: flag.Bool("rewrap", false, "maintenance mode: in one transaction, rewrap every stored secret's data key onto the key a write uses today (its purpose's local key, or the WARDYN_KEK=transit, azurekv or awskms key, "+
			"at its latest version where the key service has versions), then exit; values are never decrypted. See docs/operations/secrets-and-keys.md (default false)"),
		rewrapRetirePlatformKey: flag.Bool("rewrap-retire-platform-key", false, "with -rewrap only: move the signing, session and SSH host keys off the "+
			"WARDYN_VAULT_TRANSIT_KEY_PLATFORM or WARDYN_AZURE_KEK_KEY_PLATFORM key (it must be named, and is read only) onto the key a write uses today, the "+
			"WARDYN_KEK key service's key or the local key, then exit. Afterwards unset that platform setting. "+
			"See docs/operations/secrets-and-keys.md (default false)"),
		rewrapAdoptBootKeys: flag.Bool("rewrap-adopt-boot-keys", false, "with -rewrap only: you attest that no boot key has been adopted onto the platform key "+
			"(WARDYN_VAULT_TRANSIT_KEY_PLATFORM, WARDYN_AZURE_KEK_KEY_PLATFORM or WARDYN_PLATFORM_KEY_FILE) yet, so the signing, session and SSH host keys still under "+
			"the credential key or the age key may be moved onto it. Run it once, when you first turn the platform key on. Without it, "+
			"-rewrap refuses a boot key under any other key. See docs/operations/secrets-and-keys.md (default false)"),
		rewrapPrincipalKeys: flag.Bool("rewrap-principal-keys", false, "maintenance mode, safe while a daemon serves: move every person's stored credential from the credential key into an envelope under that person's own principal key (enc_version 3), "+
			"one row at a time, then exit; idempotent and resumable, and values are never decrypted. Boot keys, the operator namespace and external-store pointers are untouched. "+
			"Separate from -rewrap, which rotates the root key. See docs/operations/secrets-and-keys.md (default false)"),
		recoveryInventory:       flag.Bool("recovery-inventory", false, "maintenance mode: print the recovery set's items as JSON, each with where it lives for this deployment, then exit. Opens no connection and reads no key (docs/design/0.9/recovery-set.md; default false)"),
		recoveryManifest:        flag.Bool("recovery-manifest", false, "maintenance mode, every other wardynd must be stopped: write manifest.json into -recovery-set, tying the database snapshot to the staged spool, then exit (default false)"),
		recoveryVerify:          flag.Bool("recovery-verify", false, "maintenance mode, every other wardynd must be stopped: check that the database at WARDYN_PG_DSN and the staged spool in -recovery-set are the pair the manifest recorded, then exit (default false)"),
		recoveryRehearse:        flag.Bool("recovery-rehearse", false, "maintenance mode: check a restored database (WARDYN_REHEARSE_PG_DSN) against the recovery set in -recovery-set, with the deployment's keys in the environment, then exit: 0 pass, 3 refused, 4 fail, 5 incomplete (default false)"),
		recoverySet:             flag.String("recovery-set", "", "directory of the recovery set that -recovery-manifest writes and -recovery-verify and -recovery-rehearse read"),
		vault:                   registerVaultFlags(),
		hostCapacity:            registerHostCapacityFlags(),
		preflightRatePerMin:     flagIntEnv("preflight-rate-per-min", "WARDYN_PREFLIGHT_RATE_PER_MIN", 20, "POST /runs/preflight calls one person may make per minute (burst 5); 0 turns the limit off. The admin token is exempt"),
		policyPreviewRatePerMin: flagIntEnv("policy-preview-rate-per-min", "WARDYN_POLICY_PREVIEW_RATE_PER_MIN", 60, "POST /runs/policy-preview calls one person may make per minute (burst 15); 0 turns the limit off. The admin token is exempt"),
		azure:                   registerAzureFlags(),

		sshListen:        flagEnv("ssh-listen", "WARDYN_SSH_LISTEN", "", `SSH gateway listen address, e.g. ":2222". Empty (default) disables the gateway entirely`),
		uiListen:         flagEnv("ui-sandbox-listen", "WARDYN_UI_SANDBOX_LISTEN", "", `UI-sandbox gateway listen address, e.g. ":8081". Empty (default) disables the gateway entirely; must differ from -listen`),
		uiAdvertise:      flagEnv("ui-sandbox-advertise", "WARDYN_UI_SANDBOX_ADVERTISE", "", "externally-reachable base URL of the UI-sandbox gateway, published on /healthz for the console's Open button; advisory only"),
		uiSessionTTL:     flagDuration("ui-sandbox-session-ttl", "WARDYN_UI_SANDBOX_SESSION_TTL", 8*time.Hour, "how long a UI-sandbox relay session cookie stays usable (duration)"),
		uiStripCookies:   flagEnv("ui-sandbox-strip-cookies", "WARDYN_UI_SANDBOX_STRIP_COOKIES", "", `inbound cookie policy for the UI-sandbox gateway: "allow:<names>" forwards only those cookies to a sandbox app, "deny:<names>" strips them (comma-separated names, "prefix*" for a prefix). Empty (default) forwards every cookie but wardyn_*`),
		uiOriginTemplate: flagEnv("ui-sandbox-origin-template", "WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE", "", `optional per-run origin for the UI-sandbox gateway, e.g. "https://run-{run}.ui.example.com" (needs wildcard DNS and certificate); must contain {run}. Empty (default) shares one origin across every run`),
		metricsListen:    flagEnv("metrics-listen", "WARDYN_METRICS_LISTEN", "", `plain-HTTP listen address that serves only GET /metrics with no credential, for a scraper that sends none, e.g. ":9464". Empty (default) disables it; must differ from -listen, -internal-listen, -ssh-listen and -ui-sandbox-listen`),

		sshBindEarly:           flagBool("ssh-bind-early", "WARDYN_SSH_BIND_EARLY", false, "bind the SSH gateway before the background workers start; if its port is taken, keep booting and stop advertising SSH on /healthz instead of only logging at accept time (default false)"),
		sshAdvertise:           flagEnv("ssh-advertise", "WARDYN_SSH_ADVERTISE", "", `externally-reachable host[:port] for the SSH gateway, shown in the run-detail Connect pane; advisory only. Empty (default) publishes no address, so "wardyn run ssh" refuses`),
		sshTickets:             flagBool("ssh-tickets", "WARDYN_SSH_TICKETS", false, "let a person reach a run over the SSH gateway with no registered key: wardyn run ssh, exec, forward and editor and wardyn sync take a 30-second single-use ticket minted at POST /runs/{id}/attach/ticket and connect through GET /runs/{id}/ssh; needs the gateway on (WARDYN_SSH_LISTEN). Off (default): SSH needs a registered key"),
		oidcSessionTTL:         flagDuration("oidc-session-ttl", "WARDYN_OIDC_SESSION_TTL", 0, "how long a console session lasts from sign-in, instead of ending at the ID token's expiry (duration; 0 = the ID token's expiry; at most 24h)"),
		sessionLife:            registerSessionLifeFlags(),
		outage:                 registerOutageFlags(),
		cliSignIn:              registerCLISignInFlags(),
		sshProxyCommand:        flagEnv("ssh-proxy-command", "WARDYN_SSH_PROXY_COMMAND", "", `ssh ProxyCommand published on /healthz for people to reach the SSH gateway through a TLS-terminating listener on 443; the console and "wardyn run ssh" show it, the daemon never runs it. No control characters, newlines or single quotes; at most 512 bytes. Empty (default) publishes none`),
		roleStampTTL:           flagDuration("role-stamp-ttl", "WARDYN_ROLE_STAMP_TTL", 0, "how old an API token's or console session's role stamp may be before its owner must sign in again (duration; 0 = off)"),
		governanceChangeTTL:    flagDuration("governance-change-ttl", "WARDYN_GOVERNANCE_CHANGE_TTL", 72*time.Hour, "how long a governance change held for a second human (WARDYN_GOVERNANCE_SECOND_HUMAN) waits for approval before it expires (duration; must be positive)"),
		governanceMinApprovals: flagIntEnv("governance-min-approvals", "WARDYN_GOVERNANCE_MIN_APPROVALS", 0, "the fewest distinct people who must approve a held governance change, integer 1 to 9; unset or 0 (default) keeps one approval. Independent of WARDYN_GOVERNANCE_SECOND_HUMAN; a change already proposed keeps the count it was held with"),
		syncDeny:               flagEnv("sync-deny", "WARDYN_SYNC_DENY", "", "comma-separated ignore patterns (git's syntax) that 'wardyn sync' leaves out on top of every .gitignore and .wardynignore, and that no ignore file can take back, e.g. '.env*,*.pem'; at most 64 patterns of 256 bytes, no control characters. Empty (default) adds none"),
		sshMaxSessionsPerRun:   flagIntEnv("ssh-max-sessions-per-run", "WARDYN_SSH_MAX_SESSIONS_PER_RUN", 8, "most concurrent SSH channels (shell, exec, sftp, -L forward) one run may hold across every connection, integer 1 to 64; wardyn-sync channels have their own cap of 2"),
		sshPostQuantum:         flagEnv("ssh-post-quantum", "WARDYN_SSH_POST_QUANTUM", "", "the SSH gateway's key exchanges: report (default) offers mlkem768x25519-sha256 first with classical fallbacks; require offers mlkem768x25519-sha256 only, so a client without it is refused; refused on a FIPS build"),
		sshChannels:            flagEnv("ssh-channels", "WARDYN_SSH_CHANNELS", "", "comma list of the SSH channel kinds the gateway serves: shell, exec, sftp, forward; sftp also covers wardyn sync and exec also covers POST /runs/{id}/exec. Empty (default) serves all four"),
		sshMaxConns:            flagIntEnv("ssh-max-connections", "WARDYN_SSH_MAX_CONNECTIONS", api.DefaultSSHMaxConnections, "most authenticated SSH gateway connections open at once, per replica (integer, at least 1); one authenticated over it is closed"),
		sshPerPrincipal:        flagIntEnv("ssh-max-connections-per-principal", "WARDYN_SSH_MAX_CONNECTIONS_PER_PRINCIPAL", 0, "most authenticated SSH gateway connections one person may hold, per replica (integer; 0 = 8 with single sign-on, else all of WARDYN_SSH_MAX_CONNECTIONS); one over it is told why and closed"),
		sshPerSource:           flagIntEnv("ssh-max-handshakes-per-source", "WARDYN_SSH_MAX_HANDSHAKES_PER_SOURCE", api.DefaultSSHMaxHandshakesPerSource, "most SSH gateway connections one source address may have handshaking at once, per replica (integer, at least 1); one over it is closed before any byte"),
		sshMaxHandshakes:       flagIntEnv("ssh-max-handshakes", "WARDYN_SSH_MAX_HANDSHAKES", api.DefaultSSHMaxHandshakes, "most SSH gateway connections handshaking at once, per replica, from every source together (integer, at least 1); one over it is closed before any byte"),
		localFolderSeedWait:    flagDuration("local-folder-seed-wait", "WARDYN_LOCAL_FOLDER_SEED_WAIT", api.DefaultLocalFolderSeedWait, "how long a run with a local folder holds its agent for the folder's first 'wardyn sync' before it fails, never past the run's own end (duration, positive)"),
		computerFolders:        flagBool("computer-folders", "WARDYN_COMPUTER_FOLDERS", false, "let a run take a folder from its creator's own folder-only runner ('wardyn-runnerd serve --substrate folders'), which Wardyn seeds before the agent starts (default false)"),
		sshRoleTTL:             flagDuration("ssh-role-ttl", "WARDYN_SSH_ROLE_TTL", 24*time.Hour, "how stale a registered SSH key's admin-override stamp may be before the gateway refuses it (duration)"),
		apiTokenMaxTTL:         flagDuration("api-token-max-ttl", "WARDYN_API_TOKEN_MAX_TTL", 0, "longest lifetime a newly minted API token may have; a mint that asks for none gets this, one that asks for more is clamped to it (duration; 0 = no cap)"),
		serviceTokenMaxTTL:     flagDuration("service-token-max-ttl", "WARDYN_SERVICE_TOKEN_MAX_TTL", 0, "longest lifetime a token minted for a service identity may have, in place of -api-token-max-ttl, which it may exceed (duration; 0 = off; at most 2160h, 90 days)"),
		serviceTokenWarnDays:   flagIntEnv("service-token-expiry-warn-days", "WARDYN_SERVICE_TOKEN_EXPIRY_WARN_DAYS", 14, "how many days before a service identity's API token expires an audit row warns of it, once per token (integer; 0 = off; at most 90)"),
		allowUnknownMigrations: flagBool("allow-unknown-migrations", "WARDYN_ALLOW_UNKNOWN_MIGRATIONS", false, "BREAK-GLASS: boot even though the database records migrations this wardynd does not ship (a newer wardynd migrated it). Normally refused — a downgrade is unsupported; restore the pre-upgrade dump instead"),
	}
	flag.Parse()

	// internal/api reads its env toggles per request; a garbage value in one
	// exits 2 here, in every auth mode, rather than on the first request.
	api.ValidateEnvToggles()
	cliutil.EnvBool(types.EnvReserveEditors, false)
	cliutil.EnvBool(types.EnvKubectlCLI, false)

	// An empty -listen/WARDYN_LISTEN is not a bind — see normalizeListenAddr.
	// Done HERE, once, so every listen classifier and the http.Server itself
	// read the same real address instead of net/http's implicit 0.0.0.0:80.
	pinListenFlags(f)

	finalizeBootFlags(f)
	return f
}

// finalizeBootFlags applies the post-parse fallbacks and file-backed secret
// resolution parseBootFlags itself has no funlen budget left for.
func finalizeBootFlags(f *bootFlags) {
	// <VAR>_FILE twins resolve here, with the rest of the flag/env reading,
	// so every caller — -rotate-age-key included — sees one resolved value. A
	// bad file is a malformed setting like a bad flag, so it exits here the way
	// flag.Parse does, with main's own fatal line (run() has no cyclomatic
	// budget left for another early return).
	exitOnBadSecretFiles(f)
	exitOnGovernanceFlags(f)
	exitOnBadCheckpointInterval(f)
	exitOnRequireHybridInFIPS(f)
	exitOnBadPortRule(f)
	warnBadStaleCredentialMax(os.Getenv("WARDYN_PROXY_STALE_CREDENTIAL_MAX"))
	exitOnBadDesktopSignins(f)
	exitOnBadBrowserLockdown(f)
	exitOnBadStartAfterReadback(f)
	exitOnBadRunUsage(f)
	exitOnBadServiceTokenMaxTTL(f)
	exitOnBadServiceTokenExpiryWarnDays(f)
}

// exitOnBadServiceTokenMaxTTL exits on a WARDYN_SERVICE_TOKEN_MAX_TTL validateServiceTokenMaxTTL refuses.
func exitOnBadServiceTokenMaxTTL(f *bootFlags) {
	if err := validateServiceTokenMaxTTL(orZero(f.serviceTokenMaxTTL)); err != nil {
		slog.Error("wardynd: fatal", slog.Any("err", err))
		os.Exit(1)
	}
}

// validateServiceTokenMaxTTL refuses a negative WARDYN_SERVICE_TOKEN_MAX_TTL and one above the 90-day maximum
// a service token can have; 0 is off.
func validateServiceTokenMaxTTL(d time.Duration) error {
	if d < 0 || d > api.MaxServiceTokenTTL {
		return fmt.Errorf("refusing to start: WARDYN_SERVICE_TOKEN_MAX_TTL is %s; it must be 0 (off) or positive and at most 2160h (90 days)", d)
	}
	return nil
}

// exitOnBadSecretFiles is parseBootFlags' <VAR>_FILE resolution, extracted
// because that function sits at the funlen ratchet.
func exitOnBadSecretFiles(f *bootFlags) {
	if err := resolveSecretFiles(secretFileSettings(f)); err != nil {
		slog.Error("wardynd: fatal", slog.Any("err", err))
		os.Exit(1)
	}
}

// demoAdminToken is the admin bearer the compose stack and the docs ship
// (deploy/compose/docker-compose.yaml, docs/TRY-IT.md, docs/sdk.md, docs/ENV.md).
// It is published, therefore not a secret — the analogue of knownPublicAgeKeys.
const demoAdminToken = "demo-admin-token"

// minAdminTokenLen is the shortest WARDYN_ADMIN_TOKEN boot accepts on a bind that is not loopback: the
// bearer is the super-admin credential and every peer that can reach the port may guess at it.
const minAdminTokenLen = 32

// adminTokenStrengthRefusal refuses a WARDYN_ADMIN_TOKEN shorter than minAdminTokenLen when the listen
// address is not loopback-only. The published demo token keeps its own handling (resolveLocalMode: refused
// on a specific routable bind, a warning otherwise), and a loopback bind is reachable from this computer only.
func adminTokenStrengthRefusal(token, listen string) error {
	token = strings.TrimSpace(token)
	if token == "" || token == demoAdminToken || len(token) >= minAdminTokenLen || listenIsLoopback(listen) {
		return nil
	}
	return fmt.Errorf("refusing to start: WARDYN_ADMIN_TOKEN is %d bytes but the listen address %q is not loopback-only — "+
		"the admin token is the super-admin credential and is reachable by anything that can connect, so it must be at least %d bytes; "+
		"set a longer secret (e.g. `openssl rand -hex 32`) or bind loopback", len(token), listen, minAdminTokenLen)
}

// resolveAWSSignIn reads WARDYN_AWS_SIGNIN (api.ResolveAWSSignIn) and refuses boot for a value that is
// neither server nor sandbox.
func resolveAWSSignIn(f *bootFlags) (bool, error) {
	if f.awsSignIn == nil {
		return api.ResolveAWSSignIn("")
	}
	server, err := api.ResolveAWSSignIn(*f.awsSignIn)
	if err != nil {
		return false, fmt.Errorf("refusing to start: %w; set it to server or sandbox, or leave it empty for %s", err, api.AWSSignInFlagDefault)
	}
	return server, nil
}
