// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command wardynd is the Wardyn control plane: REST API, embedded web UI,
// policy engine, approval FSM, token broker, and audit ingest. Postgres is the
// ONLY required dependency. It contains zero target-specific code — sandboxes
// are dispatched through the runner.Runner interface (docker driver optional).
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adorunpat"
	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/hostcapacity"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/livebus"
	"github.com/cjohnstoniv/wardyn/internal/nodump"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/keydomain"
	secretstorepg "github.com/cjohnstoniv/wardyn/internal/secretstore/pg" // also registers the "pg" secret store
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/storehealth"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Secret names seeded/used at boot.
const (
	secretSigningKey   = "wardyn-signing-key"    // embedded identity ES256 PEM
	secretGitHubAppID  = "github-app-id"         // GitHub App numeric id
	secretGitHubAppKey = "github-app-key"        // GitHub App PEM private key
	secretSessionKey   = "wardyn-session-key"    // OIDC session-cookie HMAC key (32 bytes)
	secretSSHHostKey   = "wardyn-ssh-host-key"   // SSH gateway ed25519 host key PEM
	secretUISessionKey = "wardyn-ui-session-key" // UI-sandbox relay cookie HMAC key (32 bytes)
	secretRunConfigKey = "wardyn-run-config-key" // seals each run's stored proxy config (32 bytes, #1176)
)

// secretGatewayIdentityKey holds the keys that sign an AI gateway's run identity
// token (internal/gatewayidentity): the current key and the previous one's public half.
const secretGatewayIdentityKey = "wardyn-gateway-identity-key"

// secretGatewayClientCA holds the CA that signs a run's AI gateway client certificate
// (internal/gatewayidentity's Authority): its key, its certificate and the previous certificate.
const secretGatewayClientCA = "wardyn-gateway-client-ca"

// secretAuditReceiptKey holds the Ed25519 key that signs audit checkpoints (internal/auditsign): the current
// key and every previous one's public half.
const secretAuditReceiptKey = "wardyn-audit-receipt-key"

// Host-sensor (eBPF ground-truth) token parameters. The audience MUST match the
// api package's groundtruthAudience (kept in sync as a literal because that
// const is unexported). The sentinel run id is fixed: the host sensor is
// host-scoped, not per-run, and the ground-truth auth middleware verifies only
// the audience (it ignores the run claims).
const (
	groundtruthAudience  = "wardyn-groundtruth"
	groundtruthSensorSub = "wardyn-tetragon-ingest"
)

// groundtruthSensorRunID is the fixed sentinel run id the host-sensor token is
// bound to (uuid.Nil): the sensor is host-scoped, not per-run.
var groundtruthSensorRunID = uuid.Nil

func main() {
	// First, before any credential is read: no core dump, no same-uid ptrace.
	if err := nodump.Disable(); err != nil {
		slog.Error("wardynd: fatal", slog.Any("err", err))
		os.Exit(1)
	}
	if err := run(); err != nil {
		slog.Error("wardynd: fatal", slog.Any("err", err))
		os.Exit(exitCodeOf(err))
	}
}

