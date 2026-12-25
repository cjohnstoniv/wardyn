.PHONY: doc-links test-gaps license-headers notices diagrams build build-docker build-k8s test test-docker lint ui compose-build runnerd-image compose-up compose-down demo clean test-conformance-docker test-conformance-k8s test-kek-conformance test-kek-conformance-kind test-daemon-proxy-secret-kind build-conformance-agent-image build-conformance-inputs-image test-conformance-stub test-envbuild-integration govulncheck staticcheck staticcheck-tagless staticcheck-docker staticcheck-k8s agent-images test-drive help test-report test-report-pg test-report-pg-api test-report-pg-store test-report-docker test-report-k8s cover-check cover-union release-check release-patch candidate-preflight ui-test ui-typecheck test-e2e test-e2e-concurrent test-e2e-live test-e2e-byoi test-e2e-ssh test-e2e-ssh-editors test-e2e-ssh-k8s test-e2e-ui-sandbox test-provider-seed test-e2e-ui screenshots record-demo setup stop-host reset reset-all doctor dev-pg agent-images-core test-race test-race-pg test-race-pg-store test-race-pg-api tidy-check agent-image-base agent-image-full agent-image-harnesses agent-image-claude-code-multiarch agent-image-vscode agent-image-novnc agent-image-novnc-signin test-image-novnc test-image-novnc-signin test-image-browser-lockdown gitleaks licenses test-scripts helm-lint helm-install-test kind-quickstart kind-down kind-sso kind-sso-down compose-config dco npm-license npm-audit npm-audit-dev ci

COMPOSE_FILE := deploy/compose/docker-compose.yaml

# ── pinned tool versions (single source of truth for CI + release-check) ─────
# CI (.github/workflows/ci.yml) routes its gates through the make targets below
# so a bump here is the ONLY place a version changes — no more drift between the
# Makefile and the workflow. Override on the CLI for a one-off (e.g.
# `make govulncheck GOVULNCHECK_VERSION=v1.7.0`).
GOVULNCHECK_VERSION  ?= v1.9.0
STATICCHECK_VERSION  ?= v0.8.2
GITLEAKS_VERSION     ?= v8.30.1
GO_LICENSES_VERSION  ?= v1.6.0
SYFT_VERSION         ?= v1.46.0
GOLANGCI_LINT_VERSION ?= v2.15.0
ACTIONLINT_VERSION    ?= v1.7.12
# Throwaway local registry for the real-daemon envbuild smoke test (U064). A floating
# major tag, not a digest pin: it holds only the test's own throwaway layers.
ENVBUILD_REGISTRY_IMAGE ?= registry:2

# ── corporate-build pass-through ─────────────────────────────────────────────
# Behind a TLS-MITM proxy / internal package mirror, every image build needs an
# alternate npm registry and/or an HTTP(S) proxy. The Dockerfiles declare
# NPM_REGISTRY as a build ARG; HTTP_PROXY, HTTPS_PROXY and NO_PROXY are Docker's
# predefined build args, which RUN sees undeclared and docker history leaves out.
# Wire them from make so `make agent-images` reaches them
# instead of forcing a hand-run `docker build`. Empty by default (OSS builds pass
# nothing). HTTP_PROXY/HTTPS_PROXY inherit from the environment if already exported.
#   make agent-images NPM_REGISTRY=https://mirror.corp/api/npm/npm-remote \
#                     HTTPS_PROXY=http://proxy.corp:8080
# Stage the corp CA at deploy/images/corp-ca.pem (gitignored) for TLS trust.
NPM_REGISTRY ?=
HTTP_PROXY   ?=
HTTPS_PROXY  ?=
NO_PROXY     ?=
# Corporate Go module mirror (Athens/Artifactory/Nexus). Empty is identical to
# unset — the go command falls back to $GOROOT/go.env (proxy.golang.org).
GOPROXY      ?=
# Native-binary agent installs (opt-in; npm stays the default). Behind a proxy
# where public npm is blocked, install the native CLI instead:
#   make agent-images-core CLAUDE_INSTALL=native            # checksum-verified download
#   make agent-images-core CLAUDE_INSTALL=native CLAUDE_CODE_VERSION=<version> CLAUDE_MANIFEST_SHA256=<sha256>
#   scripts/stage-agent-binary.sh codex-cli && make agent-images-core CODEX_INSTALL=native
CLAUDE_INSTALL      ?=
CODEX_INSTALL       ?=
CLAUDE_CODE_VERSION ?=
CLAUDE_MANIFEST_SHA256 ?=
AWS_CLI_INSTALL     ?=
AWS_CLI_VERSION     ?=
AWS_CLI_SHA256      ?=
AWS_CLI_SIG_SHA256  ?=
# vscode/novnc default FROM agent-base (deploy/images/{vscode,novnc}/Dockerfile);
# a developer checkout that wants `claude` in the vscode terminal overrides this
# to the vendor base, e.g.
#   make agent-image-vscode BASE_IMAGE=wardyn/agent-claude-code:local
BASE_IMAGE          ?=
# Emit "--build-arg NAME=VALUE" only when VALUE is non-empty, so an unset knob
# never overrides a Dockerfile default with an empty string.
_build_arg = $(if $(2),--build-arg $(1)="$(2)",)
# The commit each local image is built from, with "-dirty" when tracked files
# differ from it. scripts/gpl-source-offer.sh names it in a pre-publication
# (bootstrap) GPL offer, read back from the image's SBOM (#357).
IMAGE_REVISION := $(shell git describe --always --dirty --exclude='*' 2>/dev/null)
DOCKER_BUILD_ARGS = \
	$(if $(IMAGE_REVISION),--label org.opencontainers.image.revision=$(IMAGE_REVISION),) \
	$(call _build_arg,NPM_REGISTRY,$(NPM_REGISTRY)) \
	$(call _build_arg,HTTP_PROXY,$(HTTP_PROXY)) \
	$(call _build_arg,HTTPS_PROXY,$(HTTPS_PROXY)) \
	$(call _build_arg,NO_PROXY,$(NO_PROXY)) \
	$(call _build_arg,GOPROXY,$(GOPROXY)) \
	$(call _build_arg,CLAUDE_INSTALL,$(CLAUDE_INSTALL)) \
	$(call _build_arg,CODEX_INSTALL,$(CODEX_INSTALL)) \
	$(call _build_arg,CLAUDE_CODE_VERSION,$(CLAUDE_CODE_VERSION)) \
	$(call _build_arg,CLAUDE_MANIFEST_SHA256,$(CLAUDE_MANIFEST_SHA256)) \
	$(call _build_arg,AWS_CLI_INSTALL,$(AWS_CLI_INSTALL)) \
	$(call _build_arg,AWS_CLI_VERSION,$(AWS_CLI_VERSION)) \
	$(call _build_arg,AWS_CLI_SHA256,$(AWS_CLI_SHA256)) \
	$(call _build_arg,AWS_CLI_SIG_SHA256,$(AWS_CLI_SIG_SHA256)) \
	$(call _build_arg,BASE_IMAGE,$(BASE_IMAGE))

# Self-describing help: the description lives on the target line as a `##`
# comment, so it cannot drift out of step with the target list the way the
# hand-echoed block it replaced did (that block silently omitted `ci`, the merge
# gate, plus 9 other targets). Operator detail too long for one line lives in the
# comment block above each recipe.
help:
	@echo "Wardyn governance control plane. Targets:"
	@awk -F':.*##' '/^[a-z0-9-]+:.*##/{printf "  %-24s %s\n",$$1,$$2}' $(MAKEFILE_LIST)

# agent-base carries the setup connectivity probe (site_config_probe.go
# dispatches the "base" key), so a host-mode install without it reports every
# probe as not_run. Its own target so the vscode/novnc UI-sandbox images
# (agent-base only, see their Dockerfiles) never drag the vendor CLI build in
# just to get it.
agent-image-base: ## Build the base agent image (no vendor CLI)
	@echo "Building the base agent image..."
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/base/Dockerfile -t wardyn/agent-base:local .
	@echo "Base agent image built: wardyn/agent-base:local"

# Core = the two real agent harnesses a user actually runs. The oracle image is
# a deterministic e2e stand-in (no LLM) — dev/e2e only, so setup paths build
# core and the e2e scripts build oracle themselves.
agent-images-core: agent-image-base ## Build the user-facing agent images (base + claude-code + codex-cli)
	@echo "Building agent images (build context: repo root)..."
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/claude-code/Dockerfile -t wardyn/agent-claude-code:local .
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/codex-cli/Dockerfile   -t wardyn/agent-codex-cli:local   .
	@echo "Agent images built: wardyn/agent-base:local  wardyn/agent-claude-code:local  wardyn/agent-codex-cli:local"

agent-images: agent-images-core ## Build all agent OCI images (core + oracle e2e stand-in + aws-sso)
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/oracle/Dockerfile      -t wardyn/agent-oracle:local      .
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/aws-sso/Dockerfile     -t wardyn/agent-aws-sso:local     .
	@echo "Oracle e2e image built: wardyn/agent-oracle:local"
	@echo "AWS SSO login image built: wardyn/agent-aws-sso:local"

# The claude-code image for BOTH laptop architectures in one command. The vendor CLI is not
# redistributable, so Wardyn publishes no claude-code image and `agent-images-core` builds only the
# engine's own architecture; a fleet with arm64 and amd64 laptops needs one multi-arch index. A
# multi-platform build needs the containerd image store or a `docker buildx create --use` builder (the
# classic store cannot hold the result, so it must be pushed); this pushes it: name a registry
# repo you can push to (and QEMU for the foreign platform: docker run --privileged --rm tonistiigi/binfmt --install all).
#   make agent-image-claude-code-multiarch CLAUDE_CODE_IMAGE=registry.example/team/agent-claude-code:1
#   WARDYN_AGENT_IMAGES='{"claude-code":"registry.example/team/agent-claude-code:1"}'
# docs/operations/build-images.md has the verify and mirroring steps.
CLAUDE_CODE_IMAGE ?=
agent-image-claude-code-multiarch: ## Build + push the claude-code agent image for linux/amd64 and linux/arm64
	@test -n "$(CLAUDE_CODE_IMAGE)" || { echo "set CLAUDE_CODE_IMAGE=<registry>/<repo>:<tag> (a multi-platform image is pushed, not loaded)" >&2; exit 2; }
	@test "$(AWS_CLI_INSTALL)" != staged || { echo "AWS_CLI_INSTALL=staged copies the one staged AWS CLI zip (deploy/images/aws-sso/awscliv2-bin) into BOTH platforms, and a zip is one architecture's. Leave AWS_CLI_INSTALL unset so each platform downloads and verifies its own, or build each architecture separately with agent-images-core." >&2; exit 2; }
	@test ! -f deploy/images/claude-code/claude-bin || { echo "deploy/images/claude-code/claude-bin is staged: it is one architecture's binary and would be installed into BOTH platforms. Remove it so each platform fetches its own, or build each architecture separately." >&2; exit 2; }
	docker buildx build $(DOCKER_BUILD_ARGS) --platform linux/amd64,linux/arm64 -f deploy/images/claude-code/Dockerfile -t $(CLAUDE_CODE_IMAGE) --push .
	@echo "Pushed $(CLAUDE_CODE_IMAGE); check it: docker buildx imagetools inspect $(CLAUDE_CODE_IMAGE)"

# The full toolchain image: the core claude-code agent PLUS real language toolchains
# (Go, Python, Rust, JDK/Maven, pnpm). Workspace import's Record/Verify runs the
# repo's OWN setup commands (go build, pnpm install, …), which the toolchain-less
# core image cannot do — it dies at "command not found" (exit 127). Kept out of
# agent-images-core because it is a fat image and most setups never need it.
#
# It had no make target at all, so nothing ever rebuilt it: boxes were left running
# a stale :demo tag whose Go (1.23.5) predated this repo's own go.mod (1.26) and
# which shipped no pnpm. Build it explicitly, then point runs at it with:
#   WARDYN_AGENT_IMAGES='{"claude-code":"wardyn/agent-full:local"}'
agent-image-full: agent-images-core ## Build the fat toolchain agent image (Go/Python/Rust/JDK/pnpm)
	@echo "Building the fat toolchain image (Go/Python/Rust/JDK/pnpm)..."
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/full/Dockerfile -t wardyn/agent-full:local .
	@echo "Full toolchain image built: wardyn/agent-full:local"

# One sandbox image carrying Claude Code AND Codex, for a run that adds a second
# harness (deploy/images/harnesses/Dockerfile). LOCAL BUILD ONLY: it layers on the
# claude-code image, so it is never published and is in no release or nightly
# matrix. Declare it with a "+" key, then restart wardynd:
#   WARDYN_AGENT_IMAGES='{"claude-code+codex-cli":"wardyn/agent-harnesses:local"}'
# On k8s push it to a registry the cluster pulls from and declare that ref.
# Layer on another base with BASE_IMAGE=wardyn/agent-full:local.
agent-image-harnesses: agent-images-core ## Build the Claude Code + Codex harness-set image (local only)
	@echo "Building the harness-set image (claude-code + codex-cli)..."
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/harnesses/Dockerfile -t wardyn/agent-harnesses:local .
	@echo "Harness-set image built: wardyn/agent-harnesses:local"

# agent-base plus a pinned code-server, for the UI-sandbox relay's "vscode"
# app (Workstream D, deploy/images/vscode/Dockerfile). Not in
# agent-images-core/agent-images: it is +~228 MiB and only a run whose policy
# declares a ui_apps entry needs it. Register it under an agent name with:
#   WARDYN_AGENT_IMAGES='{"vscode":"wardyn/agent-vscode:local"}'
# A developer checkout that wants `claude` in the vscode terminal keeps the
# vendor base (build it first with `make agent-images-core`):
#   make agent-image-vscode BASE_IMAGE=wardyn/agent-claude-code:local
agent-image-vscode: agent-image-base ## Build the code-server UI-sandbox agent image
	@echo "Building the code-server UI-sandbox image..."
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/vscode/Dockerfile -t wardyn/agent-vscode:local .
	@echo "Vscode UI-sandbox image built: wardyn/agent-vscode:local"

# agent-base only, deliberately: the noVNC image is FROM agent-base (see its
# Dockerfile) — an X stack on top of node + npm + a vendor CLI is surface for
# nothing. Same BASE_IMAGE override knob as vscode above.
agent-image-novnc: agent-image-base ## Build the noVNC UI-sandbox agent image
	@echo "Building the noVNC UI-sandbox image..."
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/novnc/Dockerfile -t wardyn/agent-novnc:local .
	@echo "noVNC UI-sandbox image built: wardyn/agent-novnc:local"

# The desktop sign-in variant (#2972): agent-novnc plus the person's browser.
# wardynd runs it only with WARDYN_DESKTOP_SIGNINS=on (docs/UI-SANDBOXES.md).
agent-image-novnc-signin: agent-image-novnc ## Build the desktop sign-in variant of the noVNC image
	docker build $(DOCKER_BUILD_ARGS) -f deploy/images/novnc-signin/Dockerfile -t wardyn/agent-novnc-signin:local .
	@echo "desktop sign-in image built: wardyn/agent-novnc-signin:local"

# Image gate for the shipped desktop (#3397): needs a built wardyn/agent-novnc:local
# (IMAGE= overrides) and a docker daemon (DOCKER_HOST, default the wardyn-docker one).
test-image-novnc: ## Image gate: the desktop binds the declared port and no TCP 5900
	./scripts/test-image-novnc.sh

# Image gate for desktop sign-ins (#2972): needs a built wardyn/agent-novnc-signin:local
# (IMAGE= overrides) and a docker daemon (DOCKER_HOST, default the wardyn-docker one).
test-image-novnc-signin: ## Image gate: a person's cookie reaches the agent only through a per-site share
	./scripts/test-image-novnc-signin.sh

test-image-browser-lockdown: ## Image gate: the sandbox browser lockdown's policy binds the agent's Chromium
	./scripts/test-image-browser-lockdown.sh

build: ## Build Go binaries (default tags)
	@echo "Building Go binaries..."
	go build ./...

build-docker: ## Build Go binaries with -tags docker
	@echo "Building Go binaries (-tags docker)..."
	go build -tags docker ./...

build-k8s: ## Build Go binaries with -tags k8s
	@echo "Building Go binaries (-tags k8s)..."
	go build -tags k8s ./...

# test and test-docker: internal/api compiles and links without DWARF, as in CI (scripts/ci-api-prebuild.sh has the
# figures).
test: ## Run all Go tests
	@echo "Running Go tests..."
	WARDYN_TEST_PG= go test -gcflags=github.com/cjohnstoniv/wardyn/internal/api=-dwarf=false -ldflags=-w ./...

# Alias kept as a name developers already type: -race rides along INSIDE the
# three test-report* suites below (see their comments and cover-check), so this
# target no longer runs its own separate tagless/docker/k8s sweep — that was six
# full Go passes (three for coverage, three more for race) where three, each
# doing both, suffice.
test-race: cover-check ## Alias: race coverage now rides along inside the test-report suites (see cover-check)

# THE PG LANE UNDER -race. The race passes in cover-check's three test-report*
# suites deliberately strip the DSN (WARDYN_TEST_PG=), so every
# WARDYN_TEST_PG-gated test is SKIPPED there — and
# `test-report-pg`, the one target that sets the DSN, runs without -race. The
# result was that internal/broker's exactly-once concurrency proofs
# (concurrency_pg_test.go: TestPG_ConcurrentMint_ExactlyOnceWins,
# TestPG_ConcurrentMint_AutoApprovalGrant_Independent,
# TestPG_ConcurrentMintOnApproval_ExactlyOnce) — tests whose entire value is
# that they spawn goroutines racing on a credential mint — were never executed
# under the race detector by ANY gate (F137).
#
# Scoped to TestPG_ in the two packages that race on the shared database rather
# than the whole pg suite: -race over every pg package would multiply the job's
# runtime for tests that are sequential by construction. -p 1 for test-report-pg's
# reason — one shared database.
#
# ./internal/api/... gets its own narrower line: its pg suite is large and
# mostly sequential, so -run picks only the goroutine-spawning proofs
# (harnesscred_supersede_pg_test.go's TestPG_LoginSupersede… and
# devices_ingest_pg_test.go's TestPG_DeviceIngest_…ConcurrentPushes…), which
# were never raced by any gate (I-3). The F137 guard checks every
# goroutine-spawning TestPG_ function matches some line's package AND -run.
# ./internal/secretstore/pg/ rides the first line: its pg suite is small and
# convert_pg_test.go's TestPG_ConvertV0_IsSingleWriter converts in a goroutine.
# Goroutine-spawning tests that need the DSN but are not named TestPG_ (the boot-key create race, the
# two-server exactly-once PAT mint, the leader and sweeper proofs) are named on the lines below; the
# guard selects them with scripts/pg-test-select.sh, whatever they are called.
test-race-pg: test-race-pg-store test-race-pg-api ## Race-detector pass over the Postgres-gated concurrency proofs (needs WARDYN_TEST_PG)
# CI runs the two halves as parallel shards (`race-store`, `race-api`). The seam is the internal/api compile: the store half's
# packages import it neither directly nor through their tests (go list -test -deps), so that shard builds no internal/api test
# binary. Every line of the old single recipe sits in exactly one half.

test-race-pg-store: ## Race pass over the Postgres-gated proofs that need no internal/api compile (needs WARDYN_TEST_PG)
# -timeout 30m, not go's 10m per-package default: internal/store's proofs alone take 6-7 minutes under
# -race on a hosted runner, and a slow runner took them past 10 (a -timeout panic discards every verdict).
	@echo "Running the Postgres-gated concurrency proofs under the race detector, store half (requires WARDYN_TEST_PG)..."
	go test -race -p 1 -count=1 -timeout 30m -run 'TestPG_|TestGeneration_|TestKeptMachinePersonLimitAtInsert|TestClaimKeptMachineForRunLosesToAKillThatCommitsFirst|TestConcurrentClaimsAfterAnUncertainResetOnlyTheFreshStartWins|TestRunCreateKeyClaimRace|TestPortal(DriveAllocation_(RacesRevoke|RacesDriveEdit|ConcurrentTierWritesOneDriveNoDeadlock)|Run_InsertOrderedAgainstRevoke)_PG|TestInsertAuditEvents_(ContiguousSeqUnderOneLock|SeqOrderIsCommitOrder)_PG|TestAuditWallsRows(NeverSkipsACommit|ConcurrentWritersSeenOnce)_PG' ./internal/maskstore/... ./internal/maskmanifest/... ./internal/secretmask/... ./internal/broker/... ./internal/store/... ./internal/secretstore/pg/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestRunOutputCaptures_AllocateMonotonicAcrossReplicas_pg|TestAppendRecoveredRunOutputChunk_GenerationZeroRacesFirstAllocation_pg' ./internal/store/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestPG_AuditPartition_.*Contiguous|TestSweeperLeader_|TestPGLocker_(LockHeldIsBoundedWhileANestedLockWaits|SiblingsOfOneHoldExcludeOnANestedKey)|TestNestedAcquireGuard_|TestFence(NeverNoCapacity|BulkAscendingNoDeadlock|CallerCancelDoesNotDropOtherHolds|WriterNotStarvedByStartStream|HoldBlocksNestedWriter)_PG|TestFamily(LossJoinsBeforeUnlock|ResignStuckSweepKeepsLock|RetakeRefusedWhileSweepAlive|LateResignKeepsReacquiredLock)_PG' ./internal/db/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestPortalGrant_(MintAfterPurgeRefusedWritesNothing|MintBeforePurgeLeavesNoHistory|EraseBeforeMintKeepsGrantAndHistoryTogether|FirstIntroductionAfterEraseKeepsGrantAndHistory|MintBeforeEraseLeavesNeither|MintAfterCutoffWhileWaitingRefused|ConcurrentFirstMintsOneChain|EndCappedByMintPlusGrantTTL|ConcurrentPeopleOnePortalNoDeadlock)_PG|TestIssuePortalIdentity_ConcurrentFirstExchangesOneIntroducer_PG|TestPortalIssuerBinding_RetireRacesFirstIntroduction_PG|TestPortalSubjectRuling_(UICallersRuledAtEverySpecWrite|RetireRacesPolicyCaller)_PG|TestPortalIssuersActivate_(ConcurrentActivationsOneWinner|TwoStartedTogetherOneWinner)_PG|TestPortalPurge_ExplicitRefusedAfterConcurrentReactivate_PG|TestBeatControlPlane_ConcurrentBeatsOneWindow_PG|TestBeatControlPlane_StalledHolderLosesTheRow_PG|TestRunnerLinkWindow_LateTimerAfterFreshSessionOpensNothing_PG|TestRunOutageTerms_(ConcurrentFirstWritesAgree|SecondWriteAfterBlockedInsertReadsFirst)_PG' ./internal/store/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestWorker_(TwoWorkersDeliver100RowsExactlyOnce|ExpiredLeaseIsReclaimedAndAStaleFinaliserLoses|AStaleDeadFinaliserWritesNoAuditRow)' ./internal/notify/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestPGStore_(EraseWithAPausedStreamAndAnInMemoryWriter|InMemorySaveDoesNotWaitBehindUploads)' ./internal/recording/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestStoreMode_|TestMigrate_ToLocal|TestRecordLoginGroups_WaitsForAnAssignmentWrite|TestDelete_IfRevisionKeepsARowReplacedWhileItWaited|TestPut_AfterKeyDestroyedIsRefused' ./internal/secretstore/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestClaimHolderSerializesWithInventory_PG|TestSinkRedaction_StoreToExport|TestDriveRunnerPlaces_(ConcurrentPutsLeaveOne|RacingPutAndEditKeepTheInvariant)|TestUsageObserve_ExactlyOnce|TestDeleteExpiredRunsHonoursRecordingErasurePG|TestRecordRunMCPToolDigestsCapIsExactUnderConcurrency' ./internal/store/...

test-race-pg-api: ## Race pass over the Postgres-gated proofs of internal/api and cmd/wardynd (needs WARDYN_TEST_PG)
	@echo "Running the Postgres-gated concurrency proofs under the race detector, api half (requires WARDYN_TEST_PG)..."
	go test -race -p 1 -count=1 -timeout 30m -run 'TestPG_.*(Concurrent|Supersede)|TestPG_RunnerLease_ReviveStartReReadsTheEndAfterTheSlotWait|TestPG_WriteBegunBeforeAnErase|TestPG_CreateWait_|TestPG_MaskErasure|TestRecordingOutputPG_|TestRecordingSealPG_|TestPG_TokenEventStreamOutlivesABrowserSignOutAndEndsOnARevoke|TestPG_ServiceTokenEventStreamEndsOnItsSponsorsRevokeUnderABackwardClockStep|TestPG_ServiceTokenMintBehindAnInFlightRevokeOfItsSponsorIsRefused|TestPG_GovernanceChanges_(RenameSeesAnAssignmentApprovedWhileItWaits|AssignmentWritesWaitForTheProfileGraph)|TestComponents_ConcurrentOrgMCPKeyCollisionSavesOne|TestHALivePG_|TestInvitation_ConcurrentClaimsMintOneToken|TestMaskManifest_Fence|TestMaskPipe_PG_AnAttachRelaysAtBandwidthNotAtTheReadRate|TestPGUploadRecording_|TestRelay_RecordingUploadReadDeadline|TestRunOutputPG_|TestRecoverRunOutputPG_|TestSCIM(GroupRemovalSweeperWaitsForAnAddInFlight|GroupRemovalOlderCompletionLeavesTheNewerRemoval|SweeperPurgesOnceAcrossInstances|OwedRefusalRowLandsOnceForTwoDrainers)|TestServiceIdentity_TokenCapHoldsInTheStore|TestViaOrg_|TestRunnerAdmissionPG_LossClaimHoldsNoRunnerLockWhileItWaitsForTheRun|TestCredentialDeliveryWrite_DirectSaveStaleAgainstAConcurrentWrite|TestUnitAdminDecisionSerializesScopeWrites|TestPG_OrgRunnerRemovalWaitsOnTheTargetLockAndRefusesAGovernedPool|TestPG_WorkloadSweep_RetriesALapsedLaunch|TestGatewayAudience_Concurrent|TestCreateRunKeyConcurrent|TestPG_CLISession_(DemotionSweepWaitsOnTheSessionLock|RevokeOfAReplacedAccessTokenStillEndsTheSession)|TestForcedRetry_TwoReplicasOneSuccessRow|TestServiceIdentity_Held(WriteStoresNoCredentialAfterRetire|RunCreateWritesNoRunAfterSuspension)|TestReadySweepPG_FreshAndResumedSessionsKeepAKeptSandbox|TestIssuerPortalRemoteOpening_|TestUIRelayIssuerPortal_|TestUIRenewal_|TestUIIssuerPortal_|TestUITicket_RedeemedOnlyAgainstMintingGrant_PG|TestUIDesktopIssuerPortal_|TestRunEventsIssuerPortal_|TestAttachIssuerPortal_|TestPortalPurge_TombstoneWithLiveGrantRefusedOnTicketAndRelay_PG|TestPortalPin_ReparentOutCutsTicketRelayAndStream_PG|TestPortalDisable_OpenStreamsEndAtGrantExpiry|TestStreamCut_|TestPortalExchange_(ChangeWaitsForLocked(Grant|Identity)Write|FailedLockObservationCleansUp)_PG|TestPG_DriveFence_|TestPortalSuspend_(BetweenIdentityAndGrantCommits|AuditStepsRecordOnce)_PG|TestOutageWindows_DatabaseStop45s_PG|TestRecover_RacesLoseRun_PG' ./internal/api/...
	go test -race -p 1 -count=1 -timeout 30m -v -run 'TestUIStartLockLoad_PG|TestServiceGrant_.*_TwoServers_PG|TestServiceGrant_TokenInvisibleUntilRowCommits_PG|TestServiceGrant_SettleReturnsCanonicalRow_PG|TestServiceGrant_MintRowMasksTargetAndData_PG' ./internal/api/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestPG_RevocationBeforeCookiePoolWaitDoesNotLoseCutoff|TestPG_Issue(Waits|Racing)|TestLeaderGo_(AuditEnsureRunsOnOneReplica|RecordingSweepRunsOnOneReplica)|TestBootKeyCreate_TwoConcurrentBootsEndOnOneKey|TestLoadHopTLS_TwoConcurrentFirstBootsEndOnOneCA|TestStampLoginGroups_GivesUpOnAHeldAssignmentLock|TestTwoBootsEndOnOneKey|TestDefaultPool_ReaperTickBesideLifetimeLocks|TestRehearse_OnePostgresBackendOnTheTargetThroughoutARun|TestPG_ADOSharedSweep_TwoFirstBootsKeepATokenSavedBetween' ./cmd/wardynd/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestPortalRegistration_ApprovalHoldsPinAndTypeThroughCommit_PG|TestPortalRegistry_ConcurrentRegistrationsSerialised_PG|TestServiceGrantCleanup_HeldDeleteLeavesRefreshAndHeartbeat_PG|TestServiceGrant_(RotateWhileMintPending|RecordOverlapsNeverCrossDestinations|EditDuringPendingResolveReturnsNoNewBearer|ListRemovalDuringPendingResolveRefused|PresetRunUnderServiceIdentity_NoCredentialPut|FirstLaunchAfterConfigureNoPriorMint|ProxyRenewsAcrossExpiry)_PG|TestMixedVersion_OldServerSaveKeepsServiceGrant|TestPortalIntroduction_StopAfterAppendReplaysSameIDToEverySink_PG' ./internal/api/... ./cmd/wardynd/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestPeerDoorRefusesBadToken_PG|TestAttachStreamFromNonHolderReplica_PG|TestDecisionDedupe_TwoReplicasAtOnce_PG|TestPG_PushPathListIsStoredWithItsApproval|TestPG_DecisionSpooledOnTwoReplicasAppliesEffectsOnce|TestMove_DestinationPolicyFreshMintsOnly_PG|TestDomainReasonsBoundaryOverlappingWriters|TestListSourceADOLateStage|TestListSourceADONoHangAcrossTheDoor|TestListSourceADOHeldApplyHoldsNoLockAcrossItsFetch|TestListSourceCredLateFetchMaskEndsWithTheEviction|TestListSourceCredOverlappingMaskPassesRecordOnce|TestDrivePlaceFence_StatementOnEveryPut_PG|TestRunnerLabels_ConcurrentFirstWrites_PG|TestRunOutputStream_SupersededWriterAlive_pg' ./internal/api/...
	go test -race -p 1 -count=1 -timeout 30m -run 'TestPG_InboundTrust_HeldApprovalLocksTheIdentityFirst|TestRecordRunnerDeviceCertFrom_WaitsForAClearedCA_PG|TestRunInputs_QuotaUnderLock|TestKillRacesChildInsert|TestListSourceADOCollectionReadIsOneRotationState' ./internal/api/...