// run is wardynd's boot sequence: one linear ordered chain (validate config →
// connect+migrate → build secrets/identity/broker/approvals/runner →
// construct the Server → start background workers → serve) where each
// phase's ORDER is load-bearing (e.g. the runner must exist before the
// Server is constructed with it). Each phase already lives in its own helper
// (validateConfig, connectAndMigrate, buildAuditChain, buildSecretStore,
// buildRunnerFromFlags, buildOptionalFeatures, startBackgroundWorkers,
// startSSHGateway, serveAndShutdown, …) — this function is the one place the
// sequencing itself can be audited top-to-bottom. Low branching (passes
// gocyclo/gocognit), just long.
//
//nolint:funlen // Deliberate: see the doc comment above — one linear ordered boot sequence kept in one scope on purpose, each phase already extracted into its own helper.
func run() error {
	f := parseBootFlags()
	modelUsageOff := modelUsageOffFromEnv(os.Getenv("WARDYN_MODEL_USAGE"))

	// -gen-age-key: EARLY EXIT before validateConfig / any DB or pool work, so it
	// needs no DSN. Mirrors the -print-groundtruth-token early-exit pattern.
	if *f.genAgeKey {
		return genAndPrintAgeKey(os.Stdout)
	}

	// -rotate-age-key: MAINTENANCE MODE, another early exit — it rewraps the
	// secret store's data keys and returns, never serving. Ahead of validateConfig on
	// purpose: those rules (TLS posture, bind routability, plaintext listen) all
	// govern SERVING, and a rotation run under the deployment's own environment
	// must not be refused over a listener it never opens. See rotateAgeKeyMode.
	// -migrate-secrets / -reconcile (store mode) are early exits for the same
	// reason; maintenance runs the gateway identity rotation, then maintenanceMode dispatches all three.
	if ran, err := f.maintenance(); ran {
		return err
	}

	// Validate + derive the TLS/DSN posture from the resolved flag/env values,
	// then (resolveTLSPosture, boot_serve.go) load the built-in TLS keypair
	// when TLS is enabled — combined into resolveTLSPosture, rather than a
	// branch of its own here, so run() keeps this single err-check instead of
	// gaining one (run()'s cyclomatic budget is already at golangci-lint's
	// gocyclo ceiling; see boot_deps.go's warnAllowUnknownMigrations for the
	// same reasoning). validateConfig itself stays a pure, disk-free helper —
	// DSN required, TLS cert+key both-or-neither, Secure-cookie derivation —
	// unit-testable without standing up the whole daemon; the key's mode
	// check goes through the same shared _FILE rule every other secret file
	// uses (loadTLSConfig, boot_serve.go).
	posture, err := resolveTLSPosture(*f.dsn, *f.tlsCert, *f.tlsKey, *f.listen, *f.tlsTerminated, *f.allowPlaintextListen)
	if err != nil {
		return err
	}
	// The flag-only posture refusals (UI-sandbox gateway, HYBRID BOOT's org
	// control plane — issue #100) validate here, beside validateConfig and
	// before connectAndMigrate, rather than waiting for the daemon to stand up
	// migration, secrets, identity, the broker and the runner first. See
	// validateBootPosture's own doc comment (boot_posture.go) for why
	// validateMemberModePosture is NOT in this list.
	if err := validateBootPosture(f, posture); err != nil {
		return err
	}

	// Parse the agent images map at boot so a malformed value fails closed
	// immediately rather than silently using the convention for all agents.
	// Extracted into parseBootImages (boot_agent_images.go): run()'s cyclomatic
	// budget is full.
	agentImages, agentImageVariants, proxyImageByArch, err := parseBootImages(f)
	if err != nil {
		return err
	}

	// LOCAL HOST MODE posture (fail closed on a routable no-auth bind); see
	// resolveLocalMode for the full rules + the host-mode Bedrock auto-detect.
	lm, err := resolveLocalMode(f)
	if err != nil {
		return err
	}

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Corporate CA trust (WARDYN_TRUSTED_CA_FILE): additive to the system roots
	// for wardynd's OWN outbound TLS (installTrustedCA mutates the shared
	// http.DefaultTransport every package here dials through — see
	// internal/broker's GitHub App transport, internal/auth/oidc's issuer
	// rewrite transport, and the audit webhook sink). The proxy sidecar and the
	// sandbox get the SAME pemBundle forwarded at dispatch time (api.Config
	// below); see trusted_ca.go. Refuse boot on error: an operator-typed trust
	// boundary that fails to parse must not silently fall back to a narrower one.
	// installTrustedCA + WARDYN_DAEMON_PROXY_URL then mutate the shared http.DefaultTransport in place, and
	// the service grant's transport comes out — see loadBootTrust and installBootTransport (kept out of run(),
	// which is low-branching).
	trustedCAPEM, serviceGrantTr, alwaysRt, err := loadBootTrust(f)
	if err != nil {
		return err
	}
	// After the transport, which image admission's registry client copies (image_admission.go).
	imageAdmission, err := newImageAdmitter(os.Getenv)
	if err != nil {
		return err
	}
	// (Validated before the DB connect on purpose: a typo'd path fails in
	// milliseconds instead of after a 30s connect budget.)

	// Connect + migrate (Postgres is the only required dependency). See
	// connectAndMigrate for the WARDYN_PG_MIGRATE_DSN role-split (DDL protection)
	// and the separate connect/migrate timeout budgets — a fixed 30s
	// bounds the connect, -migrate-timeout/WARDYN_MIGRATE_TIMEOUT (default 5m)
	// bounds db.Migrate so a slow migration doesn't crash-loop the upgrade.
	pool, err := connectAndMigrate(rootCtx, *f.dsn, *f.migrateDSN, 30*time.Second, *f.migrateTimeout, *f.allowUnknownMigrations)
	if err != nil {
		return err
	}
	// After the secret store's clean-ups: a boot step that fails right after a Put
	// (a boot key, a device credential) exits here, and pool.Close alone would cut a
	// clean-up that has not taken its connection. Once the shutdown sequence has
	// waited for them, this waits only until that wait's deadline (cleanUpWaitAfterServe).
	var cleanUpsBy time.Time
	defer func() { secretstorepg.CloseAfterCleanUps(pool, cleanUpWaitAfterServe(cleanUpsBy)) }()

	// One instance per database, enforced at RUNTIME — the Helm chart's
	// replicas>1 refusal is render-time only. Claimed here, immediately after
	// the pool exists and before anything registers process-local state, and
	// held until shutdown. See claimSingleInstance for the ceiling.
	releaseInstance, err := claimSingleInstanceFor(rootCtx, pool, f)
	if err != nil {
		return err
	}
	defer releaseInstance()

	// SecretRegistry: process-wide secret masking registry. Minted github_token
	// values and resolved api_key injection values are registered here so they
	// can be masked ("<secret-hidden>") from PTY/asciicast captures and audit
	// event fields before they leave the control-plane process. Constructed early
	// so the identity provider and broker mask their audit events too.
	maskReg := secretmask.NewRegistry()
	// The masked + fanned-out + spooling recorder chain shared by EVERY audit
	// writer (API, broker, identity, approvals, sweeper) — see buildAuditChain.
	denials := &audit.DenialCoalescer{}
	maskScopes := &maskScope{}
	sealSrc := newAuditSealSource(sealModeOf(f)) // validated by validateBootPosture above
	maskedRec, fan, auditSpool, auditDrainRec, err := buildAuditChain(rootCtx, *f.auditSinks, *f.auditSpool, *f.auditSource, pool, maskReg, sealSrc, serveChain{scope: maskScopes, denials: denials})
	if err != nil {
		return err
	}
	if err := startApprovalNotify(rootCtx, *f.approvalNotify, pool, maskedRec, maskReg, *f.approvalExpiryAfter,
		notifyDeadAudit(pool, maskingRecorder{reg: maskReg, scope: maskScopes}, sealSrc, siemSink(fan))); err != nil {
		return err
	}

	// Secret store (pluggable seam; default "pg" = envelope-encrypted Postgres
	// rows), wrapped so every read is audited once (secretstore.Audited).
	// Returned only after its v0 rows are converted, so the boot-key reads
	// below never see one. rootCtx, not bootCtx: the conversion is one
	// all-or-nothing transaction over the whole table.
	secrets, err := openSecretStore(rootCtx, pool, f, maskedRec)
	if err != nil {
		return err
	}
	// bootCtx bounds the REST of the boot sequence (the boot-key reads, signing-key load,
	// optional features). It starts once the secret store is open: opening it can convert rows
	// or prove key domains for longer than this budget, under rootCtx, and must not use it up.
	bootCtx, cancel := context.WithTimeout(rootCtx, 30*time.Second)
	defer cancel()
	// The key-domain service behind /key-domains: the domains the file
	// declares (already built and proven by the store above), and the
	// assignments that place a person's next principal key.
	domainFile, err := keydomain.Load(*f.vault.keyDomainsFile)
	if err != nil {
		return err
	}
	keyDomains := keydomain.NewService(pool, domainFile.Names())
	keyDomainKeys := domainFile.KeyDescriptions()

	// Boot keys: created under a lock that serializes replicas (#754).
	bootKeys := newBootKeyStore(secrets, pool, *f.ha)
	// What is sealed under the secret store's per-subject keys: the run masking
	// manifests (what each run was given, so a restarted or second wardynd masks
	// it and the doors refuse a run they cannot prove masked) and the audit
	// fields WARDYN_AUDIT_SEAL seals, whose recorder was built before the store.
	maskManifests, maskStore, err := armSubjectKeyed(bootCtx, pool, secrets, maskReg, maskScopes, sealSrc, bootKeys)
	if err != nil {
		return err
	}
	// Another replica's erasure fences a manifest this one holds: drop it at the
	// background cadence instead of waiting for a door to ask.
	maskStore.OnBackgroundRead(maskManifests.DropFenced)
	maskStore.Start(rootCtx)
	// The live state replicas share (ha-l2.4): the notices they send each other over NOTIFY, and
	// each minted_pat run's token, sealed under the owner's key, in Postgres.
	liveBus := livebus.New(pool, uuid.NewString())
	liveBus.Start(rootCtx)
	adoRunPATs := adorunpat.New(pool, subjectKeysOf(secrets))

	// Embedded identity provider: signing key persisted in the secret store,
	// generated on first boot. The pg-backed revocation store is the kill-switch
	// denylist (identity_revocations).
	signKey, err := loadOrCreateSigningKey(bootCtx, bootKeys)
	if err != nil {
		return err
	}
	// Identity provider (pluggable seam; default "embedded"). pgRevocations is the
	// pg-backed kill-switch denylist, supplied to whichever provider is selected.
	idp, err := newIdentityProvider(*f.identitySel, *f.runnerSel, identity.Deps{
		SigningKey:  signKey,
		TrustDomain: *f.trustDomain,
		Revocations: &pgRevocations{pool: pool},
		Audit:       maskedRec,
		Bindings:    pgTokenBindings{pg: store.NewPG(pool)},
		BootCtx:     bootCtx,
	})
	if err != nil {
		return fmt.Errorf("identity provider: %w", err)
	}

	// Host-sensor token minting (-print-groundtruth-token). Mint a token bound
	// to the SEPARATE aud="wardyn-groundtruth" so the eBPF/Tetragon ingest
	// sidecar can authenticate to POST /api/v1/internal/groundtruth. The token
	// is audit-write-only by construction: the mint/approval endpoints verify
	// aud="wardyn-internal" and reject this audience. We bind it to a fixed
	// sentinel run id (it is host-scoped, not per-run); the ground-truth auth
	// middleware ignores the run claims and checks only the audience. Print and
	// exit so this slots cleanly into a compose token-seeding step.
	if *f.printGroundtruthToken {
		return printGroundtruthToken(rootCtx, idp)
	}

	// Token broker: GitHub minter only when the App credentials are present;
	// otherwise github_token grants fail closed at mint with a clear error.
	// The broker shares maskedRec so its credential.* events fan out to SIEM.
	gh, ghListFiles := buildGitHubMinters(secrets, store.NewPG(pool))
	brk := buildBroker(pool, secrets, maskedRec, idp, gh, maskReg, *f.trustDomain, fan, func(ctx context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
		return prepareRunnerAudit(ctx, ev, maskingRecorder{reg: maskReg, scope: maskScopes}, sealSrc)
	})
	// The rows the database writes itself (a key destroy here, the retention rows below) go to the
	// same sinks after their commit.
	siem := siemSink(fan)
	armKeyDestroySIEM(secrets, siem)

	// Approval FSM service (adapter over internal/approval + internal/store).
	// FIX #5: wired with maskedRec (masked + SIEM fanout), matching idp/broker —
	// approval.decide events now reach file/webhook/syslog sinks, not just Postgres.
	// Its store carries the SIEM sink too: the rows it writes inside its own
	// transactions (a held push's path list row among them) reach the sinks
	// after their commit, as the server store's do.
	approvalPG := store.NewPG(pool)
	approvalPG.SIEM = siem
	approvals := &approvalService{st: approvalStore{PG: approvalPG, rec: maskedRec}}

	// Member local_dir + user-drive mount ceilings (the section-(c) ceiling and
	// its one-level-up sibling). Parsed at boot so a malformed root fails closed
	// here rather than at a member's first onboarding. O4: a root of "/" or
	// $HOME is permitted but WARNED about, matching the LocalMode
	// unspecified-bind warn precedent. Ahead of the runner because the drive
	// roots are substrate config — the docker driver re-checks a host_path
	// drive's resolved real path against them at bind time.
	memberMounts, driveHostRoots, err := parseMountCeilings(f)
	if err != nil {
		return err
	}

	// Runner (optional): "none" or a self-registered substrate (the docker
	// substrate registers itself only under the "docker" build tag), with
	// fail-closed confinement pins. The pg-backed RefStore makes the
	// orchestrator's ref->substrate routing (and thus the kill switch) durable
	// across control-plane restarts.
	run, runnerTarget, err := buildRunner(f, store.NewPG(pool), driveHostRoots)
	if err != nil {
		return err
	}
	defer closeRunner(run) // after the server drains, before the pool closes
	// WARDYN_INTERNAL_MTLS: refused at the check below, with the AWS SSO hatch's own refusal, unless the
	// identity provider is spire, the control-plane URL is https and the runner is k8s.
	mtls, mtlsErr := loadInternalMTLS(*f.internalMTLS, idp, *f.controlURL, *f.runnerSel)

	// The gated AWS SSO endpoint test hatch — see resolveAWSSSOEndpointOverride.
	awsSSOEndpointOverride, err := resolveAWSSSOEndpointOverride(f)
	awsSigV4Required, sigV4Err := resolveAWSSigV4Required(f)
	awsSignInServer, signInErr := resolveAWSSignIn(f)
	if err = errors.Join(mtlsErr, err, sigV4Err, signInErr); err != nil {
		return err
	}

	knobs, err := parseServeKnobs(f)
	if err != nil {
		return err
	}

	// Optional subsystems (recording replay, OIDC SSO, devcontainer builds,
	// advisory AI scan fallback) — each nil/off when unconfigured; see
	// buildOptionalFeatures.
	feats, err := buildOptionalFeatures(rootCtx, bootCtx, f, pool, secrets, bootKeys, posture.secureCookies)
	if err != nil {
		return err
	}
	runnerPeer, peerErr := loadRunnerPeer(bootCtx, f, bootKeys, hopRootsOf(feats.hop.caCertPEM()), *f.controlURL)
	gtWrite, gtK8sSensor, err := groundtruthTokenDelivery(feats.hop)
	if err = errors.Join(peerErr, err); err != nil {
		return err
	}
	warnPublicAPIDisabled(*f.adminToken, lm.enabled, feats.authn != nil)
	warnGovernAdminRunsUnbound(*f.governAdminRuns, feats.authn != nil)
	f.cliSignIn.warnWithoutSSO(feats.authn != nil)

	// MEMBER-MODE DESKTOP posture (validateHybridPosture already ran above,
	// beside validateConfig). Checked here, not there, because both of its
	// inputs only exist this far into boot: lm.enabled is the RESOLVED
	// local-mode fact — local mode auto-enables, so the raw flag is not the
	// answer — and feats.authn is the resolved "OIDC is configured" one.
	//
	// Hybrid enrolment (issue #103) runs in the same call, after both checks
	// and before the server that serves its status; orgFederation is nil when
	// WARDYN_ORG_URL is unset.
	st := store.NewPG(pool)
	st.SIEM = siem
	st.ModelUsageOff = modelUsageOff
	orgFederation, err := checkPostureAndBootHybrid(bootCtx, rootCtx, f, lm.enabled, feats.authn != nil, bootKeys, st, maskedRec)
	if err != nil {
		return err
	}
	holder := sweeperHolder()
	bootSinkResource(rootCtx, *f.auditSinks, holder, maskedRec)
	leader := db.NewSweeperLeader(pool, holder)
	ticks := sweephealth.New(db.NewSweepTicks(pool), holder, nil)
	health := storehealth.New(time.Now, orZero(f.outage.lapseRecoveryGrace))
	go health.Run(rootCtx, st.Ping)
	receiptKeys, checkpointStatus := startAuditCheckpoints(rootCtx, *f.auditCheckpointInterval, *f.auditRequireHybrid, bootKeys, st, maskedRec)
	// Nil unless WARDYN_AUDIT_SINKS has an otlp_metrics block; started after the workers below.
	otlpMetrics := newOTLPMetrics(*f.auditSinks)
	// Each audit sink's export redaction on this replica: one audit row, and the gauge's digests.
	sinkRedaction := bootSinkRedaction(rootCtx, *f.auditSinks, maskedRec)
	gatewayClientCA := bootKeys.gatewayClientCA()
	bootKeys.ensureGatewayClientCA(bootCtx, gatewayClientCA)
	// Console sign-in's issuer is recorded, and refused when a portal binding already uses it, after the
	// migrations and before this replica serves a request; the portal verifier set is built after that.
	portalIssuers, portalFailures, err := bootPortalIssuers(bootCtx, pool, f, lm.operator, st, feats.authn, alwaysRt, trustedCAPEM)
	if err != nil {
		return err
	}
	reasonPatterns, err := egressReasonPatternsFromEnv(os.Getenv("WARDYN_EGRESS_REASON_PATTERNS"))
	if err != nil {
		return err
	}
	otlpRelay := newOTLPTraceRelay(fan, runValueMasker(maskReg, maskScopes.covers))
	srv := api.New(api.Config{
		OTLPTraceRelay:        otlpRelay,
		EgressReasonPatterns:  reasonPatterns,
		PortalIssuers:         portalIssuers,
		PortalRefreshFailures: portalFailures,
		ImageAdmissionConfig:  api.ImageAdmissionConfig{ImageAdmitter: imageAdmission},
		SweeperLease:          leader,
		SweepHealth:           ticks,
		StoreHealth:           health,
		Store:                 st,
		Identity:              idp,
		// Reads its row on first use, so an install with identity off has no key
		// and takes no query per anonymous JWKS request past one each 30 seconds.
		GatewayIdentity: bootKeys.gatewayIdentity(),
		GatewayClientCA: gatewayClientCA,
		Approvals:       approvals,
		Broker:          brk,
		// The wait ceiling a run's captured wait folds under; the approval
		// sweeper (runApprovalSweeper) enforces the same value, and dispatch
		// mirrors it onto a hold-mode run's sandbox (RL-1).
		ApprovalExpiryAfter: *f.approvalExpiryAfter,
		RunLeaseConfig:      api.RunLeaseConfig{EndedRunGrace: *f.endedRunGrace, RunMaxAge: cliutil.EnvDuration("WARDYN_RUN_MAX_AGE", 0), LapseMassSharePct: orZero(f.outage.lapseMassShare), LapseMassMin: orZero(f.outage.lapseMassMin), OrphanSweepHold: orZero(f.outage.orphanSweepHold)},
		// Same minter, second use: the setup checklist asks it whether GitHub
		// confines the App to the run branch namespace. nil when no App is
		// configured, which omits the row.
		GitHubRulesets: gh,
		GitHubBranches: gh,
		// The list reader is a minter of its own, on the guarded transport, so the shared one's mints, branch
		// lists and ruleset checks travel as they always have.
		GitHubListFiles: ghListFiles,
		Audit:           maskedRec,
		AuditStrict:     strictAuditRecorder(*f.auditStrict, pool, fan, maskReg, sealSrc, maskScopes),
		RunnerAuditPrepare: func(ctx context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
			return prepareRunnerAudit(ctx, ev, maskingRecorder{reg: maskReg, scope: maskScopes}, sealSrc)
		},
		// hand the raw spool + raw store recorder to the server so it starts
		// the background drain that replays spooled events back into the store once
		// PG recovers (both nil when no spool is configured => drain is a no-op).
		AuditSpool:           auditSpool,
		AuditDrainRecorder:   auditDrainRec,
		AuditSinkDrops:       sinkDropsReporter(fan),
		AuditSinkRedaction:   sinkRedaction,
		ForgetRunCorrelation: forgetRunCorrelation(fan),
		AuditDelivery:        auditDeliveryReporter(*f.auditSinks, st),
		AuditCoalesceWindow:  *f.auditCoalesceWindow,
		Runner:               run,
		AdminToken:           *f.adminToken,
		LocalMode:            lm.enabled,
		MemberMode:           *f.memberMode,
		SSOOnly:              *f.ssoOnly,
		GovernAdminRuns:      *f.governAdminRuns,
		LocalOperator:        lm.operator,
		TrustDomain:          *f.trustDomain,
		DefaultPolicy:        knobs.defaultPolicy,
		TrustedCAPEM:         trustedCAPEM,
		EgressPortRule:       egressPortRule(*f.egressPortRule),
		ModelUsageOff:        modelUsageOff,
		TraceSpans:           fan.ExportsSpans(),
		SandboxTraces:        fan.RelaysSandboxSpans(),
		DesktopSignins:       *f.desktopSignins == "on",
		BrowserPolicy:        f.browserPolicy,
		StartAfterReadback:   *f.startAfterReadback == "on",
		RunUsageOff:          *f.runUsage == "off",
		DemoVideoBaseURL:     knobs.demoVideoBaseURL,
		HealthzProbeTTL:      2 * time.Second,
		CLIArtifactBase:      knobs.cliArtifactBase,
		OrgCAFingerprints:    knobs.orgCAFingerprints,
		RunnerTarget:         runnerTarget,
		RunnerOrgURL:         *f.runnerOrgURL,
		TrustedProxies:       knobs.trustedProxies,
		ProxyImage:           *f.proxyImage,
		ProxyImageByArch:     proxyImageByArch,
		UIDir:                *f.uiDir,
		ControlPlaneURL:      *f.controlURL,
		ControlPlaneCAPEM:    feats.hop.caCertPEM(),
		InternalMTLS:         mtls,
		RunnerPeer:           runnerPeer,
		RecordingStore:       feats.recStore,
		OIDC:                 feats.authn,

		// The OTLP metrics push's failure count; nil (no series) with the push off.
		OTLPPushConfig:        api.OTLPPushConfig{OTLPMetricsPushFailures: otlpMetricsFailures(otlpMetrics)},
		ServiceGrantTransport: serviceGrantTr,

		// The runner stream's anonymous in-flight bound per client address.
		RunnerStreamHandshakesPerAddress: *f.runnerPerAddr,
		// WARDYN_GOVERN_ADMIN_RUNS_EXEMPT, already validated by parseGovernAdminRunsExempt.
		GovernAdminRunsExempt: knobs.governAdminRunsExempt,

		SCIM: scimConfigValidated(f, posture),
		// §I: nil unless WARDYN_DIRECTORY_PROVIDER is set — the whole feature
		// off, the search endpoint answering its distinct 503 and every "who"
		// field staying free text.
		Directory: feats.dir,
		// D16: same store buildOptionalFeatures wired into oidc.Config.Revocations
		// (the read side Middleware checks), given here to internal/api so the
		// admin revoke-sessions endpoint has the write side. nil exactly when
		// OIDC is unconfigured — sessionsRevocable's own nil-safe gate on both.
		// PortalRevocations is the same store for issuer portals alone, wired
		// with or without console sign-in, so a portal exchange always checks
		// the person's suspension cutoff.
		SessionRevocations:            sessionRevocationsFor(feats.authn, pool),
		PortalRevocations:             portalRevocationsFor(portalIssuers, pool),
		OperatorEmails:                splitCSV(*f.oidcOperatorEmails),
		AllowEmailMappings:            *f.oidcAllowEmailMappings,
		UnverifiedEmailCapGrantsMatch: f.unverifiedEmailGrants(),
		GovernanceUnitPutCreates:      f.unitPutCreates(),
		EgressHostPortGrantsMatch:     f.hostPortGrantsMatch(),
		UserMounts:                    memberMounts,
		UserDriveHostRoots:            driveHostRoots,
		ImageBuilder:                  feats.imgBuilder,
		AgentImages:                   agentImages,
		AgentImageVariants:            agentImageVariants,
		AWSSSOEndpointOverride:        awsSSOEndpointOverride,
		AllowTestEndpoints:            *f.allowTestEndpoints,
		AWSSSOProxyInject:             api.ResolveAWSSSOProxyInject(*f.awsSSOProxyInject),
		AWSSigV4AtProxy:               api.ResolveAWSSigV4AtProxy(*f.awsSigV4AtProxy),
		AWSSigV4Required:              awsSigV4Required,
		AWSSignInServer:               awsSignInServer,
		AWSSSORefresh:                 f.ssoRefresh.tuning(),
		HarnessLoginCPUMillis:         *f.harnessLoginCPUMillis,
		HarnessLoginMemoryMiB:         *f.harnessLoginMemoryMiB,
		ProxyURL:                      *f.proxyURL,
		Secrets:                       secrets,
		KeyDomains:                    keyDomains,
		KeyDomainKeys:                 keyDomainKeys,
		PrincipalKeys:                 principalKeysOn(*f.vault.principalKeys),
		MaskRegistry:                  maskReg,
		MaskManifests:                 maskManifests,
		HA:                            *f.ha,
		MaskSync:                      maskStore,
		LiveBus:                       liveBus,
		ADORunPATs:                    adoRunPATs,
		AuditUnsealer:                 sealSrc.unsealer(),
		AuditActorSubject:             sealSrc.actorSubject(),
		SubjectKeys:                   subjectKeysOf(secrets),
		ExecOutputTailOff:             !*f.execOutputTail,
		ExecOutputTailTTL:             *f.execOutputTailTTL,
		RunOutputTailBytes:            *f.runOutputTailBytes,
		RunOutputPersistOff:           !*f.runOutputPersist,
		RunOutputRetention:            time.Duration(*f.runOutputRetention) * 24 * time.Hour,
		PreflightRatePerMin:           *f.preflightRatePerMin,
		PolicyPreviewRatePerMin:       *f.policyPreviewRatePerMin,
		ADOEntra:                      adoEntraSourceFromFlags(st, f), // ado_entra_source.go
		ADOEntraByRow:                 adoEntraByRow(st, adoEntraLoginFromFlags(f)),
		AzureFoundryEntra:             azureFoundryEntraByRow(st, adoEntraLoginFromFlags(f)), // ado_entra_source.go
		AzureCLIEntra:                 azureCLIEntraByRow(adoEntraLoginFromFlags(f)),
		EndpointOIDC:                  endpointOIDCFromFlags(f), // endpoint_oidc_source.go
		ADOLoginFacts:                 adoLoginFactsFromFlags(f),
		Components:                    componentsInfo(f, runnerTarget, feats.recStore),
		RecordingSelection:            *f.recordingSel,
		ScanAIAdvisor:                 feats.scanAdvisor,
		RequireOperatorSetEgress:      *f.requireOpSetEgress,
		// "off" is the only value that disables it: a typo must not silently
		// turn a security posture off, so anything else (including "false",
		// "no", or a misspelling) leaves the broker ON.
		DisableGitPATBroker:      strings.EqualFold(strings.TrimSpace(*f.gitPATBroker), "off"),
		RefuseGitPATBrokerOff:    *f.gitPATBrokerOffRefused,
		ScrubProxyResponses:      *f.proxyResponseScrub,
		SandboxJavaTrust:         *f.sandboxJavaTrust,
		CanonicalPushRepos:       *f.pushHoldCanonicalRepos,
		PushHoldRemovals:         *f.pushHoldRemovals,
		AttachLocal:              strings.EqualFold(strings.TrimSpace(*f.attachLocal), "on"),
		EnvSecretPlaceholders:    *f.envSecretPlaceholders,
		FileSecretPlaceholders:   *f.fileSecretPlaceholders,
		RunnerSecretPlaceholders: *f.runnerSecretPlaceholders,
		IgnoreVMBoundary:         *f.ignoreVMBoundary,
		MultiAgentTasks:          *f.multiAgentTasks,
		// First-run setup readiness inputs (GET /api/v1/setup/status).
		AgeKeyDurable:             secretsDurable(*f.ageKey, secrets),
		SecretStoreExternal:       storesExternally(secrets),
		SecretKeyService:          keyService(secrets),
		SecretKeyServiceStaticKey: keyServiceStaticKey(secrets),
		SecretKeyServiceNodeRole:  keyServiceNodeRole(secrets),
		KEKRequired:               *f.vault.kekRequired,
		SecretLocalRows:           localRowsCounter(secrets),
		SecretWrapPosture:         wrapPostureReader(secrets),
		PlatformKeySeparate:       platformKeySeparate(f, keyService(secrets) != ""),
		LocalLoopback:             lm.loopback,
		LocalTrustForwarder:       *f.localTrustFwd,
		LocalTrustedPeers:         lm.trustedPeers,
		OIDCRoleMapConfigured:     strings.TrimSpace(*f.oidcRoleMap) != "",
		OIDCRedirectURL:           *f.oidcRedirectURL,
		OIDCSecureCookies:         posture.secureCookies,
		BasePath:                  *f.basePath,
		// SSH gateway (C2/C3): SSHHostKey is nil unless -ssh-listen is set
		// (buildOptionalFeatures), which is also the sole gate ServeSSHGateway
		// itself checks below — belt and suspenders, "empty = off" holds either
		// way this Config is constructed.
		SSHListenAddr:        *f.sshListen,
		SSHAdvertiseAddr:     *f.sshAdvertise,
		SSHProxyCommand:      *f.sshProxyCommand,
		SSHHostKey:           feats.sshHostKey,
		SSHRoleTTL:           *f.sshRoleTTL,
		SSHMaxSessionsPerRun: *f.sshMaxSessionsPerRun,
		SSHChannels:          sshChannelSet(f.sshChannels),
		SSHTickets:           *f.sshTickets,
		SSHPostQuantum:       flagValue(f.sshPostQuantum),
		SyncDeny:             api.SplitSyncDeny(*f.syncDeny),
		LocalFolderSeedWait:  *f.localFolderSeedWait,
		ComputerFolders:      *f.computerFolders,
		APITokenMaxTTL:       *f.apiTokenMaxTTL,
		ServiceTokenMaxTTL:   orZero(f.serviceTokenMaxTTL),
		ServiceTokenWarnDays: orZero(f.serviceTokenWarnDays),
		CLISignIn:            f.cliSignIn.config(*f.oidcRedirectURL),
		RoleStampTTL:         *f.roleStampTTL,
		// The SSH gateway's established-connection ceiling and per-source handshake bound.
		SSHMaxConnections:             *f.sshMaxConns,
		SSHMaxHandshakesPerSource:     *f.sshPerSource,
		SSHMaxHandshakes:              *f.sshMaxHandshakes,
		SSHMaxConnectionsPerPrincipal: *f.sshPerPrincipal,
		// How long a governance change held for a second human waits (the switch itself is read
		// per request by internal/api).
		GovernanceChangeTTL:    *f.governanceChangeTTL,
		GovernanceMinApprovals: *f.governanceMinApprovals,
		// UI-sandbox gateway (pillar 4): same "empty = off" shape as SSH above —
		// UISessionKey is nil unless -ui-sandbox-listen is set, and the gateway
		// checks both. The address as written names the fallback URLs' host;
		// the socket is bound at the pinned one (pinListenFlags).
		UIListenAddr:     f.uiListenTyped,
		UIAdvertiseURL:   *f.uiAdvertise,
		UIOriginTemplate: *f.uiOriginTemplate,
		UISessionTTL:     *f.uiSessionTTL,
		UICookiePolicy:   uiCookiePolicy(*f.uiStripCookies),
		UISessionKey:     feats.uiSessionKey,
		RunConfigKey:     feats.runConfigKey,
		// Admits every run unless a WARDYN_HOST_* limit is set.
		HostCapacityConfig: api.HostCapacityConfig{HostCapacity: hostcapacity.New(f.hostCapacity.limits(), hostcapacity.ReadProc)},
		AuditReceiptConfig: api.AuditReceiptConfig{AuditReceiptKeys: receiptKeys, AuditCheckpointStatus: checkpointStatus,
			AuditCheckpointInterval: *f.auditCheckpointInterval},
		MaxConcurrentRuns: *f.hostCapacity.maxConcurrentRuns,
		// Set with WARDYN_GROUNDTRUTH_TOKEN_SECRET: dispatch records the CC2/CC3 sensor gap.
		GroundtruthSensorConfig: api.GroundtruthSensorConfig{GroundtruthK8sSensor: gtK8sSensor, KernelEnforceK8s: cliutil.EnvBool("WARDYN_K8S_KERNEL_ENFORCE", false)},
		// rootCtx is the daemon-lifetime base context for detached background
		// work (the run completion watcher) that must outlive the create-run
		// request. It is cancelled on SIGINT/SIGTERM at shutdown.
		BaseCtx:       rootCtx,
		OrgFederation: orgFederationStatusFunc(orgFederation),
	})

	// The login-grant edge, joined after both sides exist and before anything is
	// served, because they form a cycle (see attachLoginGrantSink). It is a
	// NO-OP for every deployment without an Azure DevOps Entra row: the sink
	// answers "nothing to add", the authorization request is not widened and the
	// callback stores nothing (internal/api/ado_entra_login.go).
	attachLoginGrantSink(feats.authn, srv)
	srv.LogGrantSwitches(bootCtx)

	// The network settings a rebuilt database lost, from WARDYN_SITE_CONFIG_SEED_FILE (a no-op when the file is
	// unset), then the remote-provided runner pool an upgraded deployment starts with, once. Before anything is served.
	if err := seedBootState(bootCtx, srv, knobs.siteConfigSeed); err != nil {
		return err
	}

	// Refuse a metrics or UI-sandbox gateway bind failure before workers or the other gateways start.
	uiLn, err := bindOptionalListeners(rootCtx, f, srv)
	if err != nil {
		return err
	}

	// WARDYN_SSH_BIND_EARLY: bind the SSH gateway before the workers start. Nil (and a no-op) with it off.
	sshLn := bindSSHGatewayEarly(f, srv)

	// Periodic goroutines (lifecycle reaper, groundtruth token rotator, approval
	// expiry sweeper) + the boot-time reconciliation pass (C3).
	startBackgroundWorkers(rootCtx, f, srv, run, pool, st, idp, brk, maskedRec, feats.recStore, leader, ticks, health, gtWrite)
	// Its rows are written past the recorder chain, so each is masked and sealed here as a runner's is.
	startServiceTokenExpirySweeper(rootCtx, leader, st, orZero(f.serviceTokenWarnDays), func(ctx context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
		return prepareRunnerAudit(ctx, ev, maskingRecorder{reg: maskReg, scope: maskScopes}, sealSrc)
	}, serviceTokenExpirySweepInterval)
	// OTLP metrics, off unless the sinks config has an otlp_metrics block; on every replica.
	startOTLPMetrics(rootCtx, otlpMetrics, srv.MetricsText)

	// SSH gateway accept loop (own goroutine, like the periodic workers above,
	// and extracted the same way — see startSSHGateway's own doc comment).
	startSSHGateway(rootCtx, f, srv, sshLn)

	// UI-sandbox gateway: a SECOND HTTP listener on its own origin (see
	// startUISandboxGateway; a no-op when -ui-sandbox-listen is empty).
	startUISandboxGateway(rootCtx, f, posture, srv, uiLn)

	// Serve until signal/error, then drain: HTTP first, audit sinks last, the
	// org federation forwarder (if any) joined so it never outlives the
	// process (issue #1131).
	cleanUpsBy, err = serveAndShutdown(rootCtx, f, posture, srv, idp.Name(), fan, denials, feats.hop, orgFederation)
	return err
}

// tlsPosture is the validated TLS/cookie posture derived from the resolved
// config. tlsEnabled is true only when wardynd serves built-in TLS (cert+key both
// set); secureCookies is true when the connection is TLS-protected end to end
// (built-in TLS OR an upstream TLS-terminating proxy via WARDYN_TLS_TERMINATED).
// tlsConfig is nil unless tlsEnabled: it holds the keypair loadTLSConfig
// (boot_serve.go) already read and mode-checked, so both HTTP(S) listeners
// (serveAndShutdown, startUISandboxGateway) reuse it instead of each re-reading
// WARDYN_TLS_KEY.
type tlsPosture struct {
	tlsEnabled    bool
	secureCookies bool
	tlsConfig     *tls.Config
}

// validateConfig applies the boot-time fail-closed configuration rules and
// derives the TLS/cookie posture. It is a pure function of the already-resolved
// (flag-or-env) values so it can be unit-tested in isolation:
//
//   - dsn is REQUIRED (Postgres is the only mandatory dependency).
//   - TLS cert and key are both-or-neither: setting exactly one is a
//     misconfiguration that fails closed (a half-configured TLS posture would
//     silently fall back to plain HTTP, which is worse than a loud error).
//   - secureCookies is true when TLS protects the connection end to end —
//     either wardynd serves built-in TLS, or TLS terminates at an upstream proxy
//     (tlsTerminated). When neither holds it MUST stay false: Secure cookies are
//     never sent over plain HTTP and would break login.
//   - plaintext HTTP (no built-in TLS, no tlsTerminated) on a SPECIFIC
//     non-loopback bind fails closed too, same refuse-vs-warn split as the
//     demo-admin-token and -local-trust-forwarder gates below: loopback and the
//     unspecified bind (":8080", the compose 0.0.0.0-in-container topology) stay
//     warn-only (boot_serve.go), since the unspecified bind is indistinguishable
//     from a safe compose 127.0.0.1-publish from inside the container.
//     allowPlaintextListen is the explicit escape hatch (WARDYN_LISTEN_ALLOW_PLAINTEXT).
func validateConfig(dsn, tlsCert, tlsKey, listen string, tlsTerminated, allowPlaintextListen bool) (tlsPosture, error) {
	if dsn == "" {
		return tlsPosture{}, errors.New("missing -dsn / WARDYN_PG_DSN")
	}
	if (tlsCert != "") != (tlsKey != "") {
		return tlsPosture{}, errors.New("TLS misconfigured: set BOTH -tls-cert/WARDYN_TLS_CERT and -tls-key/WARDYN_TLS_KEY, or neither")
	}
	tlsEnabled := tlsCert != "" && tlsKey != ""
	posture := tlsPosture{
		tlsEnabled:    tlsEnabled,
		secureCookies: tlsEnabled || tlsTerminated,
	}
	if err := refusePlaintextListen("-listen", listen, posture, allowPlaintextListen); err != nil {
		return tlsPosture{}, err
	}
	return posture, nil
}