test-docker: ## Run all Go tests with -tags docker
	@echo "Running Go tests (-tags docker)..."
	WARDYN_TEST_PG= go test -tags docker -gcflags=github.com/cjohnstoniv/wardyn/internal/api=-dwarf=false -ldflags=-w ./...

# ── detailed test reports (JSON event stream + coverage) ────────────────────
# Writes test/reports/go/TEST-GAPS.md (the triaged untested-exported-func
# inventory, gitignored) from the union coverage profile. Run after cover-check.
test-gaps: ## Write test/reports/go/TEST-GAPS.md from test/reports/go coverage output
	./scripts/test-gaps.sh

# Emits per-suite artifacts under test/reports/go/<suite>/. See
# scripts/test-report.sh.
test-report: ## Go unit suite with per-suite JSON + coverage artifacts, under the race detector
# WARDYN_TEST_PG stripped: pg-gated tests belong to test-report-pg (which
# serializes packages — see its -p 1 note). Inheriting the DSN here (e.g. from
# `WARDYN_TEST_PG=… make release-check`) re-runs them in PARALLEL packages
# against the one shared DB, resurrecting the site_config race. CI matches:
# only the pg job sets the DSN (ci.yml).
# -race: the kill/dispatch FSM has dedicated concurrent tests
# (internal/api/kill_dispatch_race_test.go) that only mean something under
# -race; the rest of the tree rides along. This suite is the tagless race pass,
# one pass for coverage and race rather than two.
	@echo "Running Go unit suite with detailed reports (-race)..."
	WARDYN_TEST_PG= ./scripts/test-report.sh unit -race ./...

# PG_REPORT names the report directory and PG_PKGS the packages; ci.yml's
# test-pg-shard matrix runs this target once per shard with a package subset.
PG_REPORT ?= pg
PG_PKGS ?= ./internal/store/... ./internal/db/... ./internal/secretstore/... ./internal/broker/... \
	./internal/api/... ./test/apie2e/... ./internal/recording/... ./cmd/wardynd/... ./internal/notify/... \
	./internal/livebus/...
test-report-pg: ## Postgres-gated suite with reports (needs WARDYN_TEST_PG)
# -p 1: every package in this suite shares ONE database (the WARDYN_TEST_PG
# DSN), and singleton state — site_config above all — is mutated by tests in
# internal/api AND test/apie2e. Parallel packages therefore race each other
# through the DB (seen: a site-config test vs the apie2e integrations
# PUT). Serializing packages costs ~1 min; per-package throwaway databases are
# the real fix if that minute ever matters.
	@echo "Running Postgres-gated suite with reports (requires WARDYN_TEST_PG)..."
	WARDYN_TEST_REPORT_NAME=$(PG_REPORT) ./scripts/test-report.sh pg -p 1 $(if $(PG_RUN),-run '$(PG_RUN)') $(PG_PKGS)

# The api shards: only the tests that skip without the DSN (scripts/pg-test-select.sh),
# not the ~4400 others the `go` unit job already runs under -race. PG_PART=i/n runs the
# i-th of n slices (ci.yml's matrix lists them); every testfloor.Mark(t, "pg") probe is in
# every slice, so each slice's skip floor still has to see them pass. The unit run guards
# the selection (test-report.sh).
PG_PART ?= 1/1
test-report-pg-api: PG_REPORT ?= pg-api
test-report-pg-api: ## An api slice of test-report-pg: just the Postgres-gated tests of internal/api and test/apie2e
	$(MAKE) test-report-pg PG_REPORT='$(PG_REPORT)' PG_PKGS='$(shell ./scripts/pg-test-select.sh --packages)' PG_RUN='$(shell ./scripts/pg-test-select.sh --part $(PG_PART))'

# The store shard, selected the same way: just the DSN-gated tests of the store, db, broker,
# cmd/wardynd, ... packages, sliced by PG_PART too (the unit run guards this selection as well).
test-report-pg-store: PG_REPORT ?= pg-store
test-report-pg-store: ## A store slice of test-report-pg: just the Postgres-gated tests of the store-side packages
	$(MAKE) test-report-pg PG_REPORT='$(PG_REPORT)' PG_PKGS='$(shell ./scripts/pg-test-select.sh --packages store)' PG_RUN='$(shell ./scripts/pg-test-select.sh --part $(PG_PART) $(shell ./scripts/pg-test-select.sh --packages store))'

# The whole tree under -tags docker, so the container-hardening driver
# (internal/runner/docker), internal/envbuild and the wardynd wiring that calls
# them — none of which the tagless build can even compile — are actually tested
# and measured, under -race (the concurrency-heavy sandbox lifecycle gets no
# race coverage from the tagless pass). No daemon needed: the real-Docker cases self-skip unless
# WARDYN_TEST_DOCKER=1, leaving the fakeDocker-backed tests to run anywhere.
test-report-docker: ## -tags docker suite with reports (fakeDocker; no daemon needed), under the race detector
	@echo "Running docker-tagged suite with reports (-race; fakeDocker; WARDYN_TEST_DOCKER=1 adds the real-daemon cases)..."
	WARDYN_TEST_PG= ./scripts/test-report.sh docker -race -tags docker ./...

# The whole tree under -tags docker,k8s (the production image's tags), so the
# k8s confinement substrate (internal/runner/k8s), the wardynd wiring that calls
# it and wardyn-runnerd's `docker && k8s` files (production_k8s.go) — none of
# which the tagless build can even compile — are actually tested and measured, under
# -race (drive provisioning, the teardown wait-for-gone poll and the orphan
# sweep all run concurrently against the apiserver). No cluster needed: the real-cluster case (test/conformance's TestConformanceK8s)
# self-skips unless WARDYN_TEST_K8S=1, leaving the fake-clientset-backed unit
# tests (internal/runner/k8s/*_test.go) to run anywhere.
test-report-k8s: ## -tags docker,k8s suite with reports (fake clientset; no cluster needed), under the race detector
	@echo "Running docker,k8s-tagged suite with reports (-race; fake clientset; WARDYN_TEST_K8S=1 + a kubeconfig adds the real-cluster conformance case)..."
	WARDYN_TEST_PG= ./scripts/test-report.sh k8s -race -tags docker,k8s ./...

# Coverage floor gate. Override with `make cover-check COVER_MIN=NN`.
# Enforced over the UNION of all three shipped builds (tagless + -tags docker +
# -tags docker,k8s), not the tagless subset alone — measuring only the tagless build
# reported a number for code that is not what ships. Pulling the excluded
# packages in moved the honest total from 67.1% (tagless-only) to 66.1%
# (docker union); the floor sits under that measurement with a margin for
# routine churn, per the RE-SET RULE below.
# scripts/cover-union.sh documents exactly what is and is not counted.
#
# RE-SET RULE (#174): a floor set AT the fresh measurement fails on noise —
# routine churn (a test reordered, a build-tag combination that shifts a few
# statements) trips CI for no real regression. A floor set far below it gates
# nothing — a real regression has room to land and still pass. The rule: run
# `make cover-check`, read the union total, and set COVER_MIN to the GREATEST
# INTEGER AT LEAST 1.0 BELOW that measurement (e.g. a 78.5% measurement sets
# COVER_MIN=77, never 78). Re-run this at every future re-set — do not
# rediscover the rule, and do not just bump the number up as coverage climbs;
# recompute it from the fresh measurement, which can also lower the floor when
# the old one had drifted to too thin a margin (that drift — 78 against a
# 78.3% measurement, 0.3 points of margin — is what made #174 necessary).
#
# HISTORY: W6-01 (v0.7.4 blind-verify lane) set 78 against a 78.3% measurement
# at tree 532ca5d4 — 3.3 points above the old 75 floor. #174 re-measured the
# union freshly after merging main (post-merge `make cover-check`: 80.4% —
# unit 80.7%, docker 80.3%, k8s 80.8%) and re-set the floor to 79 per the rule
# above. 0.9.0 (final tip fc3b9d995, hosted union 75.7%: unit 75.5, docker 75.5,
# k8s 75.8) re-set it to 74 by the same rule. 0.9 added about 24,000 statements,
# mostly store SQL and Postgres-backed handlers that only the Postgres suites
# exercise, and this union does not count those suites; everything else stays
# at about 79%. Counting the Postgres suites in the union is the follow-up.
COVER_MIN ?= 74
cover-check: test-report test-report-docker test-report-k8s ## Enforce the COVER_MIN floor over ALL THREE shipped builds, unioned
	@$(MAKE) --no-print-directory cover-union

# The floor alone, over the three profiles already on disk. ci.yml runs the
# three suites on separate runners and this once over their downloaded profiles.
cover-union: ## Enforce COVER_MIN over the unit/docker/k8s profiles already in test/reports/go
	@./scripts/cover-union.sh --self-test
	@./scripts/cover-union.sh $(COVER_MIN) test/reports/go/union \
		test/reports/go/unit/cover.out test/reports/go/docker/cover.out test/reports/go/k8s/cover.out

# ── pre-tag release gate ────────────────────────────────────────────────────
# `ci` PLUS the release-only checks. It used to be a hand-copied subset of ci's
# prerequisites, which made the PRE-TAG gate WEAKER than the MERGE gate (it
# skipped diagrams, helm-lint, compose-config, dco, npm-license and every UI
# job). Depending on `ci` means adding a gate to ci automatically strengthens
# the release gate. It PUSHES NOTHING and TAGS NOTHING.
#
# WARDYN_TEST_PG adds the Postgres lane, test-report-pg AND test-race-pg (CI
# always runs both; local runs say so loudly when they are skipped — X2-F24:
# this used to add only test-report-pg, so a local release-check never ran the
# race detector over the concurrency proofs CI gates on). Still not a full CI
# replica: the live-service jobs need a
# daemon or service — conformance, conformance-k8s, envbuild-integration,
# helm-install-test (with its desktop envelope), the Playwright ui-e2e and
# trivy — and run separately with those prerequisites; nightly.yml's
# multi-arch build (buildx-smoke) too. See RELEASING.md and ci.yml for their
# local setup.
release-check: ci ## Pre-tag gate: make ci + CHANGELOG (+ PG lane)
	@grep -q "## \[Unreleased\]" CHANGELOG.md || (echo "CHANGELOG missing [Unreleased]"; exit 1)
	@if [ -n "$$WARDYN_TEST_PG" ]; then \
	  echo "==> Postgres-gated suite" && $(MAKE) test-report-pg && \
	  echo "==> Postgres-gated suite under the race detector" && $(MAKE) test-race-pg; \
	else \
	  echo ">> SKIPPED test-report-pg + test-race-pg — set WARDYN_TEST_PG=postgres://... to run them (CI always does)"; \
	fi
	@echo ""
	@echo "release-check PASSED. NOT covered here: conformance, conformance-k8s,"
	@echo "envbuild-integration, helm-install-test, the Playwright ui-e2e, and"
	@echo "nightly.yml's multi-arch build — confirm CI is green on the commit, and"
	@echo "the multi-arch build green on it, before tagging (RELEASING.md)."

# One command from "fixes ready" to "published and verified": scripts/release-patch.sh
# (RELEASING.md, "The patch command"). Variables given on the make command line reach
# it as environment: V (required), BRANCH, MERGE, NOTES, BODY, HIGHLIGHTS, ISSUES,
# PHASE, DRY_RUN. DRY_RUN=1 makes no release commit, PR, release/* push, tag or
# Release, but it still pushes the candidate branch, dispatches nightly.yml (which
# pushes public staging images) and dispatches release.yml's promote dry run.
release-patch: ## Cut a patch release: make release-patch V=x.y.z (DRY_RUN=1 rehearses)
	@./scripts/release-patch.sh

# 20m, not 10m: this suite is no longer the runner-contract cases alone. 0.7.5's
# boot-egress measurement boots the REAL claude-code image, walks its first screens
# through a PTY and then waits out two fixed settle sleeps on the proxy's decision
# stream — 74-192 s measured, against its own
# 6m context. A -timeout expiry is a panic that discards every verdict already
# produced, so the ceiling belongs to the case that takes minutes, not the ones that
# take seconds. The two :local images it needs (wardyn/wardyn-proxy,
# wardyn/agent-claude-code) are built by ci.yml's `conformance` job right before this
# runs; locally they come from `make agent-images` / compose.
# Routed through scripts/test-report.sh (T-08/G9), not a bare `go test`: the
# must-pass floor there is what turns a capability flip or an unset probe
# (L0StructuralEgress, CreateStatusStop, ExecStream, ManagedFiles,
# TestBootEgress_NoFirstUseApproval quietly SKIPping) into a red job instead of
# a green one with fewer subtests. See test-report.sh's REQUIRE_PASS default
# for the exact set.
test-conformance-docker: ## Run the conformance suite on Docker (needs WARDYN_TEST_DOCKER=1)
	@echo "Running conformance tests on Docker (WARDYN_TEST_DOCKER=1 required; needs wardyn/wardyn-proxy:local + wardyn/agent-claude-code:local)..."
	WARDYN_TEST_DOCKER=1 WARDYN_TEST_REPORT_COVER=0 ./scripts/test-report.sh conformance-docker -tags docker -timeout 20m ./test/conformance/...
	@echo "Running docker L0 structural-egress negatives (#707: PR-time, not nightly-only)..."
	@echo "TestL0_MetadataUnreachable / TestL0_ProxyIsSoleEgressPath / TestL0_NoDNSExfil / TestL0_DNSQueryIsRecorded / TestL0_DNSResolverAfterAKeptRevive / TestL0_HostAddressUnreachable (internal/runner/docker/network_test.go, dns_live_test.go), and TestReplaceProxy_Live_AgentReachesTheNewProxyAtOnce (proxy_replace_live_test.go)"
	@echo "previously only ran in nightly.yml's docker-tagged-live job; a regression here would not"
	@echo "surface until the next nightly run. Scoped to just these seven by -run: the rest of"
	@echo "internal/runner/docker's docker-tagged suite is already covered by that nightly leg."
	@echo "Run through test-report.sh (l0-docker): a rename or a skip of any of them fails the job."
	WARDYN_TEST_DOCKER=1 WARDYN_TEST_REPORT_COVER=0 ./scripts/test-report.sh l0-docker -tags docker -timeout 10m -run '^(TestL0_(MetadataUnreachable|ProxyIsSoleEgressPath|NoDNSExfil|DNSQueryIsRecorded|DNSResolverAfterAKeptRevive|HostAddressUnreachable)|TestReplaceProxy_Live_AgentReachesTheNewProxyAtOnce)$$' ./internal/runner/docker/...
	@echo "Running the remote-runner internal_hosts pin (internal/api TestInternalHostsOnRunnerDocker: local dispatch -> runner wire -> the real proxy image)."
	@echo "Through test-report.sh (internal-hosts-docker): the test's testfloor.Mark makes a skip or a rename fail the job."
	WARDYN_TEST_DOCKER=1 WARDYN_TEST_REPORT_COVER=0 ./scripts/test-report.sh internal-hosts-docker -tags docker -timeout 10m -run '^TestInternalHostsOnRunnerDocker$$' ./internal/api/

# The key-service suite against real servers (T-33): the Vault Transit KEK and the
# Vault KV store on the official hashicorp/vault and openbao/openbao dev images, and
# the Kubernetes-auth leg on a throwaway kind cluster with Vault's Helm chart. Each
# script starts and removes everything it needs; the skip floor fails a skipped test.
test-kek-conformance: ## Live Vault + OpenBao key-service suite (needs docker)
	./scripts/kek-conformance.sh

test-kek-conformance-kind: ## Live Vault Kubernetes-auth leg on kind (needs docker, kind, kubectl, helm, jq)
	./scripts/kek-conformance-kind.sh

test-daemon-proxy-secret-kind: ## WARDYN_DAEMON_PROXY_SECRET on kind, 0440 + 0400 (T-59, #719; needs docker, kind, kubectl, helm)
	./scripts/daemon-proxy-secret-kind.sh

# 30m, not 10m: the ephemeral-disk case may spend opts.timeout() plus ephemeralEvictionBudget
# (7m) waiting for the kubelet ONCE PER FILL TARGET, and 0.7.5 gave it two (/tmp and the
# agent's workdir); #164 gave it a third (the toolchain cache root), plus one more operation
# timeout for the oversized sub-case — 24m of worst case before any other case in the suite runs
# at all. A -timeout expiry is a panic that discards every verdict already produced, so this is
# headroom for slow evictions, not a licence for a slower suite (pinned by
# TestEphemeralCaseBudgetFitsTheMakefileTimeout, which reads BOTH numbers). The margin over that
# 24m is the REST of the suite: a green k8s run is 457 s of other cases,
# and a ceiling set to the eviction
# case alone loses the whole run whenever the pathological case and an ordinary suite land
# together.
# Routed through scripts/test-report.sh (T-08/G9) — see test-conformance-docker
# above for why: AgentCannotReachAPIServer, CreateStatusStop and WaitExitCode
# must-pass here too.
# conformance-k8s uses the 30m default; the agent-sandbox job passes a longer one, since its keep and warm pool cases
# add their wait limits (TestAgentSandboxCaseBudgetsFitTheJobTimeout reads it from ci.yml).
CONFORMANCE_K8S_TIMEOUT ?= 30m
test-conformance-k8s: ## Run the conformance suite on Kubernetes (needs WARDYN_TEST_K8S=1 + a kubeconfig context)
	@echo "Running conformance tests on Kubernetes (WARDYN_TEST_K8S=1 + WARDYN_PROXY_IMAGE + WARDYN_TEST_K8S_AGENT_IMAGE required; uses the current kubeconfig context)..."
	WARDYN_TEST_K8S=1 WARDYN_TEST_REPORT_COVER=0 ./scripts/test-report.sh conformance-k8s -tags k8s -timeout $(CONFORMANCE_K8S_TIMEOUT) ./test/conformance/...

# H1 (review round 2): the conformance agent image MUST carry wardyn-rec —
# k8s's SessionRecording is unconditionally true (exec.go's recordCmd has no
# opt-out, unlike docker's Config.Record), so a bare busybox took the
# never-exercises-recording path and the conformance gate never actually
# proved recording works. Stages a fresh wardyn-rec binary (not a
# builder-stage duplicate) into a throwaway build context — mirrors
# test-envbuild-integration's own tools-staging recipe.
CONFORMANCE_AGENT_IMAGE ?= wardyn/conformance-agent:local
build-conformance-agent-image: ## Build the conformance agent image: busybox, wardyn-rec and an idle agent-run stub (deploy/kind/Dockerfile.conformance-agent)
	@echo "Building the conformance agent image ($(CONFORMANCE_AGENT_IMAGE))..."
	@set -eu; \
	tools_dir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tools_dir"' EXIT; \
	CGO_ENABLED=0 GOOS=linux go build -o "$$tools_dir/wardyn-rec" ./cmd/wardyn-rec; \
	docker build -f deploy/kind/Dockerfile.conformance-agent -t $(CONFORMANCE_AGENT_IMAGE) "$$tools_dir"

# The run inputs cases' agent image: the same contents on Alpine with curl, which the staging script needs
# (deploy/kind/Dockerfile.conformance-inputs-agent).
CONFORMANCE_INPUTS_IMAGE ?= wardyn/conformance-inputs-agent:local
build-conformance-inputs-image: ## Build the run inputs conformance agent image: Alpine with curl, wardyn-rec and an idle agent-run stub
	@echo "Building the run inputs conformance agent image ($(CONFORMANCE_INPUTS_IMAGE))..."
	@set -eu; \
	tools_dir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tools_dir"' EXIT; \
	CGO_ENABLED=0 GOOS=linux go build -o "$$tools_dir/wardyn-rec" ./cmd/wardyn-rec; \
	docker build -f deploy/kind/Dockerfile.conformance-inputs-agent -t $(CONFORMANCE_INPUTS_IMAGE) "$$tools_dir"

test-conformance-stub: ## Run the driver-agnostic conformance honesty stub (no cluster needed)
	@echo "Running driver-agnostic conformance honesty-stub tests (no cluster required)..."
	go test -v -timeout 2m ./test/conformance/...

# ── real-daemon envbuild integration (U064) ─────────────────────────────────
# TestBuild_SmokeDockerd is the ONLY test that drives the real envbuilder
# push -> finalize-FROM-pushed -> pull cycle (and thus the pushedBaseRef
# assumption in builder.go) end-to-end against a live daemon. It never ran in
# CI because it is triple-gated on WARDYN_TEST_DOCKER + a writable registry
# (WARDYN_TEST_CACHE_REPO) + a runner-tools dir (WARDYN_TEST_TOOLS_DIR), and no
# job provisioned the latter two. This target provisions all three against the
# ambient daemon and runs just that package, so the assumption is validated
# automatically. Bounded to internal/envbuild (single test, 15m cap).
#
# Networking: the build container must reach the loopback git server + registry
# the test stands up on 127.0.0.1. That only works under HOST networking, and
# only when the daemon shares the host network namespace — a host-native dockerd
# (ubuntu-latest CI, or a native local dockerd). The test defaults to "host"
# (override with WARDYN_ENVBUILD_TEST_NETWORK). This target CANNOT pass against a
# VM-based daemon like Docker Desktop: the build container cannot reach the
# WSL/host loopback in any network mode. The tools are staged from the same
# in-repo sources the agent images ship (cmd/* + deploy/images/*), so the
# finalize COPY has real binaries to layer, not stubs.
#
# Also routed through scripts/test-report.sh (T-08/G9): the "unsupported
# daemon" skip cases in integration_test.go / agent_tool_integration_test.go
# have to actually SUCCEED on this target's own provisioned daemon+registry,
# so a skip here is real news, not a self-skip disguised as green.
# WARDYN_TEST_REPORT_TAIL=210 puts a failed build's last 200 log lines (the step
# that failed) in the job log, where the default 8 showed only envbuilder's trailer.
test-envbuild-integration: ## Real-daemon envbuild push/pull smoke test (needs Docker)
	@echo "Running real-daemon envbuild integration tests (U064; requires Docker)..."
	@set -eu; \
	tools_dir="$$(mktemp -d)"; \
	trap 'docker rm -f wardyn-envbuild-registry >/dev/null 2>&1 || true; rm -rf "$$tools_dir"' EXIT; \
	echo "==> staging runner tools into $$tools_dir"; \
	go build -o "$$tools_dir/" ./cmd/wardyn-rec ./cmd/wardyn-git-helper ./cmd/wardyn-agent-config; \
	cp deploy/images/claude-code/agent-run "$$tools_dir/agent-run"; \
	cp deploy/images/common/agent-run-lib.sh "$$tools_dir/agent-run-lib.sh"; \
	chmod +x "$$tools_dir/agent-run" "$$tools_dir/agent-run-lib.sh"; \
	echo "==> starting throwaway registry $(ENVBUILD_REGISTRY_IMAGE) on 127.0.0.1:5000"; \
	docker rm -f wardyn-envbuild-registry >/dev/null 2>&1 || true; \
	docker run -d --name wardyn-envbuild-registry -p 127.0.0.1:5000:5000 $(ENVBUILD_REGISTRY_IMAGE) >/dev/null; \
	echo "==> running the real-daemon envbuild tests (git-clone smoke + agent-CLI bake proof + build-stream image ID proof)"; \
	WARDYN_TEST_DOCKER=1 \
	WARDYN_TEST_CACHE_REPO=localhost:5000/wardyn-envbuild-test \
	WARDYN_TEST_TOOLS_DIR="$$tools_dir" \
	WARDYN_TEST_REPORT_COVER=0 \
	WARDYN_TEST_REPORT_TAIL=210 \
	./scripts/test-report.sh envbuild -tags docker -run 'TestBuild_SmokeDockerd|TestBuildFromDevcontainerFiles_BakesAgentCLI|TestFinalizeBase_IDEqualsTheDaemonsAuxID' -timeout 40m ./internal/envbuild/

# Live full-stack security e2e (L0 egress, metadata block, kill cascade,
# brokered creds, recording). Heavy: stands up the compose stack. Guarded by
# WARDYN_TEST_DOCKER=1 inside the script. Runs in the nightly workflow.
test-e2e: ## Live security e2e: L0 egress, metadata block, kill cascade (needs Docker)
	@echo "Running live security e2e (requires Docker; WARDYN_TEST_DOCKER=1)..."
	WARDYN_TEST_DOCKER=1 ./test/e2e/e2e.sh

# Shared-host concurrency acceptance test: two project-scoped stacks up at once,
# proving no name/network/volume/port collision, cross-network isolation, and that
# one job's `down --volumes` never tears down another's. Needs wardyn/wardynd:local.
test-e2e-concurrent: ## Two project-scoped stacks up at once: no collision, net isolation
	@echo "Running 2-job shared-host concurrency test (requires Docker + wardyn/wardynd:local)..."
	@docker image inspect wardyn/wardynd:local >/dev/null 2>&1 || $(MAKE) -s compose-build
	./scripts/test-concurrent.sh

# Live TASK e2e: real sandboxes running the test/e2e/tasks corpus, graded on
# final workspace STATE (did the agent actually do the work?), plus per-tier
# allow/block confinement, interactive PTY, and recording-replay. The $0 oracle
# lane runs by default; add WARDYN_E2E_REAL_MODEL=1 for the real claude-code lane
# (needs a model provider connected to the stack under test). Guarded by
# WARDYN_TEST_DOCKER=1 inside the script.
test-e2e-live: ## Live TASK e2e: real sandboxes run the corpus, graded on state
	@echo "Running live TASK e2e (real sandboxes + graders; requires Docker)..."
	WARDYN_TEST_DOCKER=1 ./scripts/run-e2e-live.sh

# Live BYOI e2e: an operator-supplied base image (stock/harness/hostile/
# nonexistent) is wrapped with the runner tools and every sandbox control is
# proven to hold, including the fail-closed agent-run --selftest launch gate.
# Needs Docker + the envbuild path; the script self-skips without
# WARDYN_TEST_DOCKER=1.
test-e2e-byoi: ## Live BYOI e2e: wrap stock/harness/hostile bases + selftest gate
	@echo "Running live BYOI e2e (wrap + selftest gate; requires Docker)..."
	WARDYN_TEST_DOCKER=1 ./scripts/run-e2e-byoi.sh

# Live SSH gateway e2e: exec exit-code propagation, sftp put/get byte-compare,
# a -L forward against an in-sandbox loopback listener, the ssh.exec/ssh.sftp.transfer/
# ssh.forward audit rows, a saved ssh-<session> recording, a foreign-key
# denial, and the concurrency case (sftp transfer + a second exec, same run).
# Brings up its OWN dedicated compose stack (project "wardynv05e2e", ports
# 18080/15432/12222) and tears it down after — never touches another stack.
# Needs Docker + real ssh/sftp/jq clients; the script self-skips without
# WARDYN_TEST_DOCKER=1.
test-e2e-ssh: ## Live SSH gateway e2e: exec/sftp/-L forward/recording/denial/concurrency
	@echo "Running live SSH gateway e2e (dedicated compose stack; requires Docker)..."
	WARDYN_TEST_DOCKER=1 ./scripts/run-e2e-ssh.sh

test-e2e-ssh-editors: ## Real editor clients (Mutagen, JetBrains backend) in a container against the live SSH gateway
	@echo "Running the editors e2e (dedicated compose stack; requires Docker)..."
	WARDYN_TEST_DOCKER=1 WARDYN_E2E_SSH_EDITORS=1 ./scripts/run-e2e-ssh.sh

# The same gateway on the OTHER substrate: the sandbox is a Pod, reached
# through Runner.Attach/ExecStream's k8s implementation. Proves the exec lane
# ('id' exits 0 + exit-code propagation), the pty lane, and the ssh.exec +
# session.attach{transport:ssh} audit rows. sftp/-L are skipped OUT LOUD (an
# image contract, not a substrate one — the script says why, docs/SSH.md
# "Image contract (BYOI)" is canonical); the compose lane above proves those.
# Runs against the cluster `make kind-quickstart` leaves behind — it never
# creates or deletes one — and self-skips without WARDYN_TEST_K8S=1.
# nightly.yml's kind-survival-walk runs the script on the quickstart cluster that job brings up.
test-e2e-ssh-k8s: ## Live SSH gateway e2e on Kubernetes (needs a kind-quickstart cluster up)
	@echo "Running live SSH gateway e2e on Kubernetes (existing kind-quickstart cluster; shell lane only)..."
	WARDYN_TEST_K8S=1 ./scripts/run-e2e-ssh-k8s.sh