// refusePlaintextListen is the plaintext-on-a-specific-routable-bind rule
// itself, shared because wardynd serves TWO listeners off ONE TLS posture: the
// console (-listen) and the UI-sandbox gateway (-ui-sandbox-listen, which
// reuses the same cert/key or the same upstream terminator). A deployment with
// neither makes BOTH cleartext, and the gateway's `wardyn_ui_sess` cookie is a
// bearer credential for a run exactly as the console's session is for the
// control plane — 8h, `Secure=false` in that posture, and readable off the wire
// by any LAN peer. Guarding only the console would leave the second listener
// serving the very thing the first one refuses to.
//
// The carve-outs are deliberately identical for both: loopback and the
// unspecified bind (the compose 0.0.0.0-in-container topology) stay warn-only,
// and WARDYN_LISTEN_ALLOW_PLAINTEXT is the one explicit escape hatch.
func refusePlaintextListen(flagName, listen string, posture tlsPosture, allowPlaintextListen bool) error {
	if posture.secureCookies || allowPlaintextListen || !listenBindsSpecificRoutable(listen) {
		return nil
	}
	if listenNameUnresolved(listen) {
		return fmt.Errorf("refusing to start: serving plaintext HTTP but the host name in the %s address %q did not resolve, so it cannot be shown not to bind a specific non-loopback interface — "+
			"use an IP address or a name that resolves, configure WARDYN_TLS_CERT/WARDYN_TLS_KEY for built-in TLS, set WARDYN_TLS_TERMINATED=true behind a TLS-terminating reverse proxy, "+
			"or explicitly set WARDYN_LISTEN_ALLOW_PLAINTEXT=true to override", flagName, listen)
	}
	return fmt.Errorf("refusing to start: serving plaintext HTTP but the %s address %q binds a specific non-loopback interface — "+
		"every credential and cookie it speaks would travel in cleartext to any LAN/WAN peer; "+
		"configure WARDYN_TLS_CERT/WARDYN_TLS_KEY for built-in TLS, set WARDYN_TLS_TERMINATED=true behind a TLS-terminating reverse proxy, "+
		"or explicitly set WARDYN_LISTEN_ALLOW_PLAINTEXT=true to override", flagName, listen)
}

// listenHostIsUnspecified reports whether host binds every interface.
func listenHostIsUnspecified(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// knownPublicAgeKeys are age identities this repository has published — each was
// once a committed default, so it lives in git history forever and any secret
// encrypted under one is effectively public. wardynd refuses to start with ANY of
// them (invariant 5, fail closed): unset WARDYN_AGE_KEY to generate an ephemeral
// key, or mint your own with `wardynd -gen-age-key`.
//
// Add an entry here whenever a key is published, never remove one: a key cannot
// be un-published, and the denylist is what keeps a stale copy-pasted .env from
// silently encrypting a real secret store under a key anyone can read.
var knownPublicAgeKeys = []string{
	// Baked-in default of earlier Compose files (deploy/compose).
	"AGE-SECRET-KEY-1YGHJK4A24GHQGAL2U2ZU7M05080VNWSZ0EU9KRM3DVYKDN0XYSTS3TK3YR",
	// Committed default of scripts/e2e-backend.sh (and a since-removed
	// run-local.sh). That script now mints an ephemeral per-boot key via
	// `wardynd -gen-age-key`, so nothing legitimate uses this one.
	"AGE-SECRET-KEY-1CMRQ5GEN2G4NKWXQQ4DKK7GSMJDZXXW69W9QN3ALX8Y49CF6RLYS7Y6KHF",
}

// isKnownPublicAgeKey reports whether ageKey is one of the published identities.
func isKnownPublicAgeKey(ageKey string) bool {
	return slices.Contains(knownPublicAgeKeys, strings.TrimSpace(ageKey))
}

// parseConfinementMap parses WARDYN_CONFINEMENT_MAP — a ";"-separated list of
// CLASS=runtime (or CLASS=substrate:runtime) pins selecting which substrate
// runtime backs each Confinement Class. It is the operator knob that makes CC3
// runtime-pluggable (e.g. "CC3=kata-qemu" to pin QEMU Kata, "CC2=runsc"). Empty
// => nil (the driver's built-in default mapping). FAIL CLOSED: an unknown class,
// malformed entry, empty runtime, or a non-"oci" substrate is a startup error,
// so a typo can never silently downgrade isolation.
func parseConfinementMap(s string) (map[types.ConfinementClass]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	out := map[types.ConfinementClass]string{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 || strings.TrimSpace(kv[0]) == "" {
			return nil, fmt.Errorf("WARDYN_CONFINEMENT_MAP: malformed entry %q (want CLASS=runtime)", part)
		}
		class := types.ConfinementClass(strings.TrimSpace(kv[0]))
		val := strings.TrimSpace(kv[1])
		// Optional "substrate:runtime"; only the OCI substrate exists today.
		if i := strings.Index(val, ":"); i >= 0 {
			if sub := strings.TrimSpace(val[:i]); sub != "" && sub != "oci" {
				return nil, fmt.Errorf("WARDYN_CONFINEMENT_MAP: substrate %q for %s is not supported (only %q today; non-OCI VMM substrates are a future runner driver)", sub, class, "oci")
			}
			val = strings.TrimSpace(val[i+1:])
		}
		switch class {
		case types.CC1, types.CC2, types.CC3:
		default:
			return nil, fmt.Errorf("WARDYN_CONFINEMENT_MAP: unknown confinement class %q (want CC1|CC2|CC3)", class)
		}
		if val == "" {
			return nil, fmt.Errorf("WARDYN_CONFINEMENT_MAP: empty runtime for %s", class)
		}
		out[class] = val
	}
	return out, nil
}

// genAndPrintAgeKey writes a freshly-generated hybrid post-quantum age key
// (AGE-SECRET-KEY-PQ-1...) to w. It is the body of the -gen-age-key early-exit flag,
// extracted so it is unit-testable without standing up the daemon. The printed
// key is what an operator sets as WARDYN_AGE_KEY to make the secret store durable
// (buildSecretStore parses it via kek.ParseAgeKey).
func genAndPrintAgeKey(w io.Writer) error {
	id, err := kek.GenerateAgeKey()
	if err != nil {
		return fmt.Errorf("generate age identity: %w", err)
	}
	_, err = fmt.Fprintln(w, id.String())
	return err
}

// goSafe runs fn with panic recovery so a panic in a DETACHED background
// goroutine (reaper, approval sweeper, completion watcher) logs and is contained
// instead of crashing the whole control plane — which would take every governed
// run and the kill-switch down with it. Use as `go goSafe("name", func(){ ... })`.
func goSafe(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("wardynd: PANIC in background goroutine (contained)",
				slog.String("goroutine", name),
				slog.Any("panic", r),
			)
		}
	}()
	fn()
}