# Live UI-sandbox gateway e2e: the ticket -> enter -> cookie -> code-server
# handoff on the SECOND origin, the ui.* audit rows (and the session.attach row
# that must NOT appear), an undeclared app and a foreign run's ticket both
# refused 403, the inbound/outbound header strips asserted against an
# in-sandbox echo responder, and the exec baseline (relayed socat execs pooled,
# then reaped by the idle timeout). Brings up its OWN dedicated compose stack
# (project "wardynv06uisbx", ports 18081/15433/18083) with both listeners wired
# and tears it down after -- never touches another stack. Needs Docker + curl +
# jq and the code-server image (built on demand: make agent-image-vscode);
# self-skips without WARDYN_TEST_DOCKER=1.
test-e2e-ui-sandbox: ## Live UI-sandbox relay e2e: handoff/audit/403s/header strips/exec baseline
	@echo "Running live UI-sandbox gateway e2e (dedicated compose stack; requires Docker)..."
	WARDYN_TEST_DOCKER=1 ./scripts/run-e2e-ui-sandbox.sh

# The model-providers seeding path a rebuilt kind-sso-walk.sh would need: PUT
# /model-providers + PUT /agent-providers wiring a roster default, UID-backed
# (not id-backed) per-person credential capture, no legacy WARDYN_BEDROCK_*
# env reaching the daemon, and failure propagation on a bad roster/provider
# write. Headless (WARDYN_RUNNER=none — no kind, no docker sandbox); needs
# Docker only for a throwaway Postgres. Self-skips without WARDYN_TEST_DOCKER=1.
test-provider-seed: ## Model-providers seeding path: UID-keyed credential capture (needs Docker)
	@echo "Running model-providers seeding path test (headless; requires Docker for Postgres)..."
	WARDYN_TEST_DOCKER=1 ./scripts/test-kind-sso-provider-seed.sh

govulncheck: ## Scan for known vulnerabilities (tagless + -tags docker + -tags docker,k8s)
	@echo "Running govulncheck (tagless + -tags docker + -tags docker,k8s, the shipped builds)..."
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) -tags docker ./...
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) -tags docker,k8s ./...

staticcheck: staticcheck-tagless staticcheck-docker staticcheck-k8s ## Static analysis (tagless + -tags docker + -tags docker,k8s)

# staticcheck asks `go list -export` to compile the whole tree before it analyses anything. With a cold build cache
# that may put internal/api's package and its test variant in memory at once (one race/coverage test compile of it
# peaks at about 14 GiB, 11 without DWARF, in scripts/ci-api-prebuild.sh): on a 16 GB runner the passing attempts
# swapped for 20 of their 37 minutes, with the analysis after it using about 4 GB. This compiles internal/api and
# what it imports first, one worker, through the same `go list` the loader runs, so the loader finds it all in the
# build cache. It runs without -e, so a failed compile stops here with its error. The same packages, tags and checks
# run. CI gives both steps the same GOFLAGS (a different value is another cache key). STATICCHECK_PREBUILD_PROCS, when
# set, is the compile's GOMAXPROCS: at -p 1 cmd/go gives the compiler a backend worker per P, and CI sets 2 to hold its peak down.
comma := ,
define staticcheck_prebuild
@echo "Compiling internal/api first, one worker..."
env $${STATICCHECK_PREBUILD_PROCS:+GOMAXPROCS=$$STATICCHECK_PREBUILD_PROCS} go list -export -deps -test -compiled -find=false -pgo=off -buildvcs=false -p 1 $(1) -f '{{.ImportPath}}' ./internal/api/ >/dev/null
endef

# One target per tag set, so CI can give each whole-tree pass a runner of its own: the three in one job
# outgrew a hosted runner's memory and swapped past the job's time limit.
staticcheck-tagless:
	@echo "Running staticcheck (tagless)..."
	$(call staticcheck_prebuild,)
	go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...

# The -tags docker pass peaks closest to a hosted runner's memory and has lost the runner (#4247): a lower GOGC
# makes the collector run sooner, beside CI's soft GOMEMLIMIT, trading some time for a lower peak. GOGC overrides it.
staticcheck-docker:
	@echo "Running staticcheck (-tags docker)..."
	$(call staticcheck_prebuild,-tags docker)
	GOGC=$${GOGC:-50} go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) -tags docker ./...

staticcheck-k8s:
	@echo "Running staticcheck (-tags docker,k8s)..."
	$(call staticcheck_prebuild,-tags docker$(comma)k8s)
	go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) -tags docker,k8s ./...

# go.mod/go.sum must stay tidy: `go mod tidy` produces no diff. A stray require,
# or an indirect that a test/code now imports directly (e.g. moby/docker-image-spec
# used by internal/envbuild/fake_test.go), would otherwise drift uncaught. `-diff`
# prints the tidy diff and exits nonzero when untidy WITHOUT mutating go.mod/go.sum,
# so it never clobbers uncommitted edits (unlike a tidy + git checkout dance).
tidy-check: ## Fail if go.mod/go.sum are untidy (go mod tidy -diff)
	@echo "Checking go.mod/go.sum are tidy (go mod tidy -diff must be empty)..."
	go mod tidy -diff

lint: ## go vet (all tag sets) + golangci-lint size/complexity + file-size + migration-numbering + script-hazard + freed-port + actionlint gates + console ESLint
	@echo "Running go vet (default + docker + docker,k8s tags)..."
	go vet ./...
	go vet -tags docker ./...
	go vet -tags docker,k8s ./...
	@echo "Running golangci-lint $(GOLANGCI_LINT_VERSION) (function-size/complexity gate, .golangci.yml)..."
	GOLANGCI_LINT_CACHE=$(CURDIR)/.golangci-cache go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...
	@echo "Running file-size gate (scripts/check-file-size.sh)..."
	./scripts/check-file-size.sh
	@echo "Running doc-form gate (scripts/doc-form.sh)..."
	./scripts/doc-form.sh
	@echo "Running doc-link gate (scripts/check-doc-links.sh)..."
	./scripts/check-doc-links.sh --selftest
	./scripts/check-doc-links.sh
	@echo "Running fixture-date gate (scripts/check-fixture-dates.sh)..."
	./scripts/check-fixture-dates.sh
	@echo "Running image-pin gate (scripts/check-image-pins.sh)..."
	./scripts/check-image-pins.sh
	@echo "Running workflow-artifact gate (scripts/check-workflow-artifacts.sh)..."
	./scripts/check-workflow-artifacts.sh
	@echo "Running script-hazard gate (scripts/check-script-hazards.sh)..."
	./scripts/check-script-hazards.sh --selftest
	./scripts/check-script-hazards.sh
	@echo "Running freed-port gate (scripts/check-freed-ports.sh)..."
	./scripts/check-freed-ports.sh --selftest
	./scripts/check-freed-ports.sh
	@echo "Running Helm template-file gate (scripts/check-helm-templates.sh)..."
	./scripts/check-helm-templates.sh
	./scripts/check-helm-templates.sh deploy/helm/wardyn-runnerd
	@echo "Running macOS VM selector gate (scripts/check-macvm-selectors.sh)..."
	./scripts/check-macvm-selectors.sh --selftest
	@echo "Running migration-numbering gate (scripts/check-migration-numbers.sh)..."
	./scripts/check-migration-numbers.sh
	@echo "Running actionlint $(ACTIONLINT_VERSION) (workflow YAML)..."
	# -shellcheck= disables actionlint's embedded shellcheck pass: whether it
	# runs, and which findings it reddens the build on, depends on whatever
	# shellcheck happens to be on the runner's PATH (or absent, as it is on a
	# bare local checkout) — the rest of the repo treats shellcheck as
	# best-effort (scripts/test-desktop-profile.sh, scripts/test-install-sh.sh
	# only run it `if command -v shellcheck`), and actionlint's own YAML/
	# expression checks are what this gate is actually for.
	go run github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION) -shellcheck=
	@echo "Running console ESLint (react-hooks + no-floating-promises, ui/eslint.config.js)..."
	cd ui && pnpm install --frozen-lockfile && pnpm lint

doc-links: ## Resolve every relative Markdown link and heading anchor in tracked docs (also part of `make lint`)
	./scripts/check-doc-links.sh --selftest
	./scripts/check-doc-links.sh

# The shell half of the test suite: each of these pins a fixed regression in
# scripts/ that no Go test can see (up.sh's reset warnings, the compose
# namespace/port derivation, up-policy's parsing). Daemon-free by selection —
# test-podman.sh is deliberately NOT here (needs a podman host), and
# scripts/test-reset-all-sandbox-reap.sh needs a live daemon so it runs in
# nightly.yml's test-drive job instead. up_doctor_ports_test self-skips when
# no reachable daemon exists, so it is safe in the daemon-free set.
test-scripts: ## Daemon-free shell regression tests (scripts/test-*.sh)
	@echo "Running daemon-free shell regression tests..."
	./scripts/lib/common_clone_present_test.sh
	./scripts/lib/nightly_ssh_e2e_test.sh
	./scripts/lib/up_doctor_ports_test.sh
	./scripts/lib/walk_api_test.sh
	./scripts/test-agent-sandbox-class-check.sh
	./scripts/test-check-managed-settings-drift.sh
	./scripts/test-ci-api-prebuild.sh
	./scripts/test-ci-cache-prune.sh
	./scripts/test-ci-candidate-marker.sh
	./scripts/test-ci-classify.sh
	./scripts/test-ci-pick-dispatched-run.sh
	./scripts/test-ci-run-isolation.sh
	./scripts/test-ci-wait-run.sh
	./scripts/test-claims-match-code.sh
	./scripts/test-codeql-sarif-drop.sh
	./scripts/test-compose-cap-drop.sh
	./scripts/test-compose-ns-registry-port.sh
	./scripts/test-cp-outage-walk.sh
	./scripts/test-dco.sh
	./scripts/test-desktop-profile.sh
	./scripts/test-desktop-envelope-trust.sh
	./scripts/test-desktop-install.sh
	./scripts/test-runner-units.sh
	./scripts/test-runner-pkg.sh
	./scripts/test-runner-pkg-dry-run.sh
	./scripts/test-runner-install-stage.sh
	./scripts/test-pkg-postinstall.sh
	./scripts/test-min-os-guard.sh
	./scripts/test-runner-limits.sh
	./scripts/test-service-supervisor.sh
	./scripts/test-clone-state.sh
	./scripts/test-agent-config-layer.sh
	./scripts/test-git-identity.sh
	./scripts/test-stage-agent-binary.sh
	./scripts/test-stop-host.sh
	./scripts/test-doc-form.sh
	./scripts/test-doc-links.sh
	./scripts/test-e2e-backend-down.sh
	./scripts/test-e2e-harness.sh
	./scripts/test-e2e-lane-kill-tree.sh
	./scripts/test-e2e-live-base-url.sh
	./scripts/test-e2e-quarantine.sh
	./scripts/test-e2e-recording-step.sh
	./scripts/test-fetch-gate-tools.sh
	./scripts/test-fixture-dates.sh
	./scripts/test-forward-port-check.sh
	./scripts/test-forward-port-arrive.sh
	./scripts/test-gaps.sh --self-test
	./scripts/test-gpl-source-offer.sh
	./scripts/test-green-by-tree.sh
	./scripts/test-helm-schema.sh
	./scripts/test-helm-templates.sh
	./scripts/test-image-pins.sh
	./scripts/test-image-build-logs.sh
	./scripts/test-install-cli.sh
	./scripts/test-install-sh-trust.sh
	./scripts/test-install-sh-upgrade.sh
	./scripts/test-install-sh.sh
	./scripts/test-k6-rerun-rate.sh
	./scripts/test-kind-agent-sandbox-qual.sh
	./scripts/test-kind-follow-main.sh
	./scripts/test-kind-server-outage-walk.sh
	./scripts/test-kind-sso-walk-log.sh
	./scripts/test-lane-preflight.sh
	./scripts/test-migration-numbers.sh
	./scripts/test-multiarch-staged-refusal.sh
	./scripts/test-narrate-speakable.sh
	./scripts/test-nightly-migration-merge-check.sh
	./scripts/test-ops-drive-restore.sh
	./scripts/test-overlay-proof.sh
	./scripts/test-rekey-fingerprint-check.sh
	./scripts/test-release-check.sh
	./scripts/test-release-commit.sh
	./scripts/test-release-image-tag.sh
	./scripts/test-test-report.sh
	./scripts/test-test-drive.sh
	./scripts/test-release-patch.sh
	./scripts/test-report-diagnostics.sh
	./scripts/test-repo-guards.sh
	./scripts/test-repo-scan-ok.sh
	./scripts/test-reset-all-stack-scope.sh
	./scripts/test-reset-capture-hint.sh
	./scripts/test-reset-host-gate.sh
	./scripts/test-reset-network-ns.sh
	./scripts/test-setup-launch.sh
	./scripts/test-third-party-notices.sh
	./scripts/test-up-seed-host-proxy.sh
	./scripts/test-up-policy.sh
	./scripts/test-up-probes.sh
	./scripts/test-workspace-probes.sh
	./scripts/test-ui-licenses-tsv.sh
	./scripts/test-verify-release.sh
	./scripts/test-workflow-artifacts.sh

# ── CI supply-chain / deploy gates (single-sourced, called by ci.yml) ────────
# Each target below is the authority for one CI gate: ci.yml runs `make <target>`
# so the tool + version + flags live in exactly one place.

# Secret scan over full git history (NOT gitleaks-action, whose default scan
# range is only the triggering diff — see ci.yml's gitleaks-job comment).
# --log-opts scopes the scan to THIS branch's own history: gitleaks' default
# (no --log-opts) is `git log --full-history --all`, which also scans every
# other fetched branch (fetch-depth: 0 fetches all of them) — an unmerged
# branch's own finding then reds every unrelated PR and main alike (#372/G6).
# Passing --log-opts replaces gitleaks' whole default (`--full-history --all
# --diff-filter=tuxdb`), so the diff filter is restated (#665).
GITLEAKS_LOG_OPTS ?= HEAD --full-history --diff-filter=tuxdb
gitleaks: ## Scan this branch's own git history for committed secrets
	@echo "Scanning git history (log-opts: $(GITLEAKS_LOG_OPTS)) for secrets with gitleaks $(GITLEAKS_VERSION)..."
	go run github.com/zricethezav/gitleaks/v8@$(GITLEAKS_VERSION) git -c .gitleaks.toml --log-opts="$(GITLEAKS_LOG_OPTS)" -v

# Every Go dependency licence must be on licenses/ALLOWED-LICENSES.txt.
#
# This is an ALLOWLIST, not a disallowed-type list, and the difference is
# load-bearing. go-licenses' own default is --disallowed_types=forbidden,unknown;
# the previous --disallowed_types=forbidden,restricted here added `restricted`
# but SILENTLY DROPPED `unknown`, so a module with no detectable licence passed a
# gate that would have caught it out of the box. `reciprocal` (MPL/EPL/CDDL) was
# allowed under either. The two flags are mutually exclusive (see
# `go-licenses check --help`), so closing all three holes means swapping, not
# adding. Verified zero-cost: shipped modules classify as type `notice`.
#
# go-licenses has no -tags flag, so the docker-tagged deps (moby/moby/*,
# containerd/errdefs) and the k8s-tagged deps (k8s.io/client-go et al) are
# covered by driving the tag through GOFLAGS on the later passes (U112). The
# fourth pass is the real production build invocation (GO_BUILD_TAGS=docker,k8s).
ALLOWED_LICENSES_FILE ?= licenses/ALLOWED-LICENSES.txt
# One-token lines only: a scoped "<id> <package>" line is a UI package exception, never a Go one.
GO_LICENSE_ALLOW ?= $(shell grep -vE '^[[:space:]]*(\#|$$)' $(ALLOWED_LICENSES_FILE) | awk 'NF == 1' | paste -sd,)

licenses: ## Every Go dependency licence must be on licenses/ALLOWED-LICENSES.txt (all tag sets)
	@echo "Checking Go dependency licences against $(ALLOWED_LICENSES_FILE) (tagless + docker + k8s + docker,k8s)..."
	@test -n "$(GO_LICENSE_ALLOW)" || { echo "ERROR: allowlist $(ALLOWED_LICENSES_FILE) is empty or unreadable — failing closed"; exit 1; }
	go run github.com/google/go-licenses@$(GO_LICENSES_VERSION) check --allowed_licenses=$(GO_LICENSE_ALLOW) ./...
	GOFLAGS=-tags=docker go run github.com/google/go-licenses@$(GO_LICENSES_VERSION) check --allowed_licenses=$(GO_LICENSE_ALLOW) ./...
	GOFLAGS=-tags=k8s go run github.com/google/go-licenses@$(GO_LICENSES_VERSION) check --allowed_licenses=$(GO_LICENSE_ALLOW) ./...
	GOFLAGS=-tags=docker,k8s go run github.com/google/go-licenses@$(GO_LICENSES_VERSION) check --allowed_licenses=$(GO_LICENSE_ALLOW) ./...