// defaultLocalOperator is the local-host-mode operator principal: "local:<os-user>",
// falling back to "local:operator" when the OS user is unavailable.
func defaultLocalOperator() string {
	if u, err := user.Current(); err == nil {
		if name := strings.TrimSpace(u.Username); name != "" {
			return "local:" + name
		}
	}
	return "local:operator"
}

// buildGitHubMinter arms the LAZY GitHub minter: it reads the App credentials
// (github-app-id / github-app-key) on the FIRST mint, not here, so adding those
// secrets after boot no longer needs a wardynd restart before github_token
// grants can mint. A github_token grant that reaches mint with the secrets still
// absent fails closed with a clear error. Construction only validates the secret
// NAMES; an error there is logged, not fatal.
// secrets is the raw (operator-namespace) store, never a caller's .For(owner)
// view — the GitHub App credential is operator-provisioned, not per-member.
func buildGitHubMinter(secrets secretstore.Store) broker.GitHubMinter {
	gh, err := broker.NewGitHubMinter(secrets, githubMinterConfig(nil))
	if err != nil {
		slog.Warn("wardynd: github minter unavailable (github_token grants will fail closed)", slog.Any("err", err))
		return nil
	}
	slog.Info("wardynd: lazy github minter armed; App credentials are read on first mint (no restart needed after adding them)",
		slog.String("app_id_secret", secretGitHubAppID),
		slog.String("app_key_secret", secretGitHubAppKey),
	)
	return gh
}

func githubMinterConfig(rt http.RoundTripper) broker.GitHubMinterConfig {
	return broker.GitHubMinterConfig{
		AppIDSecret:      secretGitHubAppID,
		PrivateKeySecret: secretGitHubAppKey,
		Transport:        rt,
	}
}

// buildGitHubMinters is the shared minter and the egress list reader's. The reader is a minter of its own whose
// requests all go through the list fetch's guard (guardedGitHubTransport); the shared one keeps the default
// transport, so token mints, branch lists and ruleset checks travel through the daemon proxy as they always have.
// The reader is nil when the minter is.
func buildGitHubMinters(secrets secretstore.Store, st githubGuardStore) (broker.GitHubMinter, api.ListFileReader) {
	shared := buildGitHubMinter(secrets)
	if shared == nil {
		return nil, nil
	}
	lm, err := broker.NewGitHubMinter(secrets, githubMinterConfig(newGuardedGitHubTransport(st)))
	if err != nil {
		return shared, nil
	}
	rd, _ := lm.(api.ListFileReader)
	return shared, rd
}

// closeRunner stops the runner's background work, such as the k8s canary re-check loop, when the
// runner holds any (an io.Closer: the orchestrator). A nil runner ("none") has none.
func closeRunner(run runner.Runner) {
	if c, ok := run.(io.Closer); ok {
		_ = c.Close()
	}
}