# Helm chart lint + template-render (must render the load-bearing objects).
#
# MANY renders, because ONE render only ever exercises the default branch of
# every {{ if }} in templates/ — and every hardening switch this chart has is
# off/other-side by default:
#   1. defaults (+ an admin token, which the chart now requires): the
#      external-Secret / persistence-off / created-ServiceAccount /
#      k8s-runner-off / ssh-off side;
#   2. ci/all-on-values.yaml — the other side of each of those in one go,
#      INCLUDING k8s.enabled (a different runsNamespace, exercising the
#      control-plane NetworkPolicy's extra ingress peer) and ssh.enabled;
#   3-7. the five refusals, asserted BY MESSAGE: a render that fails for the
#      wrong reason is a false green, which is the whole point of these guards.
#   8. the replicas refusal's documented override, asserted to still RENDER —
#      a guard with no way past would be a wall, not a guard.
#   9. 0.6.5 additions, each side: k8s.rbac.create=false and its
#      --reuse-values nil-safety twin (k8s.rbac=null); secrets.ageKeySecretRef
#      wiring and its two-sources refusal; defaultPolicy's env-precedence and
#      invalid-JSON refusal. (The NetworkPolicy podSelector narrowing and the
#      Ingress/ConfigMap objects are asserted inline inside renders 1 and 2
#      above, not a render of their own.)
# The recipe goes on to render each later switch the same way; the list above is the first nine.
# No kubeconform: it resolves schemas at runtime from an unpinned upstream ref,
# which would trade a network-free gate for a flaky one and break the pinning
# discipline scripts/check-image-pins.sh exists to enforce.
helm-lint: ## Lint + template-render both Helm charts (default + all-on values + the refusals; runnerd RBAC parity)
	@echo "Linting + rendering the Helm chart..."
	./scripts/check-helm-templates.sh
	./scripts/test-helm-runnerd.sh
	./scripts/test-helm-agent-sandbox.sh
	./scripts/test-helm-pod-adoption.sh
	./scripts/test-helm-warm-pools.sh
	./scripts/test-helm-groundtruth.sh
	./scripts/test-helm-spire.sh
	./scripts/test-helm-pod-hardening.sh
	./scripts/test-helm-env-once.sh
	./scripts/test-helm-ingress-ports.sh
	./scripts/test-helm-acr-identity.sh
	helm lint ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true); \
	echo "$$out" | grep -q "kind: Deployment" || { echo "chart rendered no Deployment"; exit 1; }; \
	echo "$$out" | grep -q "kind: Service" || { echo "chart rendered no Service"; exit 1; }; \
	echo "$$out" | grep -q "kind: NetworkPolicy" || { echo "chart rendered no NetworkPolicy (default-on L0 egress control)"; exit 1; }; \
	echo "$$out" | grep -q "runAsNonRoot: true" || { echo "chart rendered no runAsNonRoot: true securityContext"; exit 1; }; \
	echo "$$out" | grep -q "readOnlyRootFilesystem: true" || { echo "chart rendered no readOnlyRootFilesystem: true securityContext"; exit 1; }; \
	echo "$$out" | grep -q "terminationGracePeriodSeconds: 85$$" || { echo "chart no longer renders terminationGracePeriodSeconds: 85 — the Kubernetes default of 30s SIGKILLs wardynd's orderly stop (HTTP 15s + detached work 50s + audit flush 15s) mid-teardown"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_ADMIN_TOKEN" || { echo "chart rendered no WARDYN_ADMIN_TOKEN — the API would 401 every request"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_RECORDING_STORE" | grep -q 'value: "off"' || { echo "chart no longer pins WARDYN_RECORDING_STORE=off on a stock install — with wardynd's pg default it silently persists every PTY asciicast into Postgres, forever, while values.yaml/README say recording is off (and 0.7.0's fs + empty-dir spelling crash-looped the pod)"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_RECORDING_DIR" && { echo "chart set WARDYN_RECORDING_DIR without persistence — an empty value keeps wardynd's default, which writes to the read-only root FS"; exit 1; }; \
	pon=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set persistence.enabled=true); \
	echo "$$pon" | grep -A1 "name: WARDYN_RECORDING_STORE" | grep -q 'value: "fs"' || { echo "chart with persistence on no longer selects the fs store"; exit 1; }; \
	echo "$$pon" | grep -A1 "name: WARDYN_RECORDING_DIR" | grep -q 'value: "/data/recordings"' || { echo "chart with persistence on left WARDYN_RECORDING_DIR off the persistent mount"; exit 1; }; \
	echo "$$pon" | grep -A15 "kind: PersistentVolumeClaim" | grep -q "helm.sh/resource-policy: keep" || { echo "the persistence PVC lost helm.sh/resource-policy: keep — turning persistence off (as HA requires) or uninstalling would delete every fs recording and the audit quarantine"; exit 1; }; \
	echo "$$out" | grep -A5 "^    - from:" | grep -q "key: wardyn.managed" || { echo "chart ingress default is not same-namespace minus run pods"; exit 1; }; \
	echo "$$out" | grep -A4 "podSelector:" | grep -q "app.kubernetes.io/component: control-plane" || { echo "NetworkPolicy podSelector no longer pins to the control-plane pod — a sandbox pod with a matching name+instance label would inherit wardynd's own egress"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'namespaceSelector: {}')" = "1" ] || { echo "unexpected namespaceSelector: {} peer (only the DNS egress rule may be cluster-wide)"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'automountServiceAccountToken: false')" = "2" ] || { echo "default render does not show automount:false exactly twice (the created ServiceAccount object + the pod spec) — k8s.enabled and ssh.enabled both default off, so both must still default-deny the API server token"; exit 1; }; \
	echo "$$out" | grep -A14 "readinessProbe:" | grep -q 'path: "/healthz"' || { echo "the readinessProbe default is no longer /healthz — a Postgres that refuses connections would take every pod out of its Service again"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'path: /healthz')" = "2" ] || { echo "expected exactly 2 probes still on /healthz (liveness + startup)"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'kind: ConfigMap')" = "0" ] || { echo "default render (no defaultPolicy set) still created a ConfigMap"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'WARDYN_DEFAULT_POLICY')" = "0" ] || { echo "default render (no defaultPolicy set) still set WARDYN_DEFAULT_POLICY"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'kind: Ingress')" = "0" ] || { echo "default render (ingress.enabled=false) still created an Ingress"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'WARDYN_SCIM')" = "0" ] || { echo "default render (scim.enabled=false) rendered a WARDYN_SCIM variable — SCIM is off by default and must mount no route"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'trusted-ca\|WARDYN_TRUSTED_CA_FILE')" = "0" ] || { echo "default render (no trustedCA set) rendered part of the corporate-CA surface — the switch is off by default and must render NONE of its five objects"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'site-config-seed\|WARDYN_SITE_CONFIG_SEED_FILE')" = "0" ] || { echo "default render (no siteConfigSeed set) rendered part of the site-config seed surface — empty by default, it must render no ConfigMap, volume or variable"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set basePath=/wardyn); \
	echo "$$out" | grep -A1 "name: WARDYN_BASE_PATH" | grep -q 'value: "/wardyn"' || { echo "basePath did not reach wardynd as WARDYN_BASE_PATH"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'path: /wardyn/healthz')" = "2" ] || { echo "basePath: liveness + startup probes are not under it — wardynd 404s /healthz outside the base path"; exit 1; }; \
	echo "$$out" | grep -q 'path: "/wardyn/healthz"' || { echo "basePath: readinessProbe is not under it"; exit 1; }; \
	out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set basePath=/wardyn --set-string env.WARDYN_BASE_PATH= --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.bearerTokenSecret.name=wardyn-metrics --set metrics.serviceMonitor.bearerTokenSecret.key=token); \
	echo "$$out" | grep -A1 "name: WARDYN_BASE_PATH" | grep -q 'value: ""' || { echo "an empty env.WARDYN_BASE_PATH no longer reaches wardynd as empty"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'path: /healthz')" = "2" ] && echo "$$out" | grep -q 'path: "/healthz"' && echo "$$out" | grep -q 'path: "/metrics"' || { echo "an empty env.WARDYN_BASE_PATH serves wardynd at the root, but its probes or ServiceMonitor still use basePath"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set basePath=/wardyn --set 'extraEnv[0].name=WARDYN_BASE_PATH' --set 'extraEnv[0].value=/via-extra' --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.bearerTokenSecret.name=wardyn-metrics --set metrics.serviceMonitor.bearerTokenSecret.key=token); \
	[ "$$(echo "$$out" | grep -c 'name: WARDYN_BASE_PATH')" = "1" ] || { echo "basePath plus an extraEnv WARDYN_BASE_PATH renders two entries of that name; an upgrade patches env by name and may update the wrong one"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'path: /via-extra/healthz')" = "2" ] && echo "$$out" | grep -q 'path: "/via-extra/healthz"' && echo "$$out" | grep -q 'path: "/via-extra/metrics"' || { echo "an extraEnv WARDYN_BASE_PATH renders last and is what wardynd serves under, but the probes or the ServiceMonitor still use basePath"; exit 1; }; \
	helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set 'extraEnv[0].name=WARDYN_BASE_PATH' --set 'extraEnv[0].valueFrom.configMapKeyRef.name=c' --set 'extraEnv[0].valueFrom.configMapKeyRef.key=k' 2>&1 | grep -q 'extraEnv sets WARDYN_BASE_PATH through valueFrom' || { echo "chart no longer refuses an extraEnv WARDYN_BASE_PATH from valueFrom: the probes cannot follow a value the chart cannot read"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set basePath=/wardyn --set 'extraEnv[0].name=WARDYN_BASE_PATH' --set-string 'extraEnv[0].value=' --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.bearerTokenSecret.name=wardyn-metrics --set metrics.serviceMonitor.bearerTokenSecret.key=token) || { echo "basePath with an empty extraEnv WARDYN_BASE_PATH no longer renders"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'name: WARDYN_BASE_PATH')" = "1" ] && echo "$$out" | grep -A1 'name: WARDYN_BASE_PATH' | grep -q 'value: ""' || { echo "an empty extraEnv WARDYN_BASE_PATH does not reach wardynd as the one, empty entry of that name"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'path: /healthz')" = "2" ] && echo "$$out" | grep -q 'path: "/healthz"' && echo "$$out" | grep -q 'path: "/metrics"' || { echo "an empty extraEnv WARDYN_BASE_PATH serves wardynd at the root, but its probes or ServiceMonitor still use basePath"; exit 1; }; \
	out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set basePath=/wardyn --set 'extraEnv[0].name=WARDYN_BASE_PATH' --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.bearerTokenSecret.name=wardyn-metrics --set metrics.serviceMonitor.bearerTokenSecret.key=token) || { echo "basePath with a name-only extraEnv WARDYN_BASE_PATH no longer renders"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'name: WARDYN_BASE_PATH')" = "1" ] || { echo "basePath plus a name-only extraEnv WARDYN_BASE_PATH renders two entries of that name"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'path: /healthz')" = "2" ] && echo "$$out" | grep -q 'path: "/healthz"' && echo "$$out" | grep -q 'path: "/metrics"' || { echo "a name-only extraEnv WARDYN_BASE_PATH gives wardynd an empty base path, but its probes or ServiceMonitor still use basePath"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.DEPLOY_SEGMENT=wardyn --set-string 'env.WARDYN_BASE_PATH=/$$(DEPLOY_SEGMENT)' 2>&1) && { echo "an env WARDYN_BASE_PATH that references another variable rendered: the kubelet expands it for wardynd but not in the probe paths"; exit 1; }; \
	echo "$$out" | grep -qF 'is not a literal sub-path' || { echo "an env WARDYN_BASE_PATH that references another variable was refused for another reason: $$out"; exit 1; }; \
	out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.DEPLOY_SEGMENT=wardyn --set 'extraEnv[0].name=WARDYN_BASE_PATH' --set-string 'extraEnv[0].value=/$$(DEPLOY_SEGMENT)' 2>&1) && { echo "an extraEnv WARDYN_BASE_PATH that references another variable rendered: the kubelet expands it for wardynd but not in the probe paths"; exit 1; }; \
	echo "$$out" | grep -qF 'is not a literal sub-path' || { echo "an extraEnv WARDYN_BASE_PATH that references another variable was refused for another reason: $$out"; exit 1; }; \
	out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set basePath=/wardyn/.. 2>&1) && { echo "basePath /wardyn/.. rendered: wardynd refuses a dot segment at boot"; exit 1; }; \
	echo "$$out" | grep -qF 'is not a literal sub-path' || { echo "basePath /wardyn/.. was refused for another reason: $$out"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true); \
	echo "$$out" | grep -A20 "startupProbe:" | grep -q 'failureThreshold: 102$$' || { echo "default startupProbe window is not 102 periods (90s connect + 5m WARDYN_MIGRATE_TIMEOUT + 120s slack, 5s each)"; exit 1; }; \
	out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_MIGRATE_TIMEOUT=30m); \
	echo "$$out" | grep -A20 "startupProbe:" | grep -q 'failureThreshold: 402$$' || { echo "startupProbe window does not follow WARDYN_MIGRATE_TIMEOUT — a raised migrate budget would be killed mid-migration"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_MIGRATE_TIMEOUT=10m --set 'extraEnv[0].name=WARDYN_MIGRATE_TIMEOUT' --set 'extraEnv[0].value=30m'); \
	echo "$$out" | grep -A20 "startupProbe:" | grep -q 'failureThreshold: 402$$' || { echo "startupProbe window does not follow an extraEnv WARDYN_MIGRATE_TIMEOUT, which renders after env and wins"; exit 1; }; \
	helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set 'extraEnv[0].name=WARDYN_MIGRATE_TIMEOUT' --set 'extraEnv[0].valueFrom.configMapKeyRef.name=c' --set 'extraEnv[0].valueFrom.configMapKeyRef.key=k' 2>&1 | grep -q 'extraEnv sets WARDYN_MIGRATE_TIMEOUT through valueFrom' || { echo "chart no longer refuses an extraEnv WARDYN_MIGRATE_TIMEOUT from valueFrom: the startup window would follow the 5m default"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_MIGRATE_TIMEOUT=30m --set 'extraEnv[0].name=WARDYN_MIGRATE_TIMEOUT' --set-string 'extraEnv[0].value=') || { echo "an empty extraEnv WARDYN_MIGRATE_TIMEOUT over env no longer renders"; exit 1; }; \
	echo "$$out" | grep -A20 "startupProbe:" | grep -q 'failureThreshold: 102$$' || { echo "an empty extraEnv WARDYN_MIGRATE_TIMEOUT renders last, so wardynd uses its 5m default, but the startup window still follows env"; exit 1; }; \
	out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_MIGRATE_TIMEOUT=30m --set 'extraEnv[0].name=WARDYN_MIGRATE_TIMEOUT') || { echo "a name-only extraEnv WARDYN_MIGRATE_TIMEOUT over env no longer renders"; exit 1; }; \
	echo "$$out" | grep -A20 "startupProbe:" | grep -q 'failureThreshold: 102$$' || { echo "a name-only extraEnv WARDYN_MIGRATE_TIMEOUT renders last, so wardynd uses its 5m default, but the startup window still follows env"; exit 1; }
	@# NetworkPolicy ports: a TCP entry whose port renders empty is every TCP port, so the chart refuses it.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set networkPolicy.postgres.port= 2>&1) && { echo "an empty networkPolicy.postgres.port rendered: its egress rule allows every TCP port at any address"; exit 1; }; \
	echo "$$out" | grep -qF 'networkPolicy.postgres.port must be a port number' || { echo "an empty networkPolicy.postgres.port was refused for another reason: $$out"; exit 1; }; \
	out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.allowRunsInReleaseNamespace=true --set 'k8s.apiServer.ports={}' 2>&1) && { echo "an empty k8s.apiServer.ports entry rendered: its egress rule allows every TCP port"; exit 1; }; \
	echo "$$out" | grep -qF 'k8s.apiServer.ports must hold port numbers only' || { echo "an empty k8s.apiServer.ports entry was refused for another reason: $$out"; exit 1; }
	@# goMemLimit: the default render gives wardynd GOMEMLIMIT below its memory limit, and an empty value renders none.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true); \
	echo "$$out" | grep -A1 'name: GOMEMLIMIT' | grep -q 'value: "400MiB"' || { echo "default render does not set GOMEMLIMIT=400MiB for wardynd"; exit 1; }; \
	out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set goMemLimit=) || { echo "the render with an empty goMemLimit no longer renders — the absence check below would pass on nothing"; exit 1; }; \
	echo "$$out" | grep -q 'GOMEMLIMIT' && { echo "empty goMemLimit still rendered GOMEMLIMIT"; exit 1; } || true
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true) || { echo "the default render no longer renders — the absence check below would pass on nothing"; exit 1; }; \
	echo "$$out" | grep -q 'WARDYN_TRUSTED_PROXIES' && { echo "the DEFAULT render sets WARDYN_TRUSTED_PROXIES — trusting X-Forwarded-For must be opt-in"; exit 1; } || true; \
	out=$$(helm template wardyn ./deploy/helm/wardyn -f deploy/helm/wardyn/ci/all-on-values.yaml); \
	echo "$$out" | grep -A1 'name: WARDYN_TRUSTED_PROXIES' | grep -q 'value: "10.42.0.0/16,fd00:42::/64"' || { echo "all-on: trustedProxies did not render WARDYN_TRUSTED_PROXIES"; exit 1; }; \
	out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set trustedProxies=10.0.0.0/8 --set 'extraEnv[0].name=WARDYN_TRUSTED_PROXIES' --set 'extraEnv[0].value=192.168.0.0/16'); \
	[ "$$(echo "$$out" | grep -c 'name: WARDYN_TRUSTED_PROXIES')" = "1" ] || { echo "an extraEnv WARDYN_TRUSTED_PROXIES rendered beside the trustedProxies value"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set goMemLimit=419430400 2>&1 | grep -q "goMemLimit must be a quoted string with a unit" || { echo "a bare-number goMemLimit did not refuse to render"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set 'extraEnv[0].name=GOMEMLIMIT' --set 'extraEnv[0].value=300MiB'); \
	[ "$$(echo "$$out" | grep -c 'name: GOMEMLIMIT')" = "1" ] || { echo "an extraEnv GOMEMLIMIT rendered beside the goMemLimit default"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn -f deploy/helm/wardyn/ci/all-on-values.yaml); \
	echo "$$out" | grep -q "kind: PersistentVolumeClaim" || { echo "persistence.enabled rendered no PVC"; exit 1; }; \
	echo "$$out" | grep -q "terminationGracePeriodSeconds: 90" || { echo "terminationGracePeriodSeconds is not carried into the pod spec"; exit 1; }; \
	echo "$$out" | grep -q 'value: "/data/recordings"' || { echo "WARDYN_RECORDING_DIR does not follow the persistent mount"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_AGE_KEY" || { echo "inline secrets.ageKey is not injected — every stored secret dies on restart"; exit 1; }; \
	echo "$$out" | grep -q "name: wardyn-oidc" || { echo "extraEnv did not render (secret-bearing env has no secretKeyRef path)"; exit 1; }; \
	echo "$$out" | grep -q "secretProviderClass: wardyn-boot" || { echo "extraVolumes did not render (a CSI-mounted WARDYN_*_FILE has no volume)"; exit 1; }; \
	echo "$$out" | grep -q "mountPath: /mnt/secrets-store" || { echo "extraVolumeMounts did not render (a CSI-mounted WARDYN_*_FILE path would name nothing)"; exit 1; }; \
	echo "$$out" | grep -q "secretName: wardyn-daemon-proxy" || { echo "all-on's daemonProxySecret.existingSecret did not render a Secret-sourced volume"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_DAEMON_PROXY_SECRET" | grep -q 'value: "/etc/wardyn/daemon-proxy-secret/proxy-url"' || { echo "all-on's daemonProxySecret.existingSecret did not wire WARDYN_DAEMON_PROXY_SECRET"; exit 1; }; \
	echo "$$out" | grep -A4 "name: WARDYN_SCIM_TOKEN$$" | grep -q "wardyn-scim" || { echo "scim.enabled did not render WARDYN_SCIM_TOKEN from scim.tokenSecretRef"; exit 1; }; \
	echo "$$out" | grep -A6 "name: WARDYN_SCIM_TOKEN_NEXT" | grep -q "optional: true" || { echo "scim.enabled did not render the optional WARDYN_SCIM_TOKEN_NEXT"; exit 1; }; \
	echo "$$out" | grep -q "name: regcred" || { echo "image.pullSecrets did not render"; exit 1; }; \
	echo "$$out" | grep -q "storageClassName: fast" || { echo "persistence.storageClass did not render"; exit 1; }; \
	echo "$$out" | grep -q "kubernetes.io/metadata.name: ingress-nginx" || { echo "networkPolicy.ingress.from did not render"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'automountServiceAccountToken: true')" = "1" ] || { echo "pod spec does not honor the values-level automount override on the bring-your-own-SA path (true here: k8s.enabled requires it — see the fourth refusal)"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_RUNNER" | grep -q 'value: "k8s"' || { echo "k8s.enabled did not render WARDYN_RUNNER=k8s — the registry defaults to docker and would try to dial a nonexistent daemon"; exit 1; }; \
	echo "$$out" | grep -q "kubernetes.io/metadata.name: wardyn-runs" || { echo "k8s.runsNamespace (different from the release namespace) did not render its NetworkPolicy ingress peer"; exit 1; }; \
	echo "$$out" | grep -q "CC2=gvisor;CC3=kata-qemu" || { echo "k8s.runtimeClasses did not join into WARDYN_CONFINEMENT_MAP"; exit 1; }; \
	echo "$$out" | grep -q "port: 6443" || { echo "k8s.apiServer.ports did not render the control-plane NetworkPolicy's apiserver egress rule"; exit 1; }; \
	echo "$$out" | grep -q '^kind: Role$$' || { echo "k8s.enabled rendered no RBAC Role"; exit 1; }; \
	echo "$$out" | grep -q '^kind: ClusterRole$$' || { echo "k8s.enabled rendered no RBAC ClusterRole (runtimeclasses is cluster-scoped)"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'resources: \["persistentvolumeclaims"\]')" = "1" ] || { echo "the render grants persistentvolumeclaims in more than one rule (or none) — a SECOND rule adding delete/deletecollection/list is invisible to a grep that only proves the FIRST rule still says [get, create]"; exit 1; }; \
	echo "$$out" | awk '/^---/{r=0} /^kind: Role$$/{r=1} r' | grep -q 'resources: \["persistentvolumeclaims"\]' || { echo "the persistentvolumeclaims rule is NOT in the namespaced Role — moving it to the cluster-scoped ClusterRole keeps every verb assertion green while granting those verbs in EVERY namespace"; exit 1; }; \
	echo "$$out" | awk '/^---/{r=0} /^kind: Role$$/{r=1} r' | grep -A1 'persistentvolumeclaims' | grep -q 'verbs: \["get", "create"\]$$' || { echo "drives.enabled with drives.reclaim.enabled OFF did not render EXACTLY persistentvolumeclaims verbs [get, create] — a missing rule fails every k8s_pvc drive on a 403, and an extra verb (delete above all) would hand a DEFAULT install the one verb that destroys a member's stored bytes. This is the assertion that protects the default: a render test that only proves the Role exists passes whether or not delete is in the list"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_SSH_LISTEN" || { echo "ssh.enabled rendered no WARDYN_SSH_LISTEN"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_SSH_ADVERTISE" || { echo "ssh.enabled rendered no WARDYN_SSH_ADVERTISE"; exit 1; }; \
	echo "$$out" | grep -q "targetPort: ssh" || { echo "ssh.enabled rendered no ssh Service port"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_SSH_PROXY_COMMAND" | grep -qF 'value: "openssl s_client -quiet -verify_return_error -verify_hostname %h -connect %h:443 -servername %h"' || { echo "ssh.proxyCommand did not render verbatim as WARDYN_SSH_PROXY_COMMAND (it must never go through tpl)"; exit 1; }; \
	echo "$$out" | grep -q '^kind: Gateway$$' || { echo "extraObjects did not render its Gateway (an entry that is not a ConfigMap)"; exit 1; }; \
	echo "$$out" | grep -q '^kind: VirtualService$$' || { echo "extraObjects did not render its VirtualService"; exit 1; }; \
	echo "$$out" | grep -q "host: 'wardyn.default.svc.cluster.local'" || { echo "extraObjects did not go through tpl (the release's Service name is unexpanded)"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_UI_SANDBOX_LISTEN" || { echo "uiSandbox.enabled rendered no WARDYN_UI_SANDBOX_LISTEN — the chart would publish a port with no gateway behind it"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE" || { echo "uiSandbox.originTemplate did not render — every run would share one browser origin (threatmodel/THREAT-MODEL.md §5 #18)"; exit 1; }; \
	echo "$$out" | grep -q "targetPort: ui" || { echo "uiSandbox.enabled rendered no ui Service port"; exit 1; }; \
	echo "$$out" | grep -q 'host: "\*.ui.example.com"' || { echo "uiSandbox.ingress in the all-on values rendered no wildcard host"; exit 1; }; \
	echo "$$out" | grep -q "kind: ConfigMap" || { echo "defaultPolicy did not render a ConfigMap"; exit 1; }; \
	echo "$$out" | grep -q 'value: "/etc/wardyn/default-policy/policy.json"' || { echo "defaultPolicy did not wire WARDYN_DEFAULT_POLICY at the ConfigMap mount path"; exit 1; }; \
	echo "$$out" | grep -q "checksum/default-policy:" || { echo "defaultPolicy did not stamp the checksum pod annotation — an edit to the ConfigMap alone would not roll the pod"; exit 1; }; \
	echo "$$out" | grep -q "kind: Ingress" || { echo "ingress.enabled did not render an Ingress"; exit 1; }; \
	echo "$$out" | grep -A5 "backend:" | grep -q "name: wardyn" || { echo "Ingress backend does not target the wardyn Service"; exit 1; }; \
	echo "$$out" | grep -A7 "backend:" | grep -q "name: http" || { echo "Ingress backend does not target the http-named Service port"; exit 1; }; \
	echo "$$out" | grep -q "name: wardyn-trusted-ca" || { echo "trustedCA rendered no ConfigMap — with the switch at its default NEITHER render touched this five-object surface, so breaking any part of it passed the whole gate"; exit 1; }; \
	echo "$$out" | grep -q "checksum/trusted-ca:" || { echo "trustedCA did not stamp the checksum pod annotation — an edit to the CA bundle alone would not roll the pod"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_TRUSTED_CA_FILE" | grep -q 'value: "/etc/wardyn/trusted-ca/ca.pem"' || { echo "trustedCA did not wire WARDYN_TRUSTED_CA_FILE at the mounted path — wardynd would boot trusting only the public roots while the operator believes the corporate CA is installed"; exit 1; }; \
	echo "$$out" | grep -q "mountPath: /etc/wardyn/trusted-ca" || { echo "trustedCA rendered no volumeMount — WARDYN_TRUSTED_CA_FILE would name a path nothing mounts"; exit 1; }; \
	echo "$$out" | grep -A2 '^        - name: trusted-ca$$' | grep -q "name: wardyn-trusted-ca" || { echo "the trusted-ca volume does not source the ConfigMap the chart rendered"; exit 1; }; \
	echo "$$out" | grep "seed.json:" | grep -q "corp-proxy" || { echo "siteConfigSeed rendered no seed.json ConfigMap carrying its settings"; exit 1; }; \
	echo "$$out" | grep -q "checksum/site-config-seed:" || { echo "siteConfigSeed did not stamp the checksum pod annotation — an edit to the seed alone would not roll the pod"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_SITE_CONFIG_SEED_FILE" | grep -q 'value: "/etc/wardyn/site-config-seed/seed.json"' || { echo "siteConfigSeed did not wire WARDYN_SITE_CONFIG_SEED_FILE at the mounted path"; exit 1; }; \
	echo "$$out" | grep -q "mountPath: /etc/wardyn/site-config-seed" || { echo "siteConfigSeed rendered no volumeMount — WARDYN_SITE_CONFIG_SEED_FILE would name a path nothing mounts"; exit 1; }; \
	echo "$$out" | grep -A2 '^        - name: site-config-seed$$' | grep -q "name: wardyn-site-config-seed" || { echo "the site-config-seed volume does not source the ConfigMap the chart rendered"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_VAULT_TOKEN_FILE" | grep -q '/vault/secrets/token' || { echo "secretStore.vault.auth=token-file did not render WARDYN_VAULT_TOKEN_FILE"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_VAULT_KV_PREFIX" | grep -q 'wardyn-ci' || { echo "secretStore.vault.kvPrefix did not render"; exit 1; }; \
	echo "$$out" | grep -q "wardyn-vault-token" && { echo "token-file auth still projected the Kubernetes Vault token"; exit 1; } || true
	@# `helm upgrade --reuse-values` hands the templates the PREVIOUS release's values map in place of values.yaml,
	@# so a block added since (runner, scim, ...) is absent. ci/reuse-values/v0.8.5.yaml is v0.8.5's values.yaml; render
	@# the chart with it AS values.yaml (-f would merge over the new defaults and prove nothing), plain and on k8s.
	@d=$$(mktemp -d); trap 'rm -rf "$$d"' EXIT; cp -r deploy/helm/wardyn "$$d/wardyn" && cp deploy/helm/wardyn/ci/reuse-values/v0.8.5.yaml "$$d/wardyn/values.yaml"; \
	helm template wardyn "$$d/wardyn" --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true >/dev/null || { echo "chart does not render against v0.8.5's values (a --reuse-values upgrade): guard the new block with default dict"; exit 1; }; \
	helm template wardyn "$$d/wardyn" --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true | grep -q "terminationGracePeriodSeconds: 85$$" || { echo "a --reuse-values upgrade carried v0.8.5's terminationGracePeriodSeconds of 70 into the pod: wardynd needs up to about 80s to stop"; exit 1; }; \
	helm template wardyn "$$d/wardyn" --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true | grep -A14 "readinessProbe:" | grep -q 'path: "/readyz"' || { echo "a --reuse-values upgrade from a release whose values set readinessProbe.path=/readyz no longer keeps it"; exit 1; }; \
	out=$$(helm template wardyn "$$d/wardyn" --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=x --set serviceAccount.automount=true --set k8s.runsNamespace=wardyn-runs) || { echo "k8s chart does not render against v0.8.5's values (a --reuse-values upgrade)"; exit 1; }; \
	echo "$$out" | grep -q "WARDYN_SANDBOX_DEFAULT_CPU_MILLIS\|WARDYN_PROXY_CPU_MILLIS" && { echo "absent runner.sandbox rendered sizing env — wardynd must keep its compiled-in default"; exit 1; } || true; \
	out=$$(helm template wardyn "$$d/wardyn" --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set secretStore=null --set kek.provider=awskms --set kek.awskms.key=arn:aws:kms:us-east-1:111122223333:key/x --set kek.required=true) || { echo "kek.provider=awskms does not render without a secretStore block"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_KEK$$" | grep -q 'value: "awskms"' && echo "$$out" | grep -q "name: WARDYN_KEK_REQUIRED$$" || { echo "a values map with no secretStore block dropped the kek env (WARDYN_KEK / WARDYN_KEK_REQUIRED)"; exit 1; }
	@# scim.purgeAfter absent (--reuse-values from a release that predates the key) renders the values.yaml 720h, not "<nil>"; an explicit 0 still disables the purge.
	@S='helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set scim.enabled=true --set scim.tokenSecretRef=wardyn-scim'; \
	$$S --set scim.purgeAfter=null | grep -A1 'name: WARDYN_SCIM_PURGE_AFTER$$' | grep -q 'value: "720h"' || { echo 'scim.purgeAfter absent did not render the 720h default (a --reuse-values upgrade from a release without the key would hand wardynd "<nil>")'; exit 1; }; \
	$$S --set scim.purgeAfter=0 | grep -A1 'name: WARDYN_SCIM_PURGE_AFTER$$' | grep -q 'value: "0"' || { echo 'scim.purgeAfter=0 no longer renders "0" (the documented switch that disables the automatic purge)'; exit 1; }
	@# metrics.serviceMonitor (o-o1): off by default (a default render holds no ServiceMonitor), and on
	@# it renders exactly one, scraping the named http port at the base-pathed /metrics with the
	@# operator's Secret as the bearer credential (the chart never creates that Secret).
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true); \
	[ "$$(echo "$$out" | grep -c 'kind: ServiceMonitor')" = "0" ] || { echo "default render (metrics.serviceMonitor.enabled=false) rendered a ServiceMonitor"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set basePath=/wardyn --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.bearerTokenSecret.name=wardyn-scrape --set metrics.serviceMonitor.bearerTokenSecret.key=token); \
	[ "$$(echo "$$out" | grep -c '^kind: ServiceMonitor$$')" = "1" ] || { echo "metrics.serviceMonitor.enabled did not render exactly one ServiceMonitor"; exit 1; }; \
	echo "$$out" | grep -q '^    - port: http$$' || { echo "ServiceMonitor does not target the named http port"; exit 1; }; \
	echo "$$out" | grep -q 'path: "/wardyn/metrics"' || { echo "ServiceMonitor path is not /metrics under basePath"; exit 1; }; \
	echo "$$out" | grep -A6 '^      authorization:$$' | grep -q 'name: "wardyn-scrape"' || { echo "ServiceMonitor does not carry the bearer Secret reference"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_TLS_CERT=/tls/tls.crt --set env.WARDYN_TLS_KEY=/tls/tls.key --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.bearerTokenSecret.name=wardyn-scrape --set metrics.serviceMonitor.bearerTokenSecret.key=token --set metrics.serviceMonitor.tlsConfig.serverName=wardyn.example); \
	echo "$$out" | grep -A2 '^      scheme: https$$' | grep -q 'serverName: wardyn.example' || { echo "ServiceMonitor does not scrape wardynd's own TLS over HTTPS with the given tlsConfig"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set metrics.serviceMonitor.enabled=true 2>&1 | grep -q "metrics.serviceMonitor.bearerTokenSecret.name is required when metrics.serviceMonitor.enabled" || { echo "ServiceMonitor rendered with no bearer Secret named, or was refused for another reason — Prometheus would scrape unauthenticated"; exit 1; }
	@# metrics.listener (#1886): the dedicated listener answers GET /metrics with NO credential, so it is
	@# off by default, its container port is pod-only (never a Service port), its NetworkPolicy rule admits
	@# same-namespace non-run pods unless metrics.listener.from replaces that (never a cluster-wide peer), and
	@# the chart's scrape annotations never override an operator's own podAnnotations key.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true) || { echo "the default render no longer renders — the absence check below would pass on nothing"; exit 1; }; \
	echo "$$out" | grep -q "WARDYN_METRICS_LISTEN\|name: metrics$$\|port: metrics$$\|prometheus.io/port" && { echo "default render (metrics.listener.enabled=false) rendered part of the unauthenticated metrics listener"; exit 1; } || true
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set metrics.listener.enabled=true --set-string 'podAnnotations.prometheus\.io/port=1234'); \
	echo "$$out" | grep -A1 "name: WARDYN_METRICS_LISTEN" | grep -q 'value: ":9464"' || { echo "metrics.listener.enabled did not render WARDYN_METRICS_LISTEN on the default port 9464"; exit 1; }; \
	echo "$$out" | grep -A1 '^            - name: metrics$$' | grep -q "containerPort: 9464" || { echo "metrics.listener.enabled rendered no metrics container port"; exit 1; }; \
	echo "$$out" | grep -q "targetPort: metrics" && { echo "the unauthenticated metrics port is on the Service — it must stay pod-only"; exit 1; }; \
	echo "$$out" | grep -q 'prometheus.io/scrape: "true"' || { echo "metrics.listener.enabled did not render the prometheus.io/scrape annotation"; exit 1; }; \
	echo "$$out" | grep -q 'prometheus.io/path: /metrics$$' || { echo "metrics.listener.enabled did not render the prometheus.io/path annotation"; exit 1; }; \
	echo "$$out" | grep -q 'prometheus.io/port: "1234"' || { echo "the operator's own prometheus.io/port pod annotation did not win over the chart's"; exit 1; }; \
	echo "$$out" | grep -q 'prometheus.io/port: "9464"' && { echo "the chart's prometheus.io/port overrode the operator's own"; exit 1; }; \
	echo "$$out" | grep -B4 'port: metrics$$' | grep -q "key: wardyn.managed" || { echo "the metrics listener's NetworkPolicy rule does not default to same-namespace non-run pods"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'namespaceSelector: {}')" = "1" ] || { echo "metrics.listener added a namespaceSelector: {} peer (only the DNS egress rule may be cluster-wide)"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn -f deploy/helm/wardyn/ci/all-on-values.yaml); \
	echo "$$out" | grep -A1 '^            - name: metrics$$' | grep -q "containerPort: 9464" || { echo "all-on: metrics.listener rendered no metrics container port"; exit 1; }; \
	echo "$$out" | grep -q "targetPort: metrics" && { echo "all-on: the unauthenticated metrics port is on the Service"; exit 1; }; \
	echo "$$out" | grep -q 'prometheus.io/port: "9464"' || { echo "all-on: metrics.listener did not render prometheus.io/port beside the operator's prometheus.io/scrape"; exit 1; }; \
	echo "$$out" | grep -B6 'port: metrics$$' | grep -q "app.kubernetes.io/name: prometheus" || { echo "all-on: metrics.listener.from did not render on the metrics rule"; exit 1; }; \
	echo "$$out" | grep -B6 'port: metrics$$' | grep -q "wardyn.managed" && { echo "all-on: metrics.listener.from did not REPLACE the default peer"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set metrics.listener.enabled=true --set metrics.listener.port=8080 2>&1 | grep -q "metrics.listener.port 8080 collides with another wardynd port" || { echo "metrics.listener.port equal to service.port rendered, or was refused for another reason — wardynd would refuse to boot"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set metrics.listener.enabled=true --set-json 'metrics.listener.from=[{"namespaceSelector":{}}]' 2>&1 | grep -q "metrics.listener.from has a peer with an empty namespaceSelector" || { echo "metrics.listener.from with a bare namespaceSelector: {} rendered, or was refused for another reason — every namespace would reach the unauthenticated listener"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set metrics.listener.enabled=true --set-json 'metrics.listener.from=[{"namespaceSelector":{"matchLabels":{}}}]' 2>&1 | grep -q "metrics.listener.from has a peer with an empty namespaceSelector" || { echo "metrics.listener.from with namespaceSelector: {matchLabels: {}} rendered — a selector with no matchLabels and no matchExpressions is every namespace, however it is spelled"; exit 1; }
	@# Both selectors are judged by what Kubernetes reads, not by how they are spelled: an empty selector
	@# ({}, null, {matchLabels: {}}, {matchExpressions: []}) selects everything, so every namespace AND every
	@# pod is refused, by the refusal sentence. A named namespace, every namespace narrowed to labelled pods,
	@# and an ipBlock still render.
	@for peer in \
	  '{"namespaceSelector":{"matchLabels":{}},"podSelector":{"matchLabels":{}}}' \
	  '{"namespaceSelector":{},"podSelector":{"matchLabels":{}}}' \
	  '{"namespaceSelector":{"matchLabels":{}},"podSelector":{"matchExpressions":[]}}' \
	  '{"namespaceSelector":{"matchExpressions":[]},"podSelector":{}}' \
	  '{"namespaceSelector":{"matchExpressions":[]},"podSelector":{"matchExpressions":[]}}' \
	  '{"namespaceSelector":{"matchLabels":null,"matchExpressions":null},"podSelector":{"matchLabels":null,"matchExpressions":null}}' \
	  '{"namespaceSelector":{},"podSelector":null}' \
	  '{"namespaceSelector":null,"podSelector":null}'; do \
	  out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set metrics.listener.enabled=true --set-json "metrics.listener.from=[$$peer]" 2>&1); \
	  echo "$$out" | grep -q "metrics.listener.from has a peer with an empty namespaceSelector" || { echo "metrics.listener.from peer $$peer was not refused — it admits every pod in every namespace to the unauthenticated listener"; exit 1; }; \
	done
	@for pair in \
	  '{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"monitoring"}}}=kubernetes.io/metadata.name: monitoring' \
	  '{"namespaceSelector":{},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"prometheus"}}}=app.kubernetes.io/name: prometheus' \
	  '{"ipBlock":{"cidr":"10.0.0.0/8"}}=cidr: 10.0.0.0/8'; do \
	  peer=$${pair%%=*}; want=$${pair#*=}; \
	  out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set metrics.listener.enabled=true --set-json "metrics.listener.from=[$$peer]") || { echo "metrics.listener.from peer $$peer no longer renders — the every-namespace-and-every-pod refusal is too wide"; exit 1; }; \
	  echo "$$out" | grep -B6 'port: metrics$$' | grep -q "$$want" || { echo "metrics.listener.from peer $$peer rendered without '$$want' on the metrics rule"; exit 1; }; \
	done
	@d=$$(mktemp -d); trap 'rm -rf "$$d"' EXIT; cp -r deploy/helm/wardyn "$$d/wardyn" && cp deploy/helm/wardyn/ci/reuse-values/v0.8.5.yaml "$$d/wardyn/values.yaml"; \
	out=$$(helm template wardyn "$$d/wardyn" --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set metrics.listener.enabled=true) || { echo "metrics.listener does not render against v0.8.5's values (a --reuse-values upgrade): read it through default dict"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_METRICS_LISTEN" | grep -q 'value: ":9464"' || { echo "metrics.listener against v0.8.5's values did not fall back to port 9464"; exit 1; }
	@# WARDYN_DAEMON_PROXY_SECRET from an operator Secret (#719): daemonProxySecret.existingSecret
	@# mounts it read-only and wires WARDYN_DAEMON_PROXY_SECRET at the mounted path; a default
	@# render (no daemonProxySecret set) touches none of it, and an env.WARDYN_DAEMON_PROXY_SECRET
	@# override wins over the mount.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true); \
	[ "$$(echo "$$out" | grep -c 'daemon-proxy-secret\|WARDYN_DAEMON_PROXY_SECRET')" = "0" ] || { echo "default render (no daemonProxySecret set) rendered part of the daemon-proxy-secret surface"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set daemonProxySecret.existingSecret=wardyn-daemon-proxy); \
	echo "$$out" | grep -A1 "name: WARDYN_DAEMON_PROXY_SECRET" | grep -q 'value: "/etc/wardyn/daemon-proxy-secret/proxy-url"' || { echo "daemonProxySecret.existingSecret did not wire WARDYN_DAEMON_PROXY_SECRET at the mounted path"; exit 1; }; \
	echo "$$out" | grep -q "mountPath: /etc/wardyn/daemon-proxy-secret" || { echo "daemonProxySecret.existingSecret rendered no volumeMount"; exit 1; }; \
	echo "$$out" | grep -A3 '^        - name: daemon-proxy-secret$$' | grep -q "secretName: wardyn-daemon-proxy" || { echo "the daemon-proxy-secret volume does not source the named Secret"; exit 1; }; \
	echo "$$out" | grep -A3 '^        - name: daemon-proxy-secret$$' | grep -q "defaultMode: 288" || { echo "daemonProxySecret defaultMode did not render 0440 (288 decimal)"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set daemonProxySecret.existingSecret=wardyn-daemon-proxy --set daemonProxySecret.defaultMode=0400); \
	echo "$$out" | grep -A3 '^        - name: daemon-proxy-secret$$' | grep -q "defaultMode: 0400" || { echo "daemonProxySecret.defaultMode=0400 did not render"; exit 1; }
	@# A NON-default existingSecretKey/mountPath (PR #1245 review F6): the
	@# assertions above only ever render the defaults, so a template that
	@# hard-codes "proxy-url" for the ENV path while the volume item correctly
	@# uses $$dps.existingSecretKey (or vice versa) passes every check above —
	@# WARDYN_DAEMON_PROXY_SECRET would then name a file the projected volume
	@# never writes, a boot refusal (missing file) no gate here catches.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set daemonProxySecret.existingSecret=wardyn-daemon-proxy --set daemonProxySecret.existingSecretKey=url --set daemonProxySecret.mountPath=/mnt/dps); \
	echo "$$out" | grep -A1 "name: WARDYN_DAEMON_PROXY_SECRET" | grep -q 'value: "/mnt/dps/url"' || { echo "daemonProxySecret.existingSecretKey/mountPath did not reach the WARDYN_DAEMON_PROXY_SECRET env value"; exit 1; }; \
	echo "$$out" | grep -q "mountPath: /mnt/dps" || { echo "daemonProxySecret.mountPath did not reach the volumeMount"; exit 1; }; \
	echo "$$out" | grep -A6 '^        - name: daemon-proxy-secret$$' | grep -A1 "key: url" | grep -q "path: url" || { echo "daemonProxySecret.existingSecretKey did not reach the projected volume's item key/path — the env value above would name a file this volume never writes"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set daemonProxySecret.existingSecret=wardyn-daemon-proxy --set env.WARDYN_DAEMON_PROXY_SECRET=/mnt/csi/proxy-url); \
	echo "$$out" | grep -A1 "name: WARDYN_DAEMON_PROXY_SECRET" | grep -q 'value: "/mnt/csi/proxy-url"' || { echo "env.WARDYN_DAEMON_PROXY_SECRET did not override the Secret-backed mount path"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_SANDBOX_DEFAULT_CPU_MILLIS=2000); \
	[ "$$(echo "$$out" | grep -c 'name: WARDYN_SANDBOX_DEFAULT_CPU_MILLIS')" = "1" ] || { echo "env.WARDYN_SANDBOX_DEFAULT_CPU_MILLIS must replace the chart's named entry, not duplicate it"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_SANDBOX_DEFAULT_CPU_MILLIS" | grep -q 'value: "2000"' || { echo "env.WARDYN_SANDBOX_DEFAULT_CPU_MILLIS did not override runner.sandbox.defaultResources.cpuMillis"; exit 1; }
	@# T-60/#720's third DSN mode (secret.yaml doc comment "your own file"): a
	@# Vault-Agent/CSI shape entirely OUTSIDE the chart's own Secrets — postgres.dsn
	@# left external-empty, WARDYN_PG_DSN_FILE + WARDYN_AGE_KEY_FILE named in env,
	@# and extraVolumes/extraVolumeMounts the only thing that actually mounts them.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth \
		--set postgres.dsn.secretRef.name="" \
		--set env.WARDYN_PG_DSN_FILE=/mnt/secrets-store/pg-dsn \
		--set env.WARDYN_AGE_KEY_FILE=/mnt/secrets-store/age-key \
		--set extraVolumes[0].name=boot-secrets-csi \
		--set extraVolumes[0].csi.driver=secrets-store.csi.k8s.io \
		--set extraVolumes[0].csi.readOnly=true \
		--set extraVolumes[0].csi.volumeAttributes.secretProviderClass=wardyn-boot \
		--set extraVolumeMounts[0].name=boot-secrets-csi \
		--set extraVolumeMounts[0].mountPath=/mnt/secrets-store \
		--set extraVolumeMounts[0].readOnly=true) || { echo "the Vault-Agent/CSI DSN+age-key shape no longer renders"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_PG_DSN_FILE" | grep -q 'value: "/mnt/secrets-store/pg-dsn"' || { echo "env.WARDYN_PG_DSN_FILE did not render"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AGE_KEY_FILE" | grep -q 'value: "/mnt/secrets-store/age-key"' || { echo "env.WARDYN_AGE_KEY_FILE did not render"; exit 1; }; \
	echo "$$out" | grep -qE '^            - name: WARDYN_PG_DSN$$' && { echo "postgres.dsn.secretRef.name=\"\" still rendered a WARDYN_PG_DSN secretKeyRef — the file mode above would be racing a value the daemon reads first"; exit 1; } || true; \
	echo "$$out" | grep -qE '^            - name: WARDYN_AGE_KEY$$' && { echo "no age source was named (chart-created or secretRef) yet WARDYN_AGE_KEY still rendered"; exit 1; } || true; \
	echo "$$out" | grep -q "secretProviderClass: wardyn-boot" || { echo "extraVolumes did not render the CSI volume"; exit 1; }; \
	echo "$$out" | grep -q "mountPath: /mnt/secrets-store" || { echo "extraVolumeMounts did not render"; exit 1; }
	@# The control-plane -> proxy hop (#561): proxies dial https on the internal
	@# TLS listener, pinned to wardynd's own internal CA. There is deliberately no
	@# CA Secret to assert: the CA lives in wardynd's secret store (Postgres,
	@# age-encrypted), minted on first boot, so the render carries only the port.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true); \
	echo "$$out" | grep -q -- "- -internal-listen=:8443" || { echo "chart no longer passes -internal-listen — the proxy-facing TLS listener would bind a port the Service does not name"; exit 1; }; \
	echo "$$out" | grep -B1 -A2 "name: internal$$" | grep -q "targetPort: internal" || { echo "chart rendered no internal Service port — run proxies cannot reach the TLS listener"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn -f deploy/helm/wardyn/ci/all-on-values.yaml); \
	echo "$$out" | grep -A1 "name: WARDYN_CONTROL_PLANE_URL" | grep -q 'value: "https://wardyn.default.svc.cluster.local:8443"' || { echo "k8s.enabled did not render WARDYN_CONTROL_PLANE_URL as https on the internal port — wardynd refuses to boot on a non-loopback http URL, and the proxy would resolve credentials in cleartext"; exit 1; }; \
	echo "$$out" | grep -q "http://wardyn.default.svc" && { echo "an http:// control-plane URL is still rendered"; exit 1; }; \
	echo "$$(helm template wardyn ./deploy/helm/wardyn -f deploy/helm/wardyn/ci/all-on-values.yaml --set k8s.clusterDomain=cluster.example)" | grep -A1 "name: WARDYN_CONTROL_PLANE_URL" | grep -q 'value: "https://wardyn.default.svc.cluster.example:8443"' || { echo "k8s.clusterDomain no longer reaches WARDYN_CONTROL_PLANE_URL — proxies on a cluster whose DNS domain is not cluster.local dial a name that never resolves"; exit 1; }; \
	rules=$$(echo "$$out" | awk '/^kind: NetworkPolicy/{n=1} n && /^  egress:/{n=0} n && /^    - from:/{i++} n && i {print i": "$$0}'); \
	ir=$$(echo "$$rules" | awk -F': ' '/port: internal$$/{print $$1}' | sort -u); \
	[ "$$(echo "$$ir" | wc -w)" = "1" ] || { echo "the internal TLS port must be granted by exactly ONE NetworkPolicy ingress rule (got rules: $$ir)"; exit 1; }; \
	echo "$$rules" | grep "^$$ir: " | grep -qE "ingress-nginx|monitoring" && { echo "the internal TLS port rides networkPolicy.ingress.from — the console's ingress controller and scrapers can reach the port proxies resolve credentials on"; exit 1; }; \
	echo "$$rules" | grep "^$$ir: " | grep -q "podSelector: {}" || { echo "the internal TLS port rule lost its same-namespace peer — run proxies in this namespace lose their control plane"; exit 1; }; \
	echo "$$rules" | grep "^$$ir: " | grep -q "kubernetes.io/metadata.name: wardyn-runs" || { echo "the internal TLS port rule lost the runs-namespace peer — every proxy in k8s.runsNamespace loses its control plane"; exit 1; }; \
	for r in $$(echo "$$rules" | awk -F': ' '/port: http$$/{print $$1}' | sort -u); do \
	  echo "$$rules" | grep "^$$r: " | grep -q "kubernetes.io/metadata.name: wardyn-runs" && { echo "the runs namespace is granted wardynd's plaintext http port — a run could send its bearer to wardynd in cleartext (#606); it gets the internal TLS port only"; exit 1; }; \
	done; \
	true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set service.internalPort=8080 2>&1 | grep -q "service.internalPort 8080 collides" || { echo "chart no longer refuses service.internalPort == service.port"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn 2>&1 | grep -q "the public API would 401" || { echo "chart no longer refuses an install with neither an admin token nor an OIDC issuer"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set postgres.dsn.secretRef.name="" 2>&1 | grep -q "set either postgres.dsn" || { echo "chart no longer refuses an install with no DSN"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKey=fake 2>&1 | grep -q "secrets.ageKey applies to inline mode only" || { echo "chart no longer refuses an ageKey it would silently drop"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth 2>&1 | grep -q "no age identity is wired" || { echo "chart no longer refuses an external-DSN install with an ephemeral age key — boot 2 cannot decrypt what boot 1 wrote, so the pod crash-loops on its SECOND start and those rows are unrecoverable (W27-S1-5)"; exit 1; }
	@# Store mode (#644): no age key is the goal once a key service wraps the per-person keys, a dedicated audience-"vault" token is projected, and a missing address or role is a render refusal (wardynd would refuse to boot).
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=wardyn --set kek.provider=transit --set kek.transit.key=wardyn-kek) || { echo "store mode with an external DSN and no age key no longer renders"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_SECRET_STORE" | grep -q 'value: "vaultkv"' || { echo "secretStore.backend=vaultkv did not render WARDYN_SECRET_STORE"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_VAULT_K8S_TOKEN_FILE" | grep -q '/var/run/secrets/wardyn-vault/token' || { echo "store mode did not point wardynd at the projected Vault token"; exit 1; }; \
	echo "$$out" | grep -A3 "serviceAccountToken:" | grep -q 'audience: "vault"' || { echo "the projected Vault token lost its audience — a token for the API server would be sent to Vault"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_AGE_KEY" && { echo "store mode rendered WARDYN_AGE_KEY although none was wired"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'automountServiceAccountToken: false')" = "2" ] || { echo "store mode turned on the API-server token automount — the Vault token is a separate projected volume"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv 2>&1 | grep -q "needs secretStore.vault.addr" || { echo "chart no longer refuses vaultkv with no Vault address"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 2>&1 | grep -q "needs secretStore.vault.role" || { echo "chart no longer refuses Kubernetes auth with no Vault role"; exit 1; }
	@# An external store wraps no key: with neither an age identity nor a key service the per-person masking keys have nothing to wrap under, which wardynd refuses at boot, so the chart refuses the render; an age identity alone is enough.
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=wardyn 2>&1 | grep -q "secretStore.backend=vaultkv with no age identity and no key service" || { echo "chart no longer refuses vaultkv store mode with nothing to wrap the per-person keys under"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=azurekv --set secretStore.azure.vaultUrl=https://kv1.vault.azure.net --set secretStore.azure.tenantId=tenant-1 --set secretStore.azure.clientId=client-1 2>&1 | grep -q "secretStore.backend=azurekv with no age identity and no key service" || { echo "chart no longer refuses azurekv store mode with nothing to wrap the per-person keys under"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=wardyn --set secrets.ageKeyFromSecret=true >/dev/null || { echo "vaultkv store mode with an age identity no longer renders"; exit 1; }
	@# #682: store mode with secretFiles is the env-free install — no secret-carrying var (cmd/wardynd secretFileSettings) reaches the pod as a value or a secretKeyRef, and no age key is wired at all.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=wardyn --set secretFiles.enabled=true --set kek.provider=transit --set kek.transit.key=wardyn-kek) || { echo "store mode with secretFiles.enabled no longer renders"; exit 1; }; \
	dep=$$(echo "$$out" | awk '/^---/{r=0} /^kind: Deployment$$/{r=1} r'); \
	echo "$$dep" | grep -q "kind: Deployment" || { echo "store mode with secretFiles.enabled rendered no Deployment — the absence checks below would be vacuous"; exit 1; }; \
	echo "$$dep" | grep -q "secretKeyRef" && { echo "store mode with secretFiles.enabled still renders a secretKeyRef env var"; exit 1; }; \
	echo "$$dep" | grep -qE 'name: WARDYN_(PG_DSN|PG_MIGRATE_DSN|ADMIN_TOKEN|AGE_KEY|OIDC_CLIENT_SECRET|DIRECTORY_CLIENT_SECRET|AUDIT_SINKS|APPROVAL_NOTIFY|ORG_ENROLMENT_TOKEN|VAULT_TOKEN)$$' && { echo "store mode with secretFiles.enabled renders a secret-carrying var as a value"; exit 1; }; \
	echo "$$dep" | grep -q "name: WARDYN_AGE_KEY" && { echo "store mode wired an age key (value or _FILE) — it needs none"; exit 1; }; \
	for v in PG_DSN ADMIN_TOKEN; do echo "$$dep" | grep -A1 "name: WARDYN_$${v}_FILE" | grep -q 'value: "/etc/wardyn/secrets/' || { echo "store mode with secretFiles.enabled did not point WARDYN_$${v}_FILE into the boot-secrets mount"; exit 1; }; done
	@# B3 (T-60, #720): flipping secretFiles.enabled on an EXISTING pg-mode install
	@# (external DSN Secret, secrets.ageKeyFromSecret — the shape a real 0.7.11
	@# install upgrading to file mode has) must keep the SAME age-key Secret and
	@# key: only the delivery (secretKeyRef vs a projected file) may change, never
	@# which row is read, or the upgrade decrypts nothing the old boot wrote.
	@offOut=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true); \
	onOut=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set secretFiles.enabled=true); \
	offSecret=$$(echo "$$offOut" | grep -A4 "name: WARDYN_AGE_KEY$$" | grep "name:" | tail -1 | awk '{print $$2}'); \
	offKey=$$(echo "$$offOut" | grep -A4 "name: WARDYN_AGE_KEY$$" | grep "key:" | awk '{print $$2}'); \
	[ -n "$$offSecret" ] && [ "$$offKey" = "age-key" ] || { echo "secretFiles.enabled=false render did not wire WARDYN_AGE_KEY from a secretKeyRef with key age-key — the B3 comparison below would be vacuous"; exit 1; }; \
	echo "$$onOut" | grep -q "name: $$offSecret$$" || { echo "B3: secretFiles.enabled=true no longer sources its boot-secrets volume from the SAME Secret ($$offSecret) the env-mode age key uses — an upgrade would read a different row"; exit 1; }; \
	echo "$$onOut" | grep -A20 "^        - name: boot-secrets$$" | grep -A3 "name: $$offSecret$$" | grep -q "path: age-key" || { echo "B3: secretFiles.enabled=true no longer projects that Secret's age-key entry — an upgrade would find no age identity at the _FILE path"; exit 1; }
	@# Two Vault roles (#646): rolePlatform renders WARDYN_VAULT_ROLE_PLATFORM, and a second role that separates nothing is a render refusal.
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=wardyn-credentials --set secretStore.vault.rolePlatform=wardyn-platform --set kek.provider=transit --set kek.transit.key=wardyn-kek | grep -A1 "name: WARDYN_VAULT_ROLE_PLATFORM" | grep -q 'value: "wardyn-platform"' || { echo "secretStore.vault.rolePlatform did not render WARDYN_VAULT_ROLE_PLATFORM"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=wardyn --set secretStore.vault.rolePlatform=wardyn 2>&1 | grep -q "needs secretStore.vault.auth=kubernetes and a role other than" || { echo "chart no longer refuses a platform role equal to the credentials role"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.auth=token-file --set secretStore.vault.tokenFile=/vault/secrets/token --set secretStore.vault.rolePlatform=wardyn-platform 2>&1 | grep -q "needs secretStore.vault.auth=kubernetes and a role other than" || { echo "chart no longer refuses a platform role with token-file auth"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=wardyn --set kek.provider=transit --set kek.transit.key=wardyn-kek) || { echo "the single-Vault-role render no longer renders — the absence check would pass on nothing"; exit 1; }; \
	echo "$$out" | grep -q "WARDYN_VAULT_ROLE_PLATFORM" && { echo "one Vault role rendered WARDYN_VAULT_ROLE_PLATFORM"; exit 1; } || true
	@# Store mode in Azure Key Vault (#645): workload identity labels the pod and annotates the service account, no age key is required, and a missing URL, tenant or client id, or two stores at once, is a render refusal.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=azurekv --set secretStore.azure.vaultUrl=https://kv1.vault.azure.net --set secretStore.azure.tenantId=tenant-1 --set secretStore.azure.clientId=client-1 --set kek.provider=azurekv --set kek.azurekv.key=https://kv1.vault.azure.net/keys/wardyn-kek --set kek.azurekv.signingKey=https://kv1.vault.azure.net/keys/wardyn-kek-sig) || { echo "azurekv store mode with an external DSN and no age key no longer renders"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_SECRET_STORE" | grep -q 'value: "azurekv"' || { echo "secretStore.backend=azurekv did not render WARDYN_SECRET_STORE"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AZURE_KV_URL" | grep -q 'kv1.vault.azure.net' || { echo "secretStore.azure.vaultUrl did not render WARDYN_AZURE_KV_URL"; exit 1; }; \
	echo "$$out" | grep -q 'azure.workload.identity/use: "true"' || { echo "workload identity did not label the pod — the webhook would inject no token"; exit 1; }; \
	echo "$$out" | grep -q 'azure.workload.identity/client-id: client-1' || { echo "workload identity did not annotate the service account with the client id"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_AGE_KEY" && { echo "azurekv store mode rendered WARDYN_AGE_KEY although none was wired"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=azurekv 2>&1 | grep -q "needs secretStore.azure.vaultUrl" || { echo "chart no longer refuses azurekv with no Key Vault URL"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=azurekv --set secretStore.azure.vaultUrl=https://kv1.vault.azure.net 2>&1 | grep -q "needs secretStore.azure.tenantId" || { echo "chart no longer refuses workload identity with no tenant or client id"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.azure.vaultUrl=https://kv1.vault.azure.net --set secretStore.azure.tenantId=t --set secretStore.azure.clientId=c --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=r --set secrets.allowEphemeralAgeKey=true 2>&1 | grep -q "not both" || { echo "chart no longer refuses two external secret stores"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.allowEphemeralAgeKey=true) || { echo "the allowEphemeralAgeKey render no longer renders — the absence check would pass on nothing"; exit 1; }; \
	echo "$$out" | grep -q "azure.workload.identity" && { echo "a pg install carries workload identity markers"; exit 1; } || true
	@# Key Vault KEK (#587): WARDYN_KEK=azurekv and both keys render with the shared identity and workload identity, no age key is required, and a missing key, one key alone, or two key services at once, is a render refusal.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.provider=azurekv --set kek.azurekv.key=https://kv1.vault.azure.net/keys/wardyn-kek --set kek.azurekv.signingKey=https://kv1.vault.azure.net/keys/wardyn-kek-sig --set secretStore.azure.tenantId=tenant-1 --set secretStore.azure.clientId=client-1) || { echo "kek.provider=azurekv with an external DSN and no age key no longer renders"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_KEK$$" | grep -q 'value: "azurekv"' || { echo "kek.provider=azurekv did not render WARDYN_KEK"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AZURE_KEK_SIGNING_KEY" | grep -q 'wardyn-kek-sig' || { echo "kek.azurekv.signingKey did not render WARDYN_AZURE_KEK_SIGNING_KEY"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AZURE_CLIENT_ID" | grep -q 'client-1' || { echo "the Key Vault KEK did not render the Azure identity"; exit 1; }; \
	echo "$$out" | grep -q 'azure.workload.identity/use: "true"' || { echo "the Key Vault KEK did not label the pod for workload identity"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_AZURE_KV_URL" && { echo "the Key Vault KEK rendered the store's WARDYN_AZURE_KV_URL"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.provider=azurekv --set secretStore.azure.tenantId=t --set secretStore.azure.clientId=c 2>&1 | grep -q "kek.provider=azurekv needs kek.azurekv.key and kek.azurekv.signingKey" || { echo "chart no longer refuses kek.provider=azurekv with no keys"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.azurekv.key=https://kv1.vault.azure.net/keys/k --set kek.azurekv.signingKey=https://kv1.vault.azure.net/keys/s --set secretStore.azure.tenantId=t --set secretStore.azure.clientId=c --set kek.transit.key=wardyn --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=r --set secrets.allowEphemeralAgeKey=true 2>&1 | grep -q "both name a key service; configure one" || { echo "chart no longer refuses a Key Vault KEK beside a Transit key"; exit 1; }
	@# AWS KMS KEK (#588): WARDYN_KEK=awskms and the key render with no age key, also beside vaultkv store mode; a missing key, a second key service or key domains is a render refusal.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.provider=awskms --set kek.awskms.key=arn:aws:kms:us-east-1:111122223333:key/00000000-0000-0000-0000-000000000000) || { echo "kek.provider=awskms with an external DSN and no age key no longer renders"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_KEK$$" | grep -q 'value: "awskms"' || { echo "kek.provider=awskms did not render WARDYN_KEK"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AWS_KMS_KEY" | grep -q 'key/00000000-0000-0000-0000-000000000000' || { echo "kek.awskms.key did not render WARDYN_AWS_KMS_KEY"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_AGE_KEY" && { echo "kek.provider=awskms rendered WARDYN_AGE_KEY although none was wired"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secretStore.backend=vaultkv --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=wardyn --set kek.provider=awskms --set kek.awskms.key=arn:aws:kms:us-east-1:111122223333:key/00000000-0000-0000-0000-000000000000 >/dev/null || { echo "vaultkv store mode with an AWS KMS key service and no age key no longer renders"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.provider=awskms 2>&1 | grep -q "kek.provider=awskms needs kek.awskms.key" || { echo "chart no longer refuses kek.provider=awskms with no key"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.awskms.key=arn:aws:kms:us-east-1:111122223333:key/00000000-0000-0000-0000-000000000000 --set kek.transit.key=wardyn --set secretStore.vault.addr=https://vault.example:8200 --set secretStore.vault.role=r --set secrets.allowEphemeralAgeKey=true 2>&1 | grep -q "kek.awskms.key and kek.transit.key or kek.azurekv.key both name a key service" || { echo "chart no longer refuses an AWS KMS key beside a Transit key"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set kek.provider=awskms --set kek.awskms.key=arn:aws:kms:us-east-1:111122223333:key/00000000-0000-0000-0000-000000000000 --set kek.domains.acme.transit.key=acme-keys --set kek.domains.acme.transit.role=wardyn-acme 2>&1 | grep -q "AWS KMS key domains are not supported yet" || { echo "chart no longer refuses key domains beside AWS KMS"; exit 1; }
	@# Key Vault platform split (#1559): the second key pair and identity render, and an equal pair, a half-set pair or a missing client id is a render refusal.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.provider=azurekv --set kek.azurekv.key=https://kv1.vault.azure.net/keys/wardyn-kek --set kek.azurekv.signingKey=https://kv1.vault.azure.net/keys/wardyn-kek-sig --set secretStore.azure.tenantId=t --set secretStore.azure.clientId=client-1 --set kek.azurekv.keyPlatform=https://kv1.vault.azure.net/keys/wardyn-boot --set kek.azurekv.signingKeyPlatform=https://kv1.vault.azure.net/keys/wardyn-boot-sig --set secretStore.azure.clientIdPlatform=client-2) || { echo "the Key Vault platform split no longer renders"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AZURE_KEK_KEY_PLATFORM" | grep -q 'wardyn-boot' || { echo "kek.azurekv.keyPlatform did not render WARDYN_AZURE_KEK_KEY_PLATFORM"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM" | grep -q 'wardyn-boot-sig' || { echo "kek.azurekv.signingKeyPlatform did not render WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AZURE_CLIENT_ID_PLATFORM" | grep -q 'client-2' || { echo "secretStore.azure.clientIdPlatform did not render WARDYN_AZURE_CLIENT_ID_PLATFORM"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.provider=azurekv --set kek.azurekv.key=https://kv1.vault.azure.net/keys/wardyn-kek --set kek.azurekv.signingKey=https://kv1.vault.azure.net/keys/wardyn-kek-sig --set secretStore.azure.tenantId=t --set secretStore.azure.clientId=client-1 --set kek.azurekv.keyPlatform=https://KV1.vault.azure.net/keys/Wardyn-KEK --set kek.azurekv.signingKeyPlatform=https://kv1.vault.azure.net/keys/wardyn-boot-sig --set secretStore.azure.clientIdPlatform=client-2 2>&1 | grep -q "other than kek.azurekv.key, kek.azurekv.signingKey and secretStore.azure.clientId" || { echo "chart no longer refuses a platform wrapping key equal to the credential key"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.provider=azurekv --set kek.azurekv.key=https://kv1.vault.azure.net/keys/wardyn-kek --set kek.azurekv.signingKey=https://kv1.vault.azure.net/keys/wardyn-kek-sig --set secretStore.azure.tenantId=t --set secretStore.azure.clientId=client-1 --set kek.azurekv.keyPlatform=https://kv1.vault.azure.net/keys/wardyn-boot --set kek.azurekv.signingKeyPlatform=https://kv1.vault.azure.net/keys/wardyn-boot-sig --set secretStore.azure.clientIdPlatform=CLIENT-1 2>&1 | grep -q "other than kek.azurekv.key, kek.azurekv.signingKey and secretStore.azure.clientId" || { echo "chart no longer refuses a platform client id equal to the credential client id"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set kek.provider=azurekv --set kek.azurekv.key=https://kv1.vault.azure.net/keys/wardyn-kek --set kek.azurekv.signingKey=https://kv1.vault.azure.net/keys/wardyn-kek-sig --set secretStore.azure.tenantId=t --set secretStore.azure.clientId=client-1 --set kek.azurekv.keyPlatform=https://kv1.vault.azure.net/keys/wardyn-boot --set kek.azurekv.signingKeyPlatform=https://kv1.vault.azure.net/keys/wardyn-boot-sig 2>&1 | grep -q "are set together or not at all" || { echo "chart no longer refuses a platform pair with no platform client id"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set kek.domains.acme.transit.key=acme-keys --set kek.domains.acme.transit.role=wardyn-acme --set kek.domains.beta.azurekv.key=https://b.vault.azure.net/keys/w --set kek.domains.beta.azurekv.signingKey=https://b.vault.azure.net/keys/s --set secretStore.azure.tenantId=t --set secretStore.azure.clientId=c) || { echo "kek.domains with two domains no longer renders"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_KEY_DOMAINS_FILE" | grep -q "key-domains/domains.json" || { echo "kek.domains did not render WARDYN_KEY_DOMAINS_FILE"; exit 1; }; \
	echo "$$out" | grep "domains.json:" | grep -q "acme-keys" || { echo "kek.domains did not render the Transit domain into the ConfigMap"; exit 1; }; \
	echo "$$out" | grep "domains.json:" | grep -q "keys/s" || { echo "kek.domains did not render the Key Vault domain into the ConfigMap"; exit 1; }
	@# An azurekv key domain alone is an Azure consumer: the shared Entra identity, workload-identity label and service-account annotation render, and a Transit-only install carries none of them.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set kek.domains.acme.azurekv.key=https://b.vault.azure.net/keys/w --set kek.domains.acme.azurekv.signingKey=https://b.vault.azure.net/keys/s --set kek.domains.acme.azurekv.clientId=dom-client --set secretStore.azure.tenantId=tenant-1 --set secretStore.azure.clientId=client-1) || { echo "a key domain of kind azurekv with the shared tenant and client no longer renders"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AZURE_TENANT_ID" | grep -q 'tenant-1' || { echo "an azurekv key domain did not render WARDYN_AZURE_TENANT_ID: the pod cannot build the domain KEK"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AZURE_CLIENT_ID$$" | grep -q 'client-1' || { echo "an azurekv key domain did not render WARDYN_AZURE_CLIENT_ID"; exit 1; }; \
	echo "$$out" | grep -A1 "name: WARDYN_AZURE_AUTH" | grep -q 'workload-identity' || { echo "an azurekv key domain did not render WARDYN_AZURE_AUTH"; exit 1; }; \
	echo "$$out" | grep -q 'azure.workload.identity/use: "true"' || { echo "an azurekv key domain did not label the pod for workload identity"; exit 1; }; \
	echo "$$out" | grep -q 'azure.workload.identity/client-id: client-1' || { echo "an azurekv key domain did not annotate the service account with the client id"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set kek.domains.acme.azurekv.key=https://b.vault.azure.net/keys/w --set kek.domains.acme.azurekv.signingKey=https://b.vault.azure.net/keys/s 2>&1 | grep -q "needs secretStore.azure.tenantId" || { echo "chart no longer refuses an azurekv key domain with no shared tenant or client id"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set kek.domains.acme.transit.key=acme-keys) || { echo "the Transit-only key-domain render no longer renders — the absence check below would pass on nothing"; exit 1; }; \
	echo "$$out" | grep -q 'WARDYN_AZURE\|azure.workload.identity' && { echo "a Transit-only key domain install carries Azure identity wiring"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set kek.domains.default.transit.key=k 2>&1 | grep -q "and never \"default\"" || { echo "chart no longer refuses a key domain named default"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.allowEphemeralAgeKey=true >/dev/null 2>&1 || { echo "secrets.allowEphemeralAgeKey no longer renders — the refusal has become a wall with no documented way past"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set env.WARDYN_AGE_KEY=AGE-SECRET-KEY-EXAMPLE >/dev/null 2>&1 || { echo "an age identity wired through .Values.env no longer satisfies the refusal — the chart refuses a render that is actually fine"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set readinessProbe.path=/readyz | grep -q 'path: "/readyz"' || { echo "readinessProbe.path=/readyz no longer renders the probe on /readyz — an install that sets it to keep readiness on Postgres would lose it"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox=null --set readinessProbe=null --set secrets.ageKeySecretRef=null --set ingress=null | grep -q 'path: "/healthz"' || { echo "chart no longer renders a values map whose 0.6 blocks are PRESENT-but-null — what '--set uiSandbox=null' reproduces, and what an operator clearing a block by hand (or a values file carrying it as null) supplies; an unguarded .Values.uiSandbox.enabled, .Values.secrets.ageKeySecretRef, or .Values.ingress kills that render on a nil pointer. NOT a --reuse-values case: docs/OPERATIONS.md's upgrade section explains that a merely-ADDED block is ABSENT under --reuse-values (that is what the | default dict guards are for)"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://u.example --set uiSandbox.port=8080 2>&1 | grep -q "uiSandbox.port and service.port are both" || { echo "chart no longer refuses uiSandbox.port == service.port — wardynd refuses to boot on it (validateUISandboxConfig), so the render would apply cleanly and then crash-loop"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://u.example >/dev/null 2>&1 || { echo "uiSandbox with no SSO and no originTemplate no longer renders — the chart warns in NOTES.txt there, it does not refuse"; exit 1; }
	@# helm template does not render NOTES, so read the source, as scripts/test-helm-runnerd.sh does.
	@grep -F -A3 '"WARDYN_OIDC_ISSUER"' deploy/helm/wardyn/templates/NOTES.txt | grep -F "so a page one run serves can reach another run's app in the same person's browser." >/dev/null || { echo "NOTES.txt no longer warns about a shared UI-sandbox origin with no SSO and no originTemplate"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://wardyn-ui.example.com --set uiSandbox.originTemplate=https://run-{run}.ui.example.com:8443 --set uiSandbox.ingress.enabled=true --show-only templates/ui-ingress.yaml) || { echo "uiSandbox.ingress no longer renders"; exit 1; }; \
	echo "$$out" | grep -q 'host: "wardyn-ui.example.com"' || { echo "uiSandbox.ingress did not route the advertiseURL host"; exit 1; }; \
	echo "$$out" | grep -q 'host: "\*.ui.example.com"' || { echo "uiSandbox.ingress did not route the wildcard host originTemplate needs"; exit 1; }; \
	echo "$$out" | grep -q "name: ui$$" || { echo "uiSandbox.ingress does not target the ui port"; exit 1; }; \
	echo "$$out" | grep -q "name: http$$" && { echo "uiSandbox.ingress targets the console's http port — the shared origin the second listener exists to prevent"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://wardyn-ui.example.com --set uiSandbox.originTemplate=https://ui.example.com/{run} --set uiSandbox.ingress.enabled=true 2>&1 | grep -q "needs {run} inside the first host label" || { echo "uiSandbox.ingress no longer refuses an originTemplate one wildcard host cannot cover"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=wardyn-ui.example.com --set uiSandbox.ingress.enabled=true 2>&1 | grep -q "needs uiSandbox.advertiseURL as a full URL" || { echo "uiSandbox.ingress no longer refuses an advertiseURL with no scheme — it would render host: \"\", which an Ingress reads as every host"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://wardyn.example.com --set uiSandbox.ingress.enabled=true --set ingress.enabled=true --set 'ingress.hosts[0].host=wardyn.example.com' 2>&1 | grep -q "also routes the console host" || { echo "uiSandbox.ingress no longer refuses the console's own host"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://wardyn-ui.example.com --set uiSandbox.originTemplate=https://run-{run}.ui.example.com --set uiSandbox.ingress.enabled=true --set ingress.enabled=true --set 'ingress.hosts[0].host=console.ui.example.com' 2>&1 | grep -q "also routes the console host" || { echo "uiSandbox.ingress no longer refuses a wildcard host that covers the console's host"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://u.example --set env.WARDYN_OIDC_ISSUER=https://idp.example.com --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@b.example 2>&1 | grep -q "uiSandbox.originTemplate is required" || { echo "chart no longer refuses uiSandbox with SSO and no originTemplate — wardynd refuses to boot on it, so the render would apply cleanly and then crash-loop"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://u.example --set env.WARDYN_OIDC_ISSUER=https://idp.example.com --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@b.example --set uiSandbox.acceptSharedOrigin=true 2>&1 | grep -q "name: WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN" || { echo "uiSandbox.acceptSharedOrigin did not render the WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN hatch wardynd needs to boot"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://u.example --set env.WARDYN_OIDC_ISSUER=https://idp.example.com --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@b.example --set uiSandbox.originTemplate=https://run-{run}.ui.example.com >/dev/null 2>&1 || { echo "uiSandbox with SSO and an originTemplate no longer renders"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://u.example --set env.WARDYN_OIDC_ISSUER=https://idp.example.com --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@b.example --set-string env.WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE=https://run-{run}.ui.example.com >/dev/null 2>&1 || { echo "uiSandbox with SSO and the origin set through env no longer renders — wardynd boots with it, so the chart must not refuse it"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://u.example --set env.WARDYN_OIDC_ISSUER=https://idp.example.com --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@b.example --set extraEnv[0].name=WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE --set-string extraEnv[0].value=https://run-{run}.ui.example.com >/dev/null 2>&1 || { echo "uiSandbox with SSO and the origin set through extraEnv no longer renders — wardynd boots with it, so the chart must not refuse it"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://u.example --set env.WARDYN_OIDC_ISSUER=https://idp.example.com --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@b.example --set extraEnv[0].name=WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE --set extraEnv[0].valueFrom.secretKeyRef.name=s --set extraEnv[0].valueFrom.secretKeyRef.key=k >/dev/null 2>&1 || { echo "uiSandbox with SSO and the origin set through an extraEnv valueFrom no longer renders — wardynd boots with it, so the chart must not refuse it"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set ssh.enabled=true --set ssh.advertiseHost=h.example --set ssh.port=8080 2>&1 | grep -q "ssh.port and service.port are both" || { echo "chart no longer refuses ssh.port == service.port — the Service would carry one port number twice and the API server rejects it"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set replicas=5 2>&1 | grep -q "replicas > 1 is refused" || { echo "chart no longer refuses replicas > 1 without ha.enabled — a second replica without HA mode would run without the shared masking registry and the cross-replica locks"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=false 2>&1 | grep -q "k8s.enabled requires serviceAccount.automount=true" || { echo "chart no longer refuses k8s.enabled with serviceAccount.automount=false — the k8s runner needs the API server"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set serviceAccount.automount=true 2>&1 | grep -q "k8s.enabled requires k8s.proxyImage" || { echo "chart no longer refuses k8s.enabled with an empty k8s.proxyImage — the k8s runner substrate refuses to construct (errProxyImageUnset), a BOOT-time crash-loop, not a per-run one"; exit 1; }
	@# lane w6-security (v0.7.4, W6-S4): the orphan sweep reaches a run whose agent
	@# AND proxy pods are both gone through its NETWORKPOLICY labels — never by
	@# listing Secrets. `list` on secrets returns every Secret's BODY and RBAC
	@# cannot scope a list by label, so in the default (release-namespace)
	@# configuration this render exercises, that one verb is plaintext read of the
	@# DB DSN, the OIDC client secret and the ingress TLS key. 0.7.3 granted it to
	@# nothing and neither may 0.7.4. A NetworkPolicy carries no credential, and
	@# CreateSandbox/teardown order the two so a Secret never outlives its
	@# NetworkPolicies (internal/runner/k8s/secret_lifetime_test.go) — which is
	@# what makes the netpol label a complete key for the Secret.
	@# Asserted on the Role block specifically: granting these in the cluster-scoped
	@# ClusterRole instead would satisfy a bare grep while widening every namespace.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.allowRunsInReleaseNamespace=true); \
	role=$$(echo "$$out" | awk '/^---/{r=0} /^kind: Role$$/{r=1} r'); \
	echo "$$out" | grep -qE 'resources: \[[^]]*"secrets"' || { echo "the render has no secrets rule — the verb assertions below would be vacuous"; exit 1; }; \
	echo "$$role" | grep -A1 'resources: \["events"\]' | grep -q 'verbs: \["list"\]$$' || { echo "the k8s-runner Role does not grant events: [list] exactly — without it an image pull on Kubernetes reads as ContainerCreating and the sign-in door's download step never lights (#807); any verb beyond list is more than pull_events.go issues"; exit 1; }; \
	echo "$$out" | awk '/^---/{c=0} /^kind: ClusterRole$$/{c=1} c' | grep -q '"events"' && { echo "the ClusterRole grants events — that is every namespace's Events; the grant belongs in the namespaced Role only (#807)"; exit 1; } || true; \
	echo "$$role" | grep -A1 'resources: \["networkpolicies"\]' | grep -q '"list"' || { echo "the k8s-runner Role does not grant networkpolicies: list — SweepOrphanedSandboxes keys the both-pods-gone reclaim on the run's NetworkPolicy labels, so without it that run's Secret (proxy config + every secret_env value) is never reclaimed"; exit 1; }; \
	echo "$$out" | awk 'function flush() { if (blk ~ /resources: \[[^]]*"secrets"/ && blk ~ /"(get|list|watch)"/) print "x"; blk = "" } /^---/ || /^ *- apiGroups:/ { flush() } { blk = blk " " $$0 } END { flush() }' | grep -q x && { echo "the k8s-runner Role grants a Secret-BODY read verb (get/list/watch) on secrets — every one of them returns the object's data, RBAC cannot scope them by label, and with runsNamespace unset that is namespace-wide plaintext read of the control plane's own Secrets. wardynd never reads a Secret back: the kubelet mounts the per-run one into the proxy pod, and the sweep finds it by its NetworkPolicy labels"; exit 1; } || true
	@# B12b-F7 retired in 0.7.8 (deployment.yaml's guard comment carries the
	@# full reasoning): the shipped default floor moved CC2 -> CC1, so this
	@# exact shape — no RuntimeClass pinned, no policy override — is now the
	@# unblocked default case and must render clean rather than refuse.
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.allowRunsInReleaseNamespace=true >/dev/null 2>&1 || { echo "k8s.enabled with no CC2/CC3 RuntimeClass pinned and no defaultPolicy override no longer renders — the 0.7.8 shipped CC1 floor should make this the default, unblocked case (B12b-F7 retired)"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.allowRunsInReleaseNamespace=true --set-file defaultPolicy=examples/policies/demo.json >/dev/null 2>&1 || { echo "a CC1-floor defaultPolicy (examples/policies/demo.json) override no longer renders"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.allowRunsInReleaseNamespace=true --set k8s.runtimeClasses.CC3=kata-qemu >/dev/null 2>&1 || { echo "a CC3-only RuntimeClass pin no longer renders"; exit 1; }
	@# R-01: deploy/kind/quickstart.sh's generated values (k8s.enabled + proxyImage +
	@# a real runsNamespace + env.WARDYN_DEFAULT_POLICY, no runtimeClasses pin) must
	@# render clean — this is the exact shape `make kind-quickstart` feeds the chart.
	@# The env override predates B12b-F7's retirement and is now redundant (both
	@# default.json and demo.json floor at CC1) but harmless, so it stays.
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=ghcr.io/example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runsNamespace=wardyn-runs --set env.WARDYN_DEFAULT_POLICY=/examples/policies/demo.json >/dev/null 2>&1 || { echo "deploy/kind/quickstart.sh's generated values (k8s.enabled, proxyImage, a real runsNamespace, env.WARDYN_DEFAULT_POLICY, no runtimeClasses pin) no longer render — make kind-quickstart's helm upgrade --install would fail closed (R-01)"; exit 1; }
	@# The absence check below needs a render that SUCCEEDED and a Role that
	@# EXISTS, or it passes on nothing: `grep -q X && fail || true` is satisfied
	@# just as well by empty input, so a render that started failing for any
	@# reason would have retired this assertion silently.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true) || { echo "the k8s.enabled render (drives UNSET) no longer renders at all — the persistentvolumeclaims absence check below would then pass on empty input"; exit 1; }; \
	echo "$$out" | grep -q '^kind: Role$$' || { echo "that render produced no k8s-runner Role — the persistentvolumeclaims absence check below would be vacuous"; exit 1; }; \
	echo "$$out" | grep -q 'persistentvolumeclaims' && { echo "the k8s-runner Role grants persistentvolumeclaims with drives.enabled UNSET — the switch is not gating anything"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true --set drives=null >/dev/null 2>&1 || { echo "a values map carrying drives as an explicit null no longer renders — '--set drives=null' is the null-robustness case (an operator clearing the block), not the --reuse-values one; see docs/OPERATIONS.md's upgrade section"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true --set userDrives.enabled=true 2>&1 | grep -q "userDrives was renamed to drives" || { echo "chart no longer refuses the pre-0.8 userDrives.enabled=true — nothing reads that key, so the render would succeed with drives RBAC off and every drive run would fail at dispatch (#658)"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true --set userDrives.enabled=false >/dev/null 2>&1 || { echo "userDrives.enabled=false no longer renders — every pre-0.8 --reuse-values map carries that old default, and it is the one way past the userDrives.enabled=true refusal under --reuse-values (--set userDrives=null cannot clear a key the old release set)"; exit 1; }
	@# The OTHER half of the verb-list assertion above: drives.reclaim.enabled
	@# ON must render EXACTLY [get, create, delete] — no deletecollection, no
	@# list — and still in the namespaced Role. Asserting the LIST, both ways, is
	@# the only form of this test that can fail: "the Role renders" is true
	@# whether or not delete is in it (#166).
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true --set drives.enabled=true --set drives.reclaim.enabled=true) || { echo "drives.reclaim.enabled=true no longer renders at all — the verb-list assertions below would pass on empty input"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'resources: \["persistentvolumeclaims"\]')" = "1" ] || { echo "the reclaim render grants persistentvolumeclaims in more than one rule (or none) — a SECOND rule is invisible to a grep that only checks the first"; exit 1; }; \
	echo "$$out" | awk '/^---/{r=0} /^kind: Role$$/{r=1} r' | grep -A1 'persistentvolumeclaims' | grep -q 'verbs: \["get", "create", "delete"\]$$' || { echo "drives.reclaim.enabled=true did not render EXACTLY persistentvolumeclaims verbs [get, create, delete] in the namespaced Role — an absent delete makes POST /drives/{id}/reclaim 403 forever, and deletecollection or list appearing here widens one-object-at-a-time reclaim into a sweep"; exit 1; }
	@# And the value defaults OFF even when drives itself is on: a reclaim
	@# block that is absent, or explicitly null, must not grant delete.
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true --set drives.enabled=true --set drives.reclaim=null | grep -A1 'persistentvolumeclaims' | grep -q 'verbs: \["get", "create"\]$$' || { echo "drives.reclaim present-but-null (an operator clearing the block, or --reuse-values from a release that predates it) did not render the DEFAULT verb list — an unguarded .Values.drives.reclaim.enabled either kills the render on a nil pointer or, worse, reads as on"; exit 1; }
	@# ha.enabled (0.8.6) is the one switch for more than one replica; allowMultiReplica is removed.
	@# Every refusal is asserted by its message, and the extraEnv half of each guard is asserted on its own:
	@# a guard that read only .Values.env would pass the env cases while extraEnv set the unsafe value.
	@H='helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true'; HA="$$H --set ha.enabled=true --set replicas=2"; K8S='--set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true'; \
	$$H --set allowMultiReplica=true 2>&1 | grep -q 'allowMultiReplica was removed' || { echo 'chart no longer refuses allowMultiReplica=true with a pointer to ha.enabled'; exit 1; }; \
	$$H --set replicas=2 2>&1 | grep -q 'replicas > 1 is refused without ha.enabled' || { echo 'chart no longer refuses replicas=2 without ha.enabled'; exit 1; }; \
	$$H --set env.WARDYN_HA=true 2>&1 | grep -q 'WARDYN_HA is set through env or extraEnv' || { echo 'chart no longer refuses a hand-set WARDYN_HA, which lifts the single-instance lock without the HA guards'; exit 1; }; \
	$$HA --set env.WARDYN_RECORDING_STORE=fs 2>&1 | grep -q 'ha.enabled needs WARDYN_RECORDING_STORE' || { echo 'chart no longer refuses ha.enabled with env WARDYN_RECORDING_STORE=fs'; exit 1; }; \
	$$HA --set 'extraEnv[0].name=WARDYN_RECORDING_STORE' --set 'extraEnv[0].value=fs' 2>&1 | grep -q 'ha.enabled needs WARDYN_RECORDING_STORE' || { echo 'chart no longer refuses ha.enabled with extraEnv WARDYN_RECORDING_STORE=fs'; exit 1; }; \
	$$HA --set env.WARDYN_RECORDING_STORE=pg --set 'extraEnv[0].name=WARDYN_RECORDING_STORE' --set 'extraEnv[0].value=fs' 2>&1 | grep -q 'ha.enabled needs WARDYN_RECORDING_STORE' || { echo 'extraEnv renders after env and wins, so env pg with extraEnv fs must still be refused'; exit 1; }; \
	$$H --set ha.enabled=true --set persistence.enabled=true --set env.WARDYN_RECORDING_STORE=pg 2>&1 | grep -q 'ha.enabled refuses persistence.enabled=true' || { echo 'chart no longer refuses ha.enabled with persistence.enabled=true'; exit 1; }; \
	$$HA --set env.WARDYN_RECORDING_STORE=pg --set env.WARDYN_AUDIT_SPOOL=/var/spool.jsonl 2>&1 | grep -q 'ha.enabled needs WARDYN_AUDIT_SPOOL under /tmp' || { echo 'chart no longer refuses an env WARDYN_AUDIT_SPOOL outside /tmp under ha.enabled'; exit 1; }; \
	$$HA --set env.WARDYN_RECORDING_STORE=pg --set 'extraEnv[0].name=WARDYN_AUDIT_SPOOL' --set 'extraEnv[0].value=/data/spool.jsonl' 2>&1 | grep -q 'ha.enabled needs WARDYN_AUDIT_SPOOL under /tmp' || { echo 'chart no longer refuses an extraEnv WARDYN_AUDIT_SPOOL outside /tmp under ha.enabled'; exit 1; }; \
	$$HA --set env.WARDYN_RECORDING_STORE=pg 2>&1 | grep -q 'ha.enabled needs the Kubernetes runner' || { echo 'chart no longer refuses ha.enabled without k8s.enabled: wardynd exits at boot on WARDYN_HA with the docker runner'; exit 1; }; \
	out=$$($$HA $$K8S --set env.WARDYN_RECORDING_STORE=pg) || { echo 'ha.enabled with k8s.enabled, replicas=2 and the pg recording store no longer renders'; exit 1; }; \
	echo "$$out" | grep -q 'replicas: 2$$' || { echo 'ha.enabled did not render replicas: 2'; exit 1; }; \
	./scripts/check-ha-peer-egress.sh --self-test >/dev/null || { echo "scripts/check-ha-peer-egress.sh failed its own fixtures"; exit 1; }; \
	echo "$$out" | ./scripts/check-ha-peer-egress.sh || { echo 'ha.enabled rendered no control-plane NetworkPolicy egress rule to this release'"'"'s control-plane pods on TCP port internal: every runner peer dial is dropped'; exit 1; }; \
	solo=$$($$H $$K8S) || { echo 'the k8s.enabled render without ha.enabled no longer renders'; exit 1; }; \
	echo "$$solo" | ./scripts/check-ha-peer-egress.sh && { echo 'the control-plane NetworkPolicy allows egress to the internal port without ha.enabled'; exit 1; }; \
	echo "$$out" | grep -q 'kind: PodDisruptionBudget' || { echo 'ha.enabled rendered no PodDisruptionBudget'; exit 1; }; \
	echo "$$out" | grep -q 'minAvailable: 1$$' || { echo 'the PodDisruptionBudget is not minAvailable: 1'; exit 1; }; \
	echo "$$out" | grep -q 'podAntiAffinity:' || { echo 'ha.enabled rendered no pod anti-affinity'; exit 1; }; \
	echo "$$out" | grep -A1 'name: WARDYN_HA$$' | grep -q 'value: "true"' || { echo 'ha.enabled did not set WARDYN_HA=true on the container'; exit 1; }; \
	echo "$$out" | grep -A1 'name: WARDYN_AUDIT_SPOOL$$' | grep -q 'value: "/tmp/audit-spool.jsonl"' || { echo 'ha.enabled did not render WARDYN_AUDIT_SPOOL=/tmp/audit-spool.jsonl'; exit 1; }; \
	echo "$$out" | grep -A1 'name: tmp$$' | grep -q 'emptyDir: {}' || { echo 'the tmp emptyDir the audit spool lives on is gone'; exit 1; }; \
	echo "$$out" | grep -q -- '-allow-multi-instance' && { echo 'the chart still passes -allow-multi-instance, which wardynd now refuses'; exit 1; }; \
	out=$$($$H $$K8S --set ha.enabled=true --set env.WARDYN_RECORDING_STORE=pg) || { echo 'ha.enabled with k8s.enabled and the default replicas no longer renders'; exit 1; }; \
	echo "$$out" | grep -q 'kind: PodDisruptionBudget' && { echo 'ha.enabled at replicas: 1 renders a PodDisruptionBudget; minAvailable 1 on one pod blocks every node drain'; exit 1; }; \
	out=$$($$H) || { echo 'the default render no longer renders — the absence check below would pass on nothing'; exit 1; }; \
	echo "$$out" | grep -q 'kind: PodDisruptionBudget' && { echo 'the DEFAULT render has a PodDisruptionBudget; it belongs to ha.enabled'; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set serviceAccount.create=false 2>&1 | grep -q "would bind the k8s-runner privileges" || { echo "chart no longer refuses k8s.enabled with serviceAccount.create=false and no serviceAccount.name — the RBAC binding would silently fall to the namespace default ServiceAccount"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true --set serviceAccount.create=false --set serviceAccount.name=my-existing-sa >/dev/null 2>&1 || { echo "serviceAccount.create=false with an explicit serviceAccount.name no longer renders — the refusal has become a wall with no documented way past"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.runsNamespace=wardyn-runs --set k8s.rbac.create=false); \
	[ "$$(echo "$$out" | grep -cE '^kind: (Cluster)?Role(Binding)?$$')" = "0" ] || { echo "k8s.rbac.create=false still rendered RBAC objects"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c 'namespace: wardyn-runs')" = "0" ] || { echo "k8s.rbac.create=false still rendered a wardyn-runs namespace reference (the RBAC Role/RoleBinding's own namespace)"; exit 1; }; \
	echo "$$out" | grep -q "kind: Deployment" || { echo "k8s.rbac.create=false suppressed the Deployment too — only the RBAC objects should be gated"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true --set k8s.rbac=null | grep -q '^kind: Role$$' || { echo "k8s.rbac=null (the key PRESENT and explicitly null, which is what '--set k8s.rbac=null' and a hand-cleared block both produce) no longer renders RBAC — hasKey must treat an absent key as unset, not as create=false"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeySecretRef.name=wardyn-age | grep -A3 "name: WARDYN_AGE_KEY" | grep -q "name: wardyn-age" || { echo "secrets.ageKeySecretRef.name did not wire WARDYN_AGE_KEY from that Secret"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeySecretRef.name=wardyn-age --set secrets.ageKeyFromSecret=true 2>&1 | grep -q "secrets.ageKeySecretRef.name is set together with" || { echo "chart no longer refuses two age-identity sources named at once"; exit 1; }
	@# #596 boot secrets as files: secretFiles.enabled turns every chart-wired secret
	@# into a WARDYN_*_FILE path into one projected volume, and must render NO secret
	@# as env at all — that absence is the scanner finding the mode exists to clear.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set secretFiles.enabled=true); \
	dep=$$(echo "$$out" | awk '/^---/{r=0} /^kind: Deployment$$/{r=1} r'); \
	echo "$$dep" | grep -q "kind: Deployment" || { echo "secretFiles.enabled rendered no Deployment — the absence check below would be vacuous"; exit 1; }; \
	echo "$$dep" | grep -qE 'secretKeyRef|name: WARDYN_(PG_DSN|ADMIN_TOKEN|AGE_KEY)$$' && { echo "secretFiles.enabled still renders a secret as env (a secretKeyRef, or a plain WARDYN_PG_DSN/ADMIN_TOKEN/AGE_KEY)"; exit 1; }; \
	for v in PG_DSN ADMIN_TOKEN AGE_KEY; do echo "$$dep" | grep -A1 "name: WARDYN_$${v}_FILE" | grep -q 'value: "/etc/wardyn/secrets/' || { echo "secretFiles.enabled did not point WARDYN_$${v}_FILE into the boot-secrets mount"; exit 1; }; done; \
	echo "$$dep" | grep -A1 '^        - name: boot-secrets$$' | grep -q "projected:" || { echo "secretFiles.enabled rendered no projected boot-secrets volume"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set postgres.dsn.secretRef.name= --set env.WARDYN_PG_DSN_FILE=/mnt/s/pg-dsn --set env.WARDYN_ADMIN_TOKEN_FILE=/mnt/s/admin-token --set env.WARDYN_AGE_KEY_FILE=/mnt/s/age-key) || { echo "an all-_FILE (Vault Agent / CSI) install no longer renders"; exit 1; }; \
	[ "$$(echo "$$out" | grep -c '^kind: Secret$$')" = "0" ] || { echo "an all-_FILE install still rendered a chart Secret"; exit 1; }; \
	echo "$$out" | grep -q "secretKeyRef" && { echo "an all-_FILE install still rendered a secretKeyRef"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_PG_DSN_FILE=/mnt/s/pg-dsn 2>&1 | grep -q "pick exactly one DSN source" || { echo "chart no longer refuses WARDYN_PG_DSN_FILE beside postgres.dsn.secretRef — in secretFiles mode the later _FILE entry would silently win"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set env.WARDYN_AGE_KEY=AGE-SECRET-KEY-EXAMPLE --set env.WARDYN_AGE_KEY_FILE=/mnt/s/age-key 2>&1 | grep -q "WARDYN_AGE_KEY and WARDYN_AGE_KEY_FILE are both set" || { echo "chart no longer refuses WARDYN_AGE_KEY beside WARDYN_AGE_KEY_FILE — wardynd refuses both forms at boot, so the pod would crash-loop"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set secrets.ageKeyFromSecret=true --set env.WARDYN_ADMIN_TOKEN=tok --set extraEnv[0].name=WARDYN_ADMIN_TOKEN_FILE --set extraEnv[0].value=/mnt/s/admin-token 2>&1 | grep -q "WARDYN_ADMIN_TOKEN and WARDYN_ADMIN_TOKEN_FILE are both set" || { echo "chart no longer refuses WARDYN_ADMIN_TOKEN beside WARDYN_ADMIN_TOKEN_FILE (across env and extraEnv) — wardynd refuses both forms at boot"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set postgres.dsn.secretRef.name= --set env.WARDYN_PG_DSN_FILE=/mnt/s/pg-dsn 2>&1 | grep -q "WARDYN_PG_DSN_FILE is a PERSISTENT Postgres, but no age identity is wired" || { echo "chart no longer refuses a file-delivered (Vault Agent / CSI) DSN with an ephemeral age key — boot 2 cannot decrypt what boot 1 wrote"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set-file defaultPolicy=examples/policies/demo.json --set env.WARDYN_DEFAULT_POLICY=/examples/policies/demo.json | grep -q 'value: "/examples/policies/demo.json"' || { echo "env.WARDYN_DEFAULT_POLICY no longer wins over the ConfigMap-backed default"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set awsSSOProxyInject=shadowed --set env.WARDYN_AWS_SSO_PROXY_INJECT=on | grep -A1 "name: WARDYN_AWS_SSO_PROXY_INJECT" | grep -q 'value: "on"' || { echo "env.WARDYN_AWS_SSO_PROXY_INJECT no longer wins over awsSSOProxyInject — scripts/kind-sso-walk.sh's --set env.WARDYN_AWS_SSO_PROXY_INJECT posture pin would stop working"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set defaultPolicy='not json' 2>&1 | grep -q "mustFromJson" || { echo "chart no longer refuses an invalid defaultPolicy at render"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set ingress.enabled=true 2>&1 | grep -q "ingress.enabled is set with no ingress.hosts" || { echo "chart no longer refuses ingress.enabled with no hosts — an Ingress with no rules applies cleanly and routes nothing"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set ingress.enabled=true --set 'ingress.hosts[0].host=wardyn.example.test' | grep -A2 'paths:' | grep -q 'path: /' || { echo "an ingress.hosts entry with no paths no longer defaults to the console root — it rendered paths: null, which the API server rejects"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set defaultPolicy='"just-a-string"' 2>&1 | grep -q "must be a JSON object" || { echo "chart no longer refuses a defaultPolicy that is valid JSON but not an object — wardynd cannot load it"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set defaultPolicy=123 2>&1 | grep -q "must be the policy as JSON TEXT" || { echo "chart no longer refuses a non-string defaultPolicy with a message naming the contract"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeySecretRef.name=wardyn-age --set secrets.ageKey=X 2>&1 | grep -q "pick exactly one age-identity source" || { echo "the two-age-sources refusal no longer wins over the inline-only one under the default external DSN — the operator is told about a mode they are not in"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set secrets.ageKeyFromSecret=true --set env.WARDYN_OIDC_ISSUER=https://issuer.example 2>&1 | grep -q "the operator allowlist is empty" || { echo "chart no longer refuses an OIDC issuer with no operator allowlist, no role map and no override — validateOperatorPosture refuses to BOOT on it, so the render would apply cleanly and the pod would crash-loop (the chart's own ci/all-on-values.yaml was that shape)"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set secrets.ageKeyFromSecret=true --set env.WARDYN_OIDC_ISSUER=https://issuer.example --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@example.com >/dev/null 2>&1 || { echo "a COMPLETE SSO recipe (issuer + operator allowlist) no longer renders — the refusal has become a wall with no documented way past"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set secrets.ageKeyFromSecret=true --set env.WARDYN_OIDC_ISSUER=https://issuer.example --set env.WARDYN_OIDC_ROLE_MAP=Wardyn.Admin=admin >/dev/null 2>&1 || { echo "a role-map-only SSO recipe no longer renders — validateOperatorPosture accepts it (hasRoleMap), so the chart must too"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set postgres.dsn.secretRef.name=ext --set secrets.ageKeyFromSecret=true --set-string env.WARDYN_ADMIN_TOKEN= 2>&1 | grep -q "the public API would 401" || { echo "an EMPTY env.WARDYN_ADMIN_TOKEN satisfies the auth refusal again — adminAuth reads an empty token as unconfigured, so the chart would render exactly the 401s-everything control plane the refusal exists to prevent"; exit 1; }
	@# The one refusal whose subject is an AUTHENTICATION BYPASS, and the only one
	@# the gate never asserted. WARDYN_LOCAL_MODE turns off public-API auth
	@# outright. Both reach the pod through .Values.env (rendered verbatim) and
	@# through .Values.extraEnv, so both doors are asserted.
	@for k in WARDYN_LOCAL_MODE WARDYN_ALLOW_LOCAL_MODE_WITH_OIDC; do \
		helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.$$k=true 2>&1 | grep -q "single-user desktop settings" || { echo "chart no longer refuses env.$$k on Kubernetes — local mode bypasses public-API authentication entirely"; exit 1; }; \
		helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set extraEnv[0].name=$$k --set extraEnv[0].value=true 2>&1 | grep -q "single-user desktop settings" || { echo "chart no longer refuses $$k via extraEnv — a refusal that only reads .Values.env leaves the documented secret-bearing door wide open"; exit 1; }; \
	done
	@# #549/#672: the retired model variables. A 0.7 values file configuring them
	@# (cmd/wardynd/testdata/values-0.7.yaml, the same file the boot refusal test
	@# reads) is refused at render, naming model providers; an inert "false"/"off"
	@# renders; and no values file the chart ships renders a retired variable.
	@helm template wardyn ./deploy/helm/wardyn -f cmd/wardynd/testdata/values-0.7.yaml 2>&1 | grep -q "Settings → Model providers" || { echo "chart renders a 0.7 values.yaml that still sets retired model variables — wardynd would crash-loop on it (#549)"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set-string env.WARDYN_SUBSCRIPTION_INJECT=off --set-string env.WARDYN_ALLOW_SHARED_SUBSCRIPTION=false >/dev/null || { echo "chart refuses an inert retired value (false/off) that wardynd boots with"; exit 1; }
	@for args in "--set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true" $$(for v in deploy/helm/wardyn/ci/*.yaml; do echo "-f=$$v"; done); do \
		out=$$(helm template wardyn ./deploy/helm/wardyn $$args) || { echo "helm template $$args no longer renders"; exit 1; }; \
		if echo "$$out" | grep -qE 'name: (WARDYN_(ANTHROPIC|OPENAI|BEDROCK)_[A-Z_]+|WARDYN_AGENT_ANTHROPIC_MODEL|WARDYN_SUBSCRIPTION_INJECT|WARDYN_ALLOW_SHARED_SUBSCRIPTION)$$'; then echo "helm template $$args renders a retired model variable (#549)"; exit 1; fi; \
	done
	@# #378: auth.ssoOnly mirrors validateSSOOnlyPosture's boot refusal at render
	@# time — but a render-time refusal proves the VALUES are consistent, not
	@# that the DAEMON ever learns the posture. Three separate, independently
	@# failing checks on the one complete recipe (issuer + operator allowlist,
	@# no admin token): it must actually render (not just avoid the ADMIN_TOKEN
	@# string because the render died outright), it must carry WARDYN_SSO_ONLY
	@# (deployment.yaml's emission is what makes /healthz's sso_only real), and
	@# it must NOT carry WARDYN_ADMIN_TOKEN — the default render a few lines
	@# above already proves the token DOES render when ssoOnly is unset.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.ssoOnly=true --set secrets.ageKeyFromSecret=true --set env.WARDYN_OIDC_ISSUER=https://issuer.example --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@example.com 2>&1); \
	echo "$$out" | grep -q "kind: Deployment" || { echo "the sso-only recipe (issuer + operator allowlist, no admin token) no longer renders at all: $$out"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_SSO_ONLY" || { echo "auth.ssoOnly=true rendered no WARDYN_SSO_ONLY — the daemon this manifest boots would never learn the posture, so /healthz would report sso_only=false and the boot refusal would never fire"; exit 1; }; \
	echo "$$out" | grep -q "name: WARDYN_ADMIN_TOKEN" && { echo "auth.ssoOnly=true rendered a WARDYN_ADMIN_TOKEN — sso-only asserts SSO is the only way in, and a rendered admin bearer is a second one"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.ssoOnly=true --set secrets.ageKeyFromSecret=true 2>&1 | grep -q "no OIDC issuer is configured" || { echo "chart no longer refuses auth.ssoOnly=true with no OIDC issuer — sso-only with no SSO at all would leave the console with no usable sign-in"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.ssoOnly=true --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_OIDC_ISSUER=https://issuer.example --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@example.com 2>&1 | grep -q "auth.ssoOnly is set together with an admin token" || { echo "chart no longer refuses auth.ssoOnly=true alongside an admin token"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.ssoOnly=true --set secrets.ageKeyFromSecret=true --set env.WARDYN_OIDC_ISSUER=https://issuer.example --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@example.com --set env.WARDYN_USER_DESKTOP=true 2>&1 | grep -q "auth.ssoOnly is set together with WARDYN_USER_DESKTOP" || { echo "chart no longer refuses auth.ssoOnly=true alongside env.WARDYN_USER_DESKTOP — member mode relies on the admin token as a process credential, which sso-only forbids outright"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.ssoOnly=true --set secrets.ageKeyFromSecret=true --set env.WARDYN_OIDC_ISSUER=https://issuer.example --set env.WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST=true 2>&1 | grep -q "auth.ssoOnly is set together with WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST" || { echo "chart no longer refuses auth.ssoOnly=true alongside WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST — that override is exactly the ambiguity sso-only exists to close off"; exit 1; }
	@# A WARDYN_SSO_ONLY=true set straight in env (not auth.ssoOnly) declares the same posture to the
	@# daemon, so it must hit the same refusals — otherwise it renders clean and crash-loops at boot.
	@helm template wardyn ./deploy/helm/wardyn --set env.WARDYN_SSO_ONLY=true --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_OIDC_ISSUER=https://issuer.example --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@example.com 2>&1 | grep -q "WARDYN_SSO_ONLY in env/extraEnv is set together with an admin token" || { echo "chart no longer refuses env.WARDYN_SSO_ONLY=true alongside an admin token — the daemon reads that variable as the sso-only posture and would refuse to boot"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set env.WARDYN_SSO_ONLY=yes --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set env.WARDYN_OIDC_ISSUER=https://issuer.example --set env.WARDYN_OIDC_OPERATOR_EMAILS=a@example.com 2>&1 | grep -q "WARDYN_SSO_ONLY in env/extraEnv is set together with an admin token" || { echo "chart no longer refuses env.WARDYN_SSO_ONLY=yes alongside an admin token — the daemon reads that variable as the sso-only posture and would refuse to boot"; exit 1; }
	@# ── R5 W4-deploy: refusals and invariants added in the 0.7 hardening wave ──
	@# F018/F193: http, ssh and the UI-sandbox gateway are OPERATOR/HUMAN ports, and with
	@# k8s.allowRunsInReleaseNamespace runs land in THIS namespace, so a bare `podSelector: {}`
	@# peer (every pod here) covers every agent pod and proxy sidecar. The peer for these ports
	@# must EXCLUDE wardyn.managed pods; a run's proxy uses the internal TLS port only.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set ssh.enabled=true --set ssh.advertiseHost=h.example --set uiSandbox.enabled=true --set uiSandbox.advertiseURL=https://u.example); \
	for port in http ssh ui; do \
		rule=$$(echo "$$out" | awk -v p="port: $$port" '/^    - from:/{r=""} {r=r"\n"$$0} $$0 ~ p {print r; exit}'); \
		echo "$$rule" | grep -q 'key: wardyn.managed' || { echo "the NetworkPolicy rule granting $$port does not exclude wardyn.managed pods — with k8s.runsNamespace empty (the default) every agent pod and proxy sidecar in this namespace can reach an operator/human port"; exit 1; }; \
		echo "$$rule" | grep -q 'operator: DoesNotExist' || { echo "the $$port rule names wardyn.managed but not DoesNotExist — a matchLabels/Exists selector would ADMIT run pods instead of excluding them"; exit 1; }; \
		echo "$$rule" | grep -q 'podSelector: {}' && { echo "the $$port rule still carries the bare same-namespace podSelector — that peer IS every run pod"; exit 1; } || true; \
	done
	@# ...and the same when the operator supplies their own peer list in the
	@# documented "keep the default peer, add mine" shape (deploy/kind/quickstart.sh,
	@# the chart README): the bare catch-all is rewritten to exclude run pods, every
	@# other peer they wrote is passed through untouched.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set ssh.enabled=true --set ssh.advertiseHost=h.example --set-json 'networkPolicy.ingress.from=[{"podSelector":{}},{"ipBlock":{"cidr":"172.18.0.0/16"}}]'); \
	rule=$$(echo "$$out" | awk '/^    - from:/{r=""} {r=r"\n"$$0} /port: ssh/{print r; exit}'); \
	echo "$$rule" | grep -q 'operator: DoesNotExist' || { echo "an operator-supplied 'podSelector: {}' peer was NOT rewritten on the ssh rule — the documented add-a-peer idiom would hand ssh straight back to every run pod"; exit 1; }; \
	echo "$$rule" | grep -q '172.18.0.0/16' || { echo "the operator's non-podSelector peers were dropped from the ssh rule instead of passed through"; exit 1; }
	@# F189: an env/extraEnv WARDYN_AGE_KEY IS an age-identity source. It used to
	@# be counted by the ephemeral-key check and NOT by the two-sources refusal, so
	@# naming it beside secrets.ageKeySecretRef rendered both and the plaintext
	@# literal won on last-defined-wins — the exact silent ranking that refusal exists to forbid.
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeySecretRef.name=wardyn-age --set-string env.WARDYN_AGE_KEY=AGE-SECRET-KEY-1LITERAL 2>&1 | grep -q "pick exactly one age-identity source" || { echo "chart no longer refuses env.WARDYN_AGE_KEY beside secrets.ageKeySecretRef — both render, and the literal silently wins"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set extraEnv[0].name=WARDYN_AGE_KEY --set extraEnv[0].value=AGE-SECRET-KEY-1LITERAL 2>&1 | grep -q "pick exactly one age-identity source" || { echo "chart no longer refuses an extraEnv WARDYN_AGE_KEY beside secrets.ageKeyFromSecret — extraEnv is the DOCUMENTED secret-bearing door, so a refusal that misses it is one keystroke from bypassed"; exit 1; }
	@# F192: the admin bearer, same shape. A Secret-wired token beside a literal
	@# renders both, and the literal wins — so rotating the Secret changes nothing.
	@helm template wardyn ./deploy/helm/wardyn --set secrets.ageKeyFromSecret=true --set auth.adminToken.secretRef.name=wardyn-auth --set-string env.WARDYN_ADMIN_TOKEN=stale-literal 2>&1 | grep -q "pick exactly one admin-token source" || { echo "chart no longer refuses env.WARDYN_ADMIN_TOKEN beside auth.adminToken.secretRef — the pod would authenticate with the literal while the operator believes the Secret is in effect"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set secrets.ageKeyFromSecret=true --set auth.adminToken.value=inline-demo --set extraEnv[0].name=WARDYN_ADMIN_TOKEN --set extraEnv[0].value=stale-literal 2>&1 | grep -q "pick exactly one admin-token source" || { echo "chart no longer refuses an extraEnv WARDYN_ADMIN_TOKEN beside auth.adminToken.value"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set secrets.ageKeyFromSecret=true --set-string env.WARDYN_ADMIN_TOKEN=only-source >/dev/null 2>&1 || { echo "env.WARDYN_ADMIN_TOKEN ALONE no longer renders — it is a documented escape hatch; the refusal is about naming TWO sources, not about forbidding this one"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn 2>&1 | grep -q "plaintext literal in the pod spec" || { echo "the auth refusal no longer warns that env.WARDYN_ADMIN_TOKEN renders the admin bearer verbatim into the Deployment — the chart was RECOMMENDING a plaintext credential in an object anything with 'get deploy' can read"; exit 1; }
	@# F194: with k8s.runsNamespace empty the k8s-runner Role lands in the
	@# control-plane namespace, where pods/exec + secrets delete + networkpolicies
	@# delete cover every OTHER workload sharing it. RBAC cannot narrow it (run
	@# object names are per-run), so the render has to SAY so where a review or a
	@# GitOps diff sees it.
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true | grep -q "WARNING: k8s.runsNamespace is empty" || { echo "the k8s-runner RBAC no longer warns that an empty k8s.runsNamespace binds pods/exec + secrets delete over the whole control-plane namespace"; exit 1; }
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.runsNamespace=wardyn-runs) || { echo "the dedicated-runsNamespace render no longer renders — the absence check would pass on nothing"; exit 1; }; \
	echo "$$out" | grep -q "WARNING: k8s.runsNamespace is empty" && { echo "the empty-runsNamespace warning renders even with a dedicated runs namespace set — a warning that is always on is a warning nobody reads"; exit 1; } || true
	@# F195: the chart can state a digest pin at all. image.tag=sha256:... rendered
	@# `repo:sha256:...` and a digest in image.repository rendered `repo@sha256:...:0.6.6`
	@# — both unpullable, so the blessed Kubernetes path was the one place in the
	@# repo that could not express the invariant check-image-pins.sh enforces everywhere else.
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set-string image.digest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef | grep -q 'image: "ghcr.io/cjohnstoniv/wardynd@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"' || { echo "image.digest does not render an immutable <repository>@<digest> reference"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set-string image.digest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef --set image.tag=0.7.0 | grep -q 'image: "ghcr.io/cjohnstoniv/wardynd:0.7.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"' || { echo "an explicit image.tag beside image.digest is silently dropped instead of kept as repo:tag@digest — the digest is still what is pulled, so dropping the tag loses the operator's own label for it"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set-string image.digest=0123456789abcdef 2>&1 | grep -q 'must be a full digest beginning with' || { echo "chart no longer refuses an image.digest with no sha256: prefix — it would render repo@0123..., which no kubelet can pull, and the pod ImagePullBackOffs with nothing else to go on"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true | grep -q 'image: "ghcr.io/cjohnstoniv/wardynd:' || { echo "the default (no image.digest) render no longer pins the tag path — image.digest must be additive, byte-identical when unset"; exit 1; }
	@# F194: an empty k8s.runsNamespace puts the k8s-runner Role (pods/exec,
	@# secrets delete, networkpolicies delete) in the CONTROL-PLANE namespace,
	@# where those verbs cover every OTHER workload sharing it. RBAC cannot narrow
	@# it — run object names are derived per-run — so the namespace IS the blast
	@# radius, and the chart refuses rather than shipping it as the quiet default.
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true 2>&1 | grep -q "empty k8s.runsNamespace" || { echo "chart no longer refuses k8s.enabled with an empty k8s.runsNamespace — the k8s-runner Role would silently land in the control-plane namespace, granting pods/exec and secrets delete over every workload that shares it"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn -n wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runsNamespace=wardyn 2>&1 | grep -q "or one equal to the release namespace" || { echo "chart no longer refuses a runs namespace equal to the release namespace without the acknowledgement"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn -n wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true --set k8s.runsNamespace=wardyn | grep -q "WARNING: k8s.runsNamespace is empty or is the release namespace" || { echo "a runs namespace equal to the release namespace, once acknowledged, no longer renders the control-plane warning"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor --set k8s.allowRunsInReleaseNamespace=true >/dev/null 2>&1 || { echo "k8s.allowRunsInReleaseNamespace no longer renders — the refusal has become a wall with no documented way past (a laptop demo, or a namespace wardynd is alone in, is a legitimate answer)"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set k8s.enabled=true --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set serviceAccount.automount=false 2>&1 | grep -q "k8s.enabled requires serviceAccount.automount=true" || { echo "the runsNamespace refusal now pre-empts the automount one — an install that cannot reach the API server at all must be told THAT first, not told about namespace hygiene"; exit 1; }
	@# F197: the DEFAULT render must not carry WARDYN_HA. The daemon's single-instance lock is the control
	@# that still applies when someone kubectl-scales this Deployment behind the chart's back, and a stock
	@# install must not have it lifted.
	@out=$$(helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true) || { echo "the default render no longer renders — the absence check would pass on nothing"; exit 1; }; \
	echo "$$out" | grep -q 'WARDYN_HA' && { echo "the DEFAULT render sets WARDYN_HA — a stock install must keep wardynd's single-instance lock"; exit 1; } || true
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true | grep -A1 'strategy:' | grep -q 'type: Recreate' || { echo "the Deployment is no longer strategy: Recreate — RollingUpdate cannot converge against the runtime single-instance lock (the new pod refuses while the old one holds it, and the old one is not terminated until the new one is Ready), and it also puts two replicas live during every upgrade"; exit 1; }
	@helm template wardyn ./deploy/helm/wardyn --set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true --set replicas=5 2>&1 | grep -q "single-instance advisory lock" || { echo "the replicas>1 refusal no longer names the runtime control as the second half — an operator reading only this message would think the chart is the only thing standing between them and two live replicas"; exit 1; }
	@# COVERAGE, not correctness: a top-level values.yaml key that neither render
	@# sets is a passthrough NO assertion above can see — trustedCA and resources
	@# were exactly that until ci/all-on-values.yaml gained them. Every new key must
	@# land in all-on or be exempted here, on purpose, with its reason.
	@#   nameOverride/fullnameOverride — the assertions above grep the RENDERED name
	@#     `wardyn`; overriding it in all-on would break about ten of them.
	@#   replicas/ha                   — exercised by their own refusal and render cases above
	@#     (`--set replicas=5` is refused; `--set ha.enabled=true --set replicas=2` renders with k8s.enabled=true).
	@#   readinessProbe                — exercised by its own render (`readinessProbe.path=/readyz`).
	@#   basePath                      — exercised by its own render (`--set basePath=/wardyn`).
	@#   service                       — exercised by the two port-collision refusals
	@#     (uiSandbox.port == service.port, ssh.port == service.port).
	@#   pod/containerSecurityContext  — the DEFAULT render is what pins runAsNonRoot
	@#     and readOnlyRootFilesystem; an all-on override would weaken that assertion.
	@#   secretFiles                   — exercised by its own render (#596 block above);
	@#     in all-on it would turn the env-mode DSN/age-key assertions into _FILE ones.
	@#   spire                         — exercised by scripts/test-helm-spire.sh, which renders all-on with it on
	@#     and asserts its refusals; on in all-on, every render would need a SPIRE server address.
	@missing=""; for k in $$(grep -oE '^[a-zA-Z][a-zA-Z0-9]*:' deploy/helm/wardyn/values.yaml | tr -d ':'); do \
		case " nameOverride fullnameOverride replicas ha readinessProbe basePath service podSecurityContext containerSecurityContext secretFiles spire " in *" $$k "*) continue ;; esac; \
		grep -qE "^$$k:" deploy/helm/wardyn/ci/all-on-values.yaml || missing="$$missing $$k"; \
	done; \
	[ -z "$$missing" ] || { echo "values.yaml keys neither helm-lint render exercises:$$missing — add them to deploy/helm/wardyn/ci/all-on-values.yaml, or exempt them in the comment above with the reason"; exit 1; }

# ── kind Helm install-test (CI: ci.yml's helm-install-test job) ─────────────
# helm-lint above only proves the chart RENDERS; this proves an install
# actually CONVERGES to a booting, healthy control plane — not just valid
# YAML. Only the in-cluster kubectl/helm steps live here (repo convention:
# gate logic single-sourced in make); the kind cluster's own create/delete
# lifecycle is the CALLER's job (ci.yml's helm-install-test job, via
# helm/kind-action) — this target only needs a current kubeconfig context
# already pointed at a kind cluster with the target image already
# `kind load docker-image`-ed.
#
# Two install-time overrides below exist ONLY because real validation (a
# live kind install, not just `helm template`) surfaced two gaps helm-lint's
# render-only check cannot see — NEITHER is a chart DEFAULTS change
# (values.yaml itself is untouched):
#   - secrets.ageKeyFromSecret=true: the chart's own default (an ephemeral
#     age identity regenerated every boot) cannot survive ANY pod restart
#     once paired with a real (non-inline) Postgres — boot N encrypts
#     "wardyn-signing-key" under ephemeral key N, boot N+1 generates a
#     brand-new unrelated key and can never decrypt it again ("age decrypt:
#     no identity matched any of the recipients"), so the pod crash-loops
#     forever after its first restart. A stable key riding in the SAME
#     external Secret as the DSN (the chart's own documented mechanism for
#     exactly this case — see values.yaml) fixes it.
#   - (fixed at the image layer, deliberately NOT overridden here): the Go
#     -default-policy default is a RELATIVE path that never resolved from the
#     distroless image's WorkingDir — every default install crash-looped on
#     ENOENT until Dockerfile.wardynd gained
#     ENV WARDYN_DEFAULT_POLICY=/examples/policies/default.json. This target
#     installs WITHOUT a policy override precisely so it keeps proving the
#     default path boots.
#
# Two honest limits of this gate: (1) if the -gen-age-key docker run ever
# fails, the age-key literal degrades to "" (ephemeral identity) and the
# install still passes without proving key persistence; (2) kind's default
# CNI does not enforce NetworkPolicy, so the chart's default-deny NP is
# rendered but never exercised here.
HELM_TEST_NAMESPACE  ?= wardyn-test
HELM_TEST_RELEASE    ?= wardyn-test
HELM_TEST_IMAGE_REPO ?= wardyn/wardynd
HELM_TEST_IMAGE_TAG  ?= kind-test
# HELM_TEST_SET: extra `--set` flags appended to both the real install and its
# dry-run twin below, for a second matrix entry over the SAME loaded image and
# Postgres (T-60, #720) — e.g. `--set secretFiles.enabled=true`, the _FILE
# delivery this variable exists to prove boots exactly like secretKeyRef mode.
# HELM_TEST_ASSERT_NO_SECRETKEYREF=1 additionally asserts the installed
# Deployment carries NO secretKeyRef env at all — the secretFiles entry's own
# reason for existing (env mode renders at least one; #596/#604's whole point
# is that file mode renders none).
HELM_TEST_SET ?=
HELM_TEST_ASSERT_NO_SECRETKEYREF ?=
# The readiness cut (scripts/kind-readiness-db-cut.sh) runs on the default leg only: the legs that pass
# HELM_TEST_SET install the same chart a different way and would repeat it.
HELM_TEST_DB_CUT ?= $(if $(strip $(HELM_TEST_SET)),0,1)

helm-install-test: ## kind: postgres + helm install the loaded image + prove /healthz (needs a kind cluster up, see ci.yml)
	@echo "==> Postgres ($(HELM_TEST_NAMESPACE))"
	kubectl delete namespace $(HELM_TEST_NAMESPACE) --ignore-not-found --wait
	kubectl create namespace $(HELM_TEST_NAMESPACE)
	kubectl -n $(HELM_TEST_NAMESPACE) create secret generic wardyn-postgres-dsn \
		--from-literal=dsn="postgres://wardyn:wardyn@postgres:5432/wardyn?sslmode=disable" \
		--from-literal=age-key="$$(docker run --rm $(HELM_TEST_IMAGE_REPO):$(HELM_TEST_IMAGE_TAG) -gen-age-key)"
	kubectl -n $(HELM_TEST_NAMESPACE) create deployment postgres --image=postgres:16
	kubectl -n $(HELM_TEST_NAMESPACE) set env deployment/postgres POSTGRES_USER=wardyn POSTGRES_PASSWORD=wardyn POSTGRES_DB=wardyn
	kubectl -n $(HELM_TEST_NAMESPACE) expose deployment postgres --port=5432
	kubectl -n $(HELM_TEST_NAMESPACE) rollout status deployment/postgres --timeout=120s
	@echo "==> helm install $(HELM_TEST_RELEASE) (image $(HELM_TEST_IMAGE_REPO):$(HELM_TEST_IMAGE_TAG), already kind-loaded — no registry pull)"
	helm install $(HELM_TEST_RELEASE) ./deploy/helm/wardyn \
		--namespace $(HELM_TEST_NAMESPACE) \
		--set image.repository=$(HELM_TEST_IMAGE_REPO) \
		--set image.tag=$(HELM_TEST_IMAGE_TAG) \
		--set secrets.ageKeyFromSecret=true \
		--set auth.adminToken.value="$$(openssl rand -hex 20)" \
		$(HELM_TEST_SET)
	kubectl -n $(HELM_TEST_NAMESPACE) rollout status deployment/$(HELM_TEST_RELEASE) --timeout=180s || { \
		echo "FAIL: wardynd rollout never converged — pod state + logs follow"; \
		kubectl -n $(HELM_TEST_NAMESPACE) describe pod -l app.kubernetes.io/name=wardyn; \
		kubectl -n $(HELM_TEST_NAMESPACE) logs -l app.kubernetes.io/name=wardyn --tail=100 --all-containers || true; \
		exit 1; \
	}
	@if [ "$(HELM_TEST_ASSERT_NO_SECRETKEYREF)" = "1" ]; then \
		echo "==> asserting the installed Deployment carries no secretKeyRef env"; \
		n=$$(kubectl -n $(HELM_TEST_NAMESPACE) get deployment/$(HELM_TEST_RELEASE) -o yaml | grep -c secretKeyRef); \
		if [ "$$n" != "0" ]; then \
			echo "FAIL: installed Deployment still carries $$n secretKeyRef entr(y/ies) — HELM_TEST_SET=$(HELM_TEST_SET) was supposed to deliver every secret as a file"; \
			exit 1; \
		fi; \
		echo "0 secretKeyRef entries, as expected"; \
	fi
	@echo "==> asserting /healthz through the Service (kubectl port-forward + curl)"
	@set -eu; \
	kubectl -n $(HELM_TEST_NAMESPACE) port-forward svc/$(HELM_TEST_RELEASE) 18080:8080 >/tmp/wardyn-kind-test-portforward.log 2>&1 & \
	pf_pid=$$!; \
	trap 'kill $$pf_pid 2>/dev/null || true' EXIT; \
	ok=0; \
	for i in $$(seq 1 15); do \
		code=$$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:18080/healthz || true); \
		if [ "$$code" = "200" ]; then ok=1; break; fi; \
		sleep 1; \
	done; \
	if [ "$$ok" != "1" ]; then \
		echo "FAIL: /healthz never returned 200 (last code: $$code)"; \
		cat /tmp/wardyn-kind-test-portforward.log; \
		exit 1; \
	fi; \
	echo "/healthz OK (200) via kubectl port-forward -> Service -> Pod"
	@if [ "$(HELM_TEST_DB_CUT)" = "1" ]; then ./scripts/kind-readiness-db-cut.sh "$(HELM_TEST_NAMESPACE)" "$(HELM_TEST_RELEASE)"; fi
	@echo "==> server-side dry-run of the optional objects (Ingress + default-policy ConfigMap): helm-lint is grep-over-render, this is the one lane that hands them to a real API server's schema validation"
	@manifest=$$(mktemp) || exit 1; \
	trap 'rm -f "$$manifest"' EXIT; \
	helm template $(HELM_TEST_RELEASE) ./deploy/helm/wardyn \
		--namespace $(HELM_TEST_NAMESPACE) \
		--set image.repository=$(HELM_TEST_IMAGE_REPO) \
		--set image.tag=$(HELM_TEST_IMAGE_TAG) \
		--set secrets.ageKeyFromSecret=true \
		--set auth.adminToken.value=dry-run-only \
		--set ingress.enabled=true --set 'ingress.hosts[0].host=wardyn.example.test' \
		--set-file defaultPolicy=examples/policies/demo.json \
		$(HELM_TEST_SET) >"$$manifest" || exit $$?; \
	./scripts/check-helm-schema.sh "$$manifest" "$(HELM_TEST_NAMESPACE)"
	@echo "==> teardown"
	helm uninstall $(HELM_TEST_RELEASE) --namespace $(HELM_TEST_NAMESPACE)
	kubectl delete namespace $(HELM_TEST_NAMESPACE) --wait=false

# ── kind quickstart (the k8s "one command to a real install" path) ──────────
# What helm-install-test above proves in CI, an operator can run on their own
# box: build wardynd/proxy/one agent image, stand up a throwaway kind cluster
# with a NetworkPolicy-enforcing CNI, helm install with the k8s runner
# substrate ON, and print a URL + token. Both targets are thin on purpose —
# the cluster name, the ports and every install flag live in ONE place
# (deploy/kind/quickstart.sh), so `kind-down` can never drift from what
# `kind-quickstart` created.
kind-quickstart: ## kind: build + throwaway cluster + helm install, k8s runner on (prints URL + token)
	deploy/kind/quickstart.sh

kind-down: ## Delete the kind-quickstart cluster
	deploy/kind/quickstart.sh --down

# ── the multi-user (SSO) overlay on top of that cluster ─────────────────────
# Dex + two static principals + the fake AWS endpoints, so the admin/member
# split and the AWS SSO login are exercisable without an IdP or an AWS tenant.
# Thin for the same reason as the pair above: everything lives in
# deploy/kind/sso/overlay.sh, so `kind-sso-down` can never drift from
# `kind-sso`. Neither target creates or deletes a CLUSTER — that is kind-down's
# job, and this box may hold other clusters.
kind-sso: ## kind: add the multi-user SSO overlay (Dex + fake AWS endpoints) to the quickstart cluster
	deploy/kind/sso/overlay.sh

kind-sso-down: ## Remove the SSO overlay (the kind-quickstart cluster stays)
	deploy/kind/sso/overlay.sh --down

# Validate the compose files parse (does NOT need a running daemon).
# Both invocations, since scripts/ci-run.sh runs the base + the CI overlay together.
# The overlay interpolates ${WARDYN_CI_TOOLS_DIR:?...}; a dummy value is enough to
# parse (compose does not stat the bind-mount source at `config` time).
compose-config: ## Validate the compose files parse (no daemon needed)
	@echo "Validating docker-compose config..."
	docker compose -f $(COMPOSE_FILE) config >/dev/null
	WARDYN_CI_TOOLS_DIR=/tmp docker compose -f $(COMPOSE_FILE) -f deploy/compose/docker-compose.ci.yaml config >/dev/null
	WARDYN_VAULT_ADDR=https://vault.example:8200 WARDYN_VAULT_TOKEN_DIR=/tmp docker compose -f $(COMPOSE_FILE) -f deploy/compose/docker-compose.vault.yaml config >/dev/null
	WARDYN_VAULT_ADDR=https://vault.example:8200 WARDYN_VAULT_TOKEN_DIR=/tmp docker compose -f $(COMPOSE_FILE) -f deploy/compose/docker-compose.transit.yaml config >/dev/null
	@# The desktop entrypoint too: it `include:`s the base file, and an include
	@# that collides with the imported stack only fails when Compose RESOLVES it —
	@# which no daemon-free gate did before, so it broke in CI first (0.6.1).
	docker compose --env-file deploy/desktop/wardyn.env.example -f deploy/desktop/docker-compose.yaml config >/dev/null
	@# The OIDC client id is forwarded, and stays "wardyn" (Dex's) when unset.
	docker compose --env-file /dev/null -f $(COMPOSE_FILE) config | grep -q 'WARDYN_OIDC_CLIENT_ID: wardyn$$' || { echo "compose no longer defaults WARDYN_OIDC_CLIENT_ID to wardyn"; exit 1; }
	WARDYN_OIDC_CLIENT_ID=app-1 docker compose --env-file /dev/null -f $(COMPOSE_FILE) config | grep -q 'WARDYN_OIDC_CLIENT_ID: app-1$$' || { echo "compose does not forward WARDYN_OIDC_CLIENT_ID: an IdP other than Dex gets client_id=wardyn"; exit 1; }
	@# A removed WARDYN_MEMBER_* name left in an m' envelope must still reach wardynd, whose boot
	@# refusal (refuseRemovedEnv) is the only thing that stops a dropped deny list from widening
	@# the writable set; compose forwards only the names its environment: list spells out.
	@envf=$$(mktemp); \
	sed -E -e 's/^WARDYN_USER_DESKTOP=/WARDYN_MEMBER_MODE=/' -e 's/^WARDYN_USER_(WORKSPACE_ROOTS|WORKSPACE_ROOTS_MAP|WRITABLE_ROOTS|WRITABLE_DENY)=/WARDYN_MEMBER_\1=/' deploy/desktop/wardyn.env.m-prime.example > "$$envf"; \
	grep -q '^WARDYN_MEMBER_WRITABLE_DENY=/' "$$envf" || { rm -f "$$envf"; echo "compose: the m-prime envelope no longer sets WARDYN_USER_WRITABLE_DENY, so the leftover-name check below proves nothing"; exit 1; }; \
	out=$$(env -u WARDYN_USER_DESKTOP -u WARDYN_USER_WORKSPACE_ROOTS -u WARDYN_USER_WORKSPACE_ROOTS_MAP -u WARDYN_USER_WRITABLE_ROOTS -u WARDYN_USER_WRITABLE_DENY docker compose --env-file "$$envf" -f deploy/desktop/docker-compose.yaml config 2>&1); rm -f "$$envf"; \
	for k in WARDYN_MEMBER_MODE WARDYN_MEMBER_WORKSPACE_ROOTS WARDYN_MEMBER_WRITABLE_ROOTS WARDYN_MEMBER_WRITABLE_DENY; do \
		echo "$$out" | grep -E "^ *$$k: " | grep -qv ': ""$$' || { echo "compose: a leftover $$k in an envelope does not reach wardynd, so its boot refusal never sees it"; exit 1; }; \
	done
	@# R5 F022: the SSO callback must FOLLOW the published port and honour an
	@# explicit override, or `WARDYN_UP_PORT=8090 --profile sso` sends the browser
	@# to a port nothing serves and the documented WARDYN_OIDC_REDIRECT_URL is inert.
	@WARDYN_UP_PORT=8090 docker compose -f $(COMPOSE_FILE) config \
	  | grep -q 'WARDYN_OIDC_REDIRECT_URL: http://localhost:8090/auth/callback' \
	  || { echo "compose: WARDYN_OIDC_REDIRECT_URL does not follow WARDYN_UP_PORT"; exit 1; }
	@WARDYN_OIDC_REDIRECT_URL=https://sso.corp.example/auth/callback docker compose -f $(COMPOSE_FILE) config \
	  | grep -q 'WARDYN_OIDC_REDIRECT_URL: https://sso.corp.example/auth/callback' \
	  || { echo "compose: WARDYN_OIDC_REDIRECT_URL is inert (no \$${VAR:-default} passthrough)"; exit 1; }
	@# #2152: an unset WARDYN_OIDC_EMAIL_DOMAINS keeps the demo's wardyn.local, but an explicit empty
	@# value must clear it (`:-` swallowed the empty value, so no compose deployment could switch the gate off).
	@docker compose -f $(COMPOSE_FILE) config | grep -q 'WARDYN_OIDC_EMAIL_DOMAINS: wardyn.local' \
	  || { echo "compose: an unset WARDYN_OIDC_EMAIL_DOMAINS no longer defaults to wardyn.local"; exit 1; }
	@WARDYN_OIDC_EMAIL_DOMAINS= docker compose -f $(COMPOSE_FILE) config | grep -q 'WARDYN_OIDC_EMAIL_DOMAINS: ""' \
	  || { echo "compose: an explicitly empty WARDYN_OIDC_EMAIL_DOMAINS is replaced by the default (use \$${VAR-default}, not \$${VAR:-default})"; exit 1; }
	@# #549/#672: neither compose entrypoint renders a retired model variable.
	@for render in "-f $(COMPOSE_FILE)" "--env-file deploy/desktop/wardyn.env.example -f deploy/desktop/docker-compose.yaml"; do \
		out=$$(docker compose $$render config) || { echo "compose: docker compose $$render config failed"; exit 1; }; \
		if echo "$$out" | grep -qE '^ *(WARDYN_(ANTHROPIC|OPENAI|BEDROCK)_[A-Z_]+|WARDYN_AGENT_ANTHROPIC_MODEL|WARDYN_SUBSCRIPTION_INJECT|WARDYN_ALLOW_SHARED_SUBSCRIPTION):'; then \
			echo "compose: docker compose $$render config renders a retired model variable — wardynd refuses to boot on one set to a real value (#549)"; exit 1; fi; \
	done

# DCO sign-off: every commit, merges included, in DCO_RANGE carries a
# Signed-off-by. See DCO_ALLOW_GITHUB_MERGES for the one exemption.
# CI passes the PR range (BASE..HEAD); default is origin/main..HEAD for local use.
#
# git parses trailers itself (%(trailers:...) since 2.13), so there is no
# hand-rolled regex and no `git log -1` fork per commit. `separator=` is
# load-bearing: without it each trailer value is terminated by a line feed, which
# would emit a phantom blank record per commit. valueonly + the key filter also
# means a "Signed-off-by:" typed mid-body no longer counts — only a real trailer.
# The awk shape assertion is the other half: DCO is a claim about an identifiable
# human, so a present-but-shapeless trailer (`Signed-off-by: nobody`) must fail
# exactly like a missing one. `.+ <.+@.+>` is the whole contract — name, space,
# angle-bracketed address with an @ — and it also covers the empty case.
DCO_RANGE ?= origin/main..HEAD
# 1 only where GitHub itself makes merge commits (push, merge_group): its
# "Merge pull request" commits (committer GitHub <noreply@github.com>, 2+
# parents) carry no Signed-off-by. They carry GitHub's web-flow signature, so the
# exemption also wants that key id (%GK, which git prints from the signature
# even when the key is not in the keyring): setting GIT_COMMITTER_EMAIL alone no
# longer forges it. The key id is not a verification, since a copied signature
# block names the same key; branch protection is what keeps a forged merge off
# main. A missing gpg leaves %GK empty and fails the exemption closed. PR ranges
# end at the PR head instead and never pass this flag — every commit in a PR's
# own range, merges included, must carry Signed-off-by, even a GitHub-committed
# one (e.g. from "Update branch") landed on the branch itself (#1070).
DCO_ALLOW_GITHUB_MERGES ?= 0
# DCO_EXEMPT names commits that carry no Signed-off-by and are accepted as they are: history already pushed, which
# a rewrite and force push would be the only other fix for. Each line is a full commit id, then its reason; `#`
# starts a comment. A new commit is signed, never added here.
DCO_EXEMPT ?= $(dir $(abspath $(firstword $(MAKEFILE_LIST))))scripts/dco-exempt.txt
dco: ## Every commit in DCO_RANGE (merges included) carries a Signed-off-by trailer
	@echo "Checking DCO sign-off (Signed-off-by) over: $(DCO_RANGE)..."
	@signoffs=$$(git log $(DCO_RANGE) --format='%H%x09%P%x09%ce%x09%GK%x09%(trailers:key=Signed-off-by,valueonly,separator=%x2C)') \
	  || { echo "ERROR: git log failed for DCO_RANGE=$(DCO_RANGE) (bad/unreachable range) — failing closed"; exit 1; }; \
	bad=$$(printf '%s\n' "$$signoffs" | awk -F'\t' -v gh=$(DCO_ALLOW_GITHUB_MERGES) -v exf="$(DCO_EXEMPT)" \
	  'BEGIN { while ((getline l < exf) > 0) { split(l, x, /[ \t]/); if (length(x[1]) == 40 && x[1] ~ /^[0-9a-f]+$$/) skip[x[1]] = 1 } } \
	  $$1=="" {next} ($$1 in skip) {next} gh==1 && split($$2,p," ")>1 && $$3=="noreply@github.com" && $$4=="B5690EEEBB952194" {next} $$5 !~ /.+ <.+@.+>/ {print $$1}') \
	  || { echo "ERROR: the dco check's awk failed — failing closed"; exit 1; }; \
	[ -z "$$bad" ] || { echo "ERROR: commit(s) lack a well-formed 'Signed-off-by: Name <email>' trailer:"; echo "$$bad"; echo "Add it with: git commit --signoff (or git commit -s)"; exit 1; }; \
	echo "All commits carry Signed-off-by. DCO check passed."

# Fail closed on a copyleft license in a SHIPPED (prod) UI dependency.
npm-license: ## Every shipped (prod) UI dependency licence must be on the shared allowlist
	@echo "Checking UI production dependency licences against licenses/ALLOWED-LICENSES.txt..."
	./scripts/check-ui-licenses.sh --self-test
	./scripts/check-ui-licenses.sh

# The npm half of govulncheck: every Go dep was blocked on advisories at merge
# while the browser-delivered bundle had no CVE gate at all (dependabot opens
# PRs, it never fails a build). --prod scopes it to what actually ships, so
# vitest/playwright/puppeteer devDependency noise never gates a merge. Resolves
# straight from ui/pnpm-lock.yaml — no node_modules needed, hence no install.
# Deliberately NO --ignore-registry-errors: a registry blip must fail red, not
# silently pass (security invariant 5, fail-closed).
#
# NOTHING is suppressed: this gate runs against the real advisory set. The last
# suppression (GHSA-qwww-vcr4-c8h2, react-router "RSC Mode CSRF Bypass") is gone
# — it was carried on the belief that only the 7.x -> 8.x major fixed it, which
# was never true of the 7.x line: the advisory patches at BOTH 7.18.2 and 8.3.0,
# and we take 7.18.2. Read a GHSA's full patched-version list before suppressing;
# a stale "no patch exists" note outlives the release that refutes it.
# A future ignore goes in ui/package.json's pnpm.auditConfig.ignoreGhsas (pnpm's
# native mechanism) with its reason here — per-id, never per-package, so a
# different advisory on the same package still fails the gate.
npm-audit: ## Fail closed on a high/critical advisory in a SHIPPED (prod) UI dependency
	@echo "Auditing UI production dependencies for advisories (high+)..."
	cd ui && pnpm audit --prod --audit-level=high

# --prod above is deliberately blind to dev-only advisories, and ui/package.json's
# pnpm.overrides pins several of them FORWARD (brace-expansion, browserslist,
# undici, dompurify) — a pin is an exact version, not a floor,
# so once a newer GHSA lands below a pinned version the override is itself what
# holds the tree on the vulnerable release, and --prod never sees it (F065: two
# overrides rotted below the patched floor, six high advisories, npm-audit green
# throughout). This target is intentionally NOT wired into `ci` — dev-dep noise
# still never gates a merge — but .github/workflows/ci.yml's `ui` job runs it
# directly, on every push/PR, as a continue-on-error watcher step (R4-E2E-B3):
# non-blocking, but the drift now surfaces in the log instead of rotting silently.
#
# The overrides cannot reach the copies of dompurify and katex compiled INTO
# mermaid's browser bundle (#1924), which mermaid-cli loads into Chromium.
# Checked 2026-10-18: mermaid 11.17.2 and 12.2.0 both embed DOMPurify 3.4.12;
# KaTeX is 0.16.47 and 0.18.11. A clean audit does not prove those are patched.
npm-audit-dev: ## Non-blocking: full (dev+prod) advisory scan, to catch a pinned-forward override rotting stale
	@echo "Auditing ALL UI dependencies (including dev) for advisories (high+)..."
	cd ui && pnpm audit --audit-level=high

# ── daemon-free merge gate ───────────────────────────────────────────────────
# green `make ci` != CI is green. This runs the merge-gating checks
# that need NO Docker daemon and NO live service — it deliberately EXCLUDES
# test-conformance-docker, every WARDYN_TEST_DOCKER e2e lane, the Postgres suite
# (test-report-pg), and the Playwright UI e2e (ui-e2e). CI
# remains the authority; use this locally to catch most failures before pushing.
#
# Each target runs in its own sub-make so its elapsed time can be printed, and
# the table is printed on failure too. No two of these share a prerequisite, so
# nothing runs twice. The cost: `make -j ci` runs them one at a time, and
# `make -k ci` stops at the first failing target.
# build-docker/build-k8s dropped: cover-check's test-report-docker/test-report-k8s
# already compile (and run) those tag sets, so a bare `go build` of the same
# tag set here was a compile with no test coverage riding along. test-race
# dropped too: it is now an alias for cover-check (see its target), and listing
# both here would run the same three test-report suites twice.
CI_TARGETS := build tidy-check lint test-scripts cover-check staticcheck govulncheck license-headers licenses notices gitleaks helm-lint compose-config dco diagrams npm-license npm-audit ui-typecheck ui-test ui test-conformance-stub
ci: ## Daemon-free merge gate: every CI check that needs no daemon or service
	@t0=$$(date +%s); times=""; \
	for t in $(CI_TARGETS); do \
	  s=$$(date +%s); $(MAKE) --no-print-directory $$t; rc=$$?; \
	  times="$$times$$(printf '%6ss  %s' $$(($$(date +%s) - s)) $$t)|"; \
	  if [ $$rc -ne 0 ]; then \
	    printf '\nmake ci: elapsed per target (stopped at %s)\n' "$$t"; printf '%s' "$$times" | tr '|' '\n'; exit $$rc; \
	  fi; \
	done; \
	printf '\nmake ci: elapsed per target\n'; printf '%s' "$$times" | tr '|' '\n'; \
	printf '%6ss  total\n' $$(($$(date +%s) - t0))
	@echo ""
	@echo "make ci PASSED (daemon-free merge gate). NOT covered here:"
	@echo "  test-conformance-docker, the WARDYN_TEST_DOCKER e2e lanes, the"
	@echo "  Postgres suite (test-report-pg), and the Playwright UI e2e (ui-e2e) —"
	@echo "  confirm CI is green before merging."

candidate-preflight: ## Release-candidate preflight: lint, whole-tree guards, changed-package + Postgres tests, vitest (BASE=<ref>)
	./scripts/lane-preflight.sh --candidate

ui: ## Build the embedded web UI
	@echo "Building embedded web UI..."
	cd ui && pnpm install --frozen-lockfile && pnpm build
	@# The e2e text-read seam (window.__wardynTerm) must never ship in the production bundle.
	@! grep -rq __wardynTerm ui/dist || { echo "ui/dist carries the e2e-only __wardynTerm seam"; exit 1; }

ui-typecheck: ## Typecheck the web UI (tsc --noEmit) and prove the live/demo/screenshots spec files LOAD
	@echo "Typechecking web UI (tsc --noEmit)..."
	cd ui && pnpm install --frozen-lockfile && pnpm typecheck
	@# tsc never evaluates an import, so a live spec that imports a constant from a
	@# module reaching a stylesheet (AttachTerminal -> xterm.css) typechecks green and
	@# then dies under Playwright's Node loader with "No tests found" — on a cluster
	@# somebody spent ten minutes standing up (0.7.5's first walk). --list loads every
	@# spec file without a browser, a live cluster, WARDYN_TEST_K8S or WARDYN_DEMO, in
	@# seconds — cheap enough to do it for all three off-chromium projects.
	@echo "Loading the live walk's spec files (playwright --list)..."
	cd ui && pnpm exec playwright test --project=walk --list >/dev/null
	@echo "Loading the demo recording's spec files (playwright --list)..."
	cd ui && pnpm exec playwright test --project=demo --list >/dev/null
	@echo "Loading the screenshots' spec files (playwright --list)..."
	cd ui && pnpm exec playwright test --project=screenshots --list >/dev/null

ui-test: ## Web UI vitest unit/component tests + coverage
	@echo "Running web UI unit/component tests (vitest + coverage)..."
	cd ui && pnpm install --frozen-lockfile && pnpm test:coverage --maxWorkers=4

# Playwright UI e2e against a seeded none-runner backend. Each spec runs against a
# FRESHLY SEEDED backend (deterministic isolation). Requires Docker (Postgres) and
# the Playwright chromium browser (`cd ui && pnpm exec playwright install chromium`).
test-e2e-ui: ## Playwright UI e2e vs a seeded backend (needs Docker + chromium)
	@echo "Running Playwright UI e2e (fresh seed per spec)..."
	cd ui && pnpm install --frozen-lockfile
	rm -f test/reports/e2e/flaky.tsv
	WARDYN_E2E_ALLOW_ALL_SKIPPED="$${WARDYN_E2E_ALLOW_ALL_SKIPPED:-} governance-changes" ./scripts/run-ui-e2e.sh

# regenerates docs/img UI screenshots; run after visible UI changes and commit the diff.
screenshots: ## Regenerate docs/img UI screenshots (run after visible UI changes)
	./scripts/screenshots.sh

# Re-shoots the demo video: virgin host -> make setup -> the funnel -> a real
# governed run -> the audit trail. DESTRUCTIVE (wipes the compose stack first).
# Needs a Windows ffmpeg (winget.exe install Gyan.FFmpeg) and a Claude subscription token
# at ~/.wardyn-demo-token. Beat sheet + re-shoot notes: docs/DEMO-SCRIPT.md.
record-demo: ## Record the demo video (DESTRUCTIVE: resets the stack; ARGS: --no-reset, --no-record)
	./scripts/record-demo.sh $(ARGS)

# ONE front door: asks containerized (default, recommended — the compose stack) vs
# host (advanced escape hatch — wardynd runs as you on this machine). Enter /
# headless = containerized; a packaged one-command multi-user (team)
# setup does not exist, but admin/member RBAC + SSO shipped in v0.5 — see
# docs/OPERATIONS.md §Multi-user and deploy/compose/README.md for the admin's recipe,
# or docs/USERS.md if you're joining a deployment someone else runs. A failed image
# pull (offline host, a mirror with no pnpm) falls back to building from this checkout
# automatically — WARDYN_BUILD_LOCAL=1 forces that path; see
# docs/adoption/make-setup-requires-ui-stage-on-pnpm-less-mirror.md.
# In host mode a terminal PROMPTS for each credential it can import (SCM); a
# headless run (no TTY) skips them unless WARDYN_IMPORT_SCM=1 / WARDYN_FORCE_RESET=1
# are set. Model access is never imported: connect it under Settings -> Model
# providers. Scripts that must not prompt at all pick the mode up front with
# WARDYN_SETUP_MODE=local|container.
setup: ## One-command Wardyn: containerized (default) or host; builds, ups, opens the UI
	@echo "Wardyn setup — asks containerized (default) vs host, then launches + opens the UI..."
	./scripts/setup.sh

# Stop the background host-mode wardynd started by `make setup`.
# (Team/compose mode is stopped with `make compose-down`.)
stop-host: ## Stop the host-mode wardynd started by make setup (pidfile under ~/.wardyn)
	@./scripts/stop-host.sh "$(CURDIR)" $(STOP_HOST_PID)

# Deliberate clean slate: `make compose-down` KEEPS the named volumes (runs +
# append-only audit + recordings survive by design); `make reset` wipes them and
# re-runs setup, so you land on an EMPTY Runs list.
reset: ## Clean slate: wipe local volumes (runs + audit + recordings) then setup
	@echo "Resetting local Wardyn (wipes volumes: runs + audit + recordings, then re-up)..."
	./scripts/up.sh reset

# FULL undo across BOTH modes: stops the host daemon, removes the compose stack
# + volumes, the stray wardyn-internal network, wardyn-test-pg, and the
# ~/.wardyn install files (allowlist — staged Claude creds included; the rest of
# ~/.wardyn is preserved). Keeps the age key (.env) and built images unless
# ARGS='--purge-env' / '--purge-images'; ARGS='--dry-run' only audits what would
# go. Leaves the box clean — no re-up.
reset-all: ## FULL undo: host daemon + compose + ~/.wardyn files (ARGS: --dry-run, --purge-*)
	./scripts/up.sh reset-all $(ARGS)

doctor: ## Read-only preflight — creates/changes nothing (docker, ports, confinement classes, WSL/Windows)
	./scripts/up.sh doctor

dev-pg: ## Start/ensure the dockerized dev/e2e Postgres (wardyn-test-pg :55432)
	./scripts/up.sh pg

compose-build: ## Build compose images (wardynd -tags docker + proxy)
	@echo "Building compose images..."
	docker compose -f $(COMPOSE_FILE) build
	docker compose -f $(COMPOSE_FILE) --profile build-only build proxy-image

runnerd-image: ## Build the wardyn-runnerd image (deploy/compose/Dockerfile.runnerd); stamps the revision label scripts/gpl-source-offer.sh reads for its pre-publication note
	docker build $(DOCKER_BUILD_ARGS) -f deploy/compose/Dockerfile.runnerd -t wardyn/wardyn-runnerd:local .

compose-up: ## Start the docker-compose stack (postgres + dex + wardynd)
	@echo "Starting docker-compose stack..."
	docker compose -f $(COMPOSE_FILE) up -d postgres dex wardynd

compose-down: ## Stop the docker-compose stack
	@echo "Stopping docker-compose stack..."
	docker compose -f $(COMPOSE_FILE) down

demo: ## End-to-end compose demo (build, up, run, audit)
	@echo "Running the Wardyn compose demo..."
	./scripts/demo.sh

# Walks every major governance feature against a compose stack. ARGS defaults to
# '--up' so it brings its own stack up; override for a stack that is already
# running (ARGS=''), a single section (ARGS='--section 3'), or ARGS='--keep'.
test-drive: ## Guided governance test-drive (ARGS defaults to --up: brings the stack up)
	@echo "Running the Wardyn governance test-drive (brings the stack up; override with ARGS=...)..."
	./scripts/test-drive.sh $(if $(ARGS),$(ARGS),--up)

# Every place a build actually lands: bin/ (scripts/setup.sh and the e2e scripts
# build there with an explicit -o; `make build` is `go build ./...`, which writes
# no executables at all), .e2e-bin/ (the e2e scripts) and .local-bin/ (stale —
# nothing writes it anymore), ui/dist, and the repo-root binaries a bare `go build ./cmd/<name>`
# drops. That root list is DERIVED from cmd/ — the directory names ARE the binary
# names — so it can never drift from the package set again: the hand-typed list it
# replaced named 6 of the 10 and left ~74 MB of stale root binaries behind,
# precisely the state where a re-run of setup uses old code.
clean: ## Remove built binaries, the e2e/local bin dirs and the UI bundle
	@echo "Cleaning built binaries and generated output..."
	rm -rf bin .e2e-bin .local-bin ui/dist $(patsubst cmd/%/,%,$(wildcard cmd/*/))

# Validate every fenced mermaid diagram in the public docs: parses/renders via
# mermaid-cli and each load-bearing label still exists at its cited source.
diagrams: ## Validate the mermaid diagrams in the public docs (syntax + label-truth)
	./scripts/check-diagrams.sh

# Check SPDX license headers on source files (or apply with: make license-headers ARGS=fix).
license-headers: ## Check SPDX headers on source files; ARGS=fix to apply them
	./scripts/license-headers.sh $(if $(filter fix,$(ARGS)),--fix)

# THIRD-PARTY-NOTICES.md + licenses/texts/ must match what regeneration produces.
# This is what discharges the MIT/BSD/ISC/OFL notice-retention duty on the binaries
# and images we distribute, and it is also the gate that stops a new dependency
# entering unreviewed: a new dep produces new UNTRACKED licence text, the check goes
# red, and the dependency's full licence lands in the PR diff for CODEOWNERS review.
notices: ## Verify THIRD-PARTY-NOTICES.md is current; ARGS=fix to regenerate
	./scripts/third-party-notices.sh $(if $(filter fix,$(ARGS)),--fix,--check)