// buildRunner sets the runner's default sandbox and proxy limits and its request ratio from the flags,
// then builds the configured substrate (boot, from run).
func buildRunner(f *bootFlags, pg store.PG, driveHostRoots []string) (runner.Runner, string, error) {
	runner.SetDefaultLimits(int64(*f.sandboxDefaultCPUMillis), int64(*f.sandboxDefaultMemoryMiB))
	runner.SetProxyLimits(int64(*f.proxyCPUMillis), int64(*f.proxyMemoryMiB))
	if err := applyRequestRatio(*f.sandboxRequestRatio); err != nil {
		return nil, "", err
	}
	return buildRunnerFromFlags(f, pg, driveHostRoots)
}

// flagEnv/flagBool/flagDuration/flagIntEnv/splitCSV are shared with
// cmd/wardyn-tetragon-ingest via internal/cliutil — the single source, not a
// per-binary copy.
var (
	flagEnv      = cliutil.FlagEnv
	flagBool     = cliutil.FlagBool
	flagDuration = cliutil.FlagDuration
	flagIntEnv   = cliutil.FlagIntEnv
	splitCSV     = cliutil.SplitCSV
)

// printGroundtruthToken mints the host-sensor token and prints it, so the -print-groundtruth-token
// path slots into a compose token-seeding step and exits.
func printGroundtruthToken(ctx context.Context, idp identity.Provider) error {
	mintCtx, mintCancel := context.WithTimeout(ctx, 10*time.Second)
	defer mintCancel()
	ri, err := idp.MintRunIdentity(mintCtx, groundtruthSensorRunID, groundtruthSensorSub, groundtruthSensorSub, groundtruthAudience, false)
	if err != nil {
		return fmt.Errorf("mint groundtruth token: %w", err)
	}
	fmt.Println(ri.Token)
	return nil
}
