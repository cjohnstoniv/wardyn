// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// envDocRoots are the non-test Go trees whose WARDYN_* reads must stay in sync
// with docs/ENV.md. Every WARDYN_* literal read here has to be documented, and
// every documented WARDYN_* row has to have a reader here (or be allowlisted as
// test-only). Together these two directions cover the full var surface.
//
// "pkg" joined cmd/internal here in #202: the client library under pkg/client
// reads no WARDYN_* var today, but a name added there without this line would
// have no forward check at all, silently, the same gap deploy/images/**,
// install.sh and scripts/ci-run.sh had until TestEnvDoc_OperatorScriptsVarsAreDocumented
// below closed it for the shell side.
var envDocRoots = []string{"cmd", "internal", "pkg"}

// envDocAllow lists test-scaffolding / harness / negative-control vars: not
// operator config, so intentionally not in the registry tables. They are read
// only from _test.go (or documented purely as test-only), so they are excluded
// from BOTH parity directions. Keep in sync with ENV.md's "Test / internal-only"
// section.
var envDocAllow = map[string]bool{
	"WARDYN_TEST_BOOL": true, "WARDYN_TEST_DUR": true, "WARDYN_TEST_STR": true,
	"WARDYN_TEST_PG": true, "WARDYN_REQUIRE_TMUX": true, "WARDYN_TEST_DOCKER": true, "WARDYN_TEST_CACHE_REPO": true,
	"WARDYN_TEST_VAULT": true, "WARDYN_TEST_VAULT_TOKEN_FILE": true, "WARDYN_TEST_VAULT_K8S_JWT_FILE": true,
	"WARDYN_TEST_AZURE_KV":    true,
	"WARDYN_TEST_AWS_KMS_KEY": true,
	"WARDYN_TEST_FIPS_CHILD":  true, "WARDYN_TEST_TOOLS_DIR": true, "WARDYN_ENVBUILD_TEST_FLOAT": true,
	// internal/db's nested-acquire guard, read by db.Connect only inside a test binary.
	"WARDYN_TEST_POOL_GUARD":   true,
	// Read by nothing since the recorder takes no run token; the CLI still withholds the name from wardyn-runnerd.
	"WARDYN_RUN_TOKEN":         true,
	"WARDYN_ENVBUILD_TEST_INT": true, "WARDYN_FAKE_MARKER": true, "WARDYN_NEGCTL": true,
	// internal/testfloor.Marker: the skip-floor probe sentinel scripts/test-report.sh
	// greps from `go test -json` log output — never read via os.Getenv, so it is
	// scaffolding, not operator configuration.
	"WARDYN_FLOOR_PROBE":    true,
	"WARDYN_E2E_BASE_URL":   true,
	"WARDYN_E2E_REAL_MODEL": true, "WARDYN_E2E_TASKS_DIR": true,
	"WARDYN_E2E_WORK_ROOT": true,
	// k8s conformance suite gating (test/conformance/conformance_k8s_test.go): a
	// .go file under test/, which is outside BOTH envDocRoots (cmd/, internal/
	// only — the forward ratchet never walks it) AND envDocE2EShellFiles below
	// (a curated .sh list, and this is a .go file besides) — so unlike the
	// shell-only block that follows, this pair's presence in ENV.md is
	// asserted by hand, not enforced by any ratchet. Keep it in sync manually
	// until something scans test/*.go too.
	"WARDYN_TEST_K8S": true, "WARDYN_TEST_K8S_AGENT_IMAGE": true,
	// Same situation, one file over: the agent image whose BOOT egress
	// test/conformance/boot_egress_docker_test.go measures. The FORWARD ratchet
	// never walks test/, but the REVERSE one reads every ENV.md row, so without
	// this entry a documented var reads as a stale row.
	"WARDYN_TEST_AGENT_IMAGE": true,
	// Same situation again: the strongest-confinement-class gate
	// test/conformance/conformance_docker_test.go and test/e2e/live/live_test.go
	// both read (#702's nightly gvisor-cc2-live leg).
	"WARDYN_TEST_REQUIRE_CLASS": true,
	// The Playwright e2e backend's two listen addresses (scripts/e2e-backend.sh):
	// the console's and the UI-sandbox gateway's, which must differ. Shell-only,
	// so — unlike the pair above — TestEnvDoc_E2EShellVarsAreDocumented DOES
	// enforce these stay documented; test scaffolding rather than operator
	// config is why they are allowlisted rather than in the registry proper.
	"WARDYN_E2E_ADDR": true, "WARDYN_E2E_UI_ADDR": true,
	// #469: wardynd's internal TLS listener, and how many concurrent lanes
	// run-ui-e2e.sh's default invocation runs — same shell-only situation as
	// the pair above.
	"WARDYN_E2E_INTERNAL_ADDR": true, "WARDYN_E2E_LANES": true,
	// run-ui-e2e.sh's i/n split of the default invocation across runners
	// (ci.yml's two ui-e2e shards) — shell-only like the lanes knob above.
	"WARDYN_E2E_SHARD": true,
	// the REST of the e2e backend's shell-only knobs (e2e-backend.sh,
	// run-ui-e2e.sh, screenshots.sh, test/e2e/e2e.sh) — none read by Go, so
	// TestEnvDoc_E2EShellVarsAreDocumented below is what actually enforces these
	// stay documented in ENV.md's Test/internal-only table; ten of the eleven
	// were in neither place until this landed.
	"WARDYN_E2E_DSN": true, "WARDYN_E2E_PG_HOSTPORT": true,
	"WARDYN_E2E_PG_CONTAINER": true, "WARDYN_E2E_PG_DBNAME": true,
	"WARDYN_E2E_TOKEN": true, "WARDYN_E2E_AGE_KEY": true,
	"WARDYN_E2E_SKIP_BUILD": true, "WARDYN_E2E_NO_UI_BUILD": true,
	"WARDYN_E2E_TMUX": true, "WARDYN_E2E_TMUX_BUILD": true,
	"WARDYN_E2E_KEEP": true, "WARDYN_E2E_NO_BUILD": true,
	"WARDYN_E2E_ANTHROPIC_KEY": true, "WARDYN_E2E_CC_IMAGE": true,
	// run-ui-e2e.sh's allowlist for a spec allowed to skip its whole
	// file, and screenshots.sh's own self-set gate for docs.spec.ts.
	"WARDYN_E2E_ALLOW_ALL_SKIPPED": true, "WARDYN_SCREENSHOTS": true,
	// scripts/lib/common.sh's log() prefix, set by each e2e script that sources it.
	"WARDYN_LOG_TAG": true,
	// 0.7.4: run-ui-e2e.sh's LIVE mode — the external base URL that points the
	// `walk` Playwright project (ui/e2e/walk/) at a real cluster instead of the
	// hermetic backend. Shell-only, so the E2E-shell ratchet below is what keeps
	// its ENV.md row honest.
	"WARDYN_E2E_WALK_BASE_URL": true,
	// #1154: run-ui-e2e.sh's base-path mode (the backend behind a reverse proxy
	// at a sub-path). Shell-only, so the E2E-shell ratchet keeps its row honest.
	"WARDYN_E2E_BASE_PATH": true, "WARDYN_E2E_PROXY_ADDR": true,
	// The live-local harness (internal/testlive, ui/playwright.live-local.config.ts;
	// docs/LIVE-TESTS.md): opt-in suites against a real tenant, never CI or
	// operator config. Documented in ENV.md's "Live-local harness" table.
	"WARDYN_LIVE_ENTRA": true, "WARDYN_LIVE_ADO": true, "WARDYN_LIVE_BEDROCK": true,
	"WARDYN_LIVE_AWS_SSO": true, "WARDYN_LIVE_BASE_URL": true, "WARDYN_LIVE_IDENTITIES_FILE": true,
	"WARDYN_LIVE_ADO_ORG": true, "WARDYN_LIVE_ADO_PROJECT": true, "WARDYN_LIVE_ADO_REPO": true,
	"WARDYN_LIVE_ADO_SPACED_PROJECT": true, "WARDYN_LIVE_ADO_SPACED_REPO": true,
	"WARDYN_LIVE_ADO_WRITE": true, "WARDYN_LIVE_ADO_PAT_PROBE": true, "WARDYN_LIVE_ADO_PAT_PROBE_SCOPE": true, "WARDYN_LIVE_ADO_PAT_PROBE_PAT_SCOPE": true,
	"WARDYN_LIVE_ADO_PAT_PROBE_TENANT_ID": true, "WARDYN_LIVE_ADO_PAT_PROBE_CLIENT_ID": true,
	"WARDYN_LIVE_AWS_SSO_START_URL": true, "WARDYN_LIVE_AWS_SSO_REGION": true,
	"WARDYN_LIVE_AWS_SSO_TOKEN_FILE": true, "WARDYN_LIVE_BEDROCK_ACCOUNT_ID": true,
	"WARDYN_LIVE_BEDROCK_ROLE_NAME": true, "WARDYN_LIVE_BEDROCK_REGION": true,
	"WARDYN_LIVE_BEDROCK_MODEL": true, "WARDYN_LIVE_BEDROCK_MAX_CALLS": true,
}

// envDocShellOnly lists vars read ONLY by deploy/compose/docker-compose.yaml and
// the operator scripts, never by Go. They are real operator configuration (so
// they belong in ENV.md's "Compose / scripts" section), but the reverse ratchet
// below would flag them as stale rows since no Go file reads them. Keep in sync
// with that section.
var envDocShellOnly = map[string]bool{
	"WARDYN_NS": true, "WARDYN_UP_PORT": true, "WARDYN_PG_PORT": true, "WARDYN_DEX_PORT": true,
	"WARDYN_PG_PASSWORD": true,
	"WARDYN_CI_PROJECT":  true, "WARDYN_REGISTRY_PORT": true, "WARDYN_SSH_PORT": true,
	// The compose host-port mapping for the UI-sandbox gateway — WARDYN_SSH_PORT's
	// sibling, and a mapping only: what enables the gateway is
	// WARDYN_UI_SANDBOX_LISTEN, which Go does read.
	"WARDYN_UI_SANDBOX_PORT": true,
	// The harnesses image hands each agent of a background run with several its own
	// prep mark (deploy/images/common/agent-run-set); set and read by shell only.
	"WARDYN_TASK_PREPPED": true,
	// The image's own agent-run sets it for --idle and --revive (deploy/images/*/agent-run), and
	// agent-run-lib.sh reads it: Go only greps for the text, to see that an image's agent-run and library carry it.
	"WARDYN_JAVA_BUILDER": true,
	// The service supervisor's state-file path (deploy/images/common/agent-run-lib.sh
	// service_state): a seam for scripts/test-service-supervisor.sh only. wardynd
	// reads the default path over exec and never sets or reads this var.
	"WARDYN_SERVICE_STATE_FILE": true,
	// The repository clones' state-file path (deploy/images/common/agent-run-lib.sh
	// _clone_state_write): a seam for scripts/test-clone-state.sh only. wardynd
	// reads the default path and never sets or reads this var.
	"WARDYN_CLONE_STATE_FILE": true,
	// The store-mode and Transit compose overlays' host directory holding the
	// Vault token (deploy/compose/docker-compose.{vault,transit}.yaml); Go reads
	// the mounted file.
	"WARDYN_VAULT_TOKEN_DIR": true,
	// UI build stage + its cross-compile targets: read by scripts/up.sh and
	// interpolated by docker-compose.yaml into build args, never by Go.
	"WARDYN_UI_STAGE": true, "WARDYN_HOST_GOOS": true, "WARDYN_HOST_GOARCH": true,
	// Forces scripts/up.sh to build every image from the working tree instead of
	// pulling the published ones. An installer-time decision, so no Go reads it.
	"WARDYN_BUILD_LOCAL": true,
	// The compose wardynd service's own image tag, so a job on a shared daemon
	// can build its own instead of racing another job's write to the mutable
	// :local tag (scripts/run-e2e-ssh.sh, run-e2e-ui-sandbox.sh). Its sibling
	// WARDYN_PROXY_IMAGE is NOT here: Go reads that one (-proxy-image).
	"WARDYN_WARDYND_IMAGE": true,
	// Compose/runner plumbing and the `make setup` installer: read by
	// docker-compose.yaml, scripts/setup.sh, scripts/up.sh and scripts/ci-run.sh,
	// never by Go. Documented in ENV.md's "Compose / scripts" + "Setup / operator
	// scripts" sections.
	"WARDYN_CI_TOOLS_DIR": true, "WARDYN_DOCKER_SOCK": true, "WARDYN_WORKSPACES_ROOT": true,
	// The compose-side, SINGULAR sibling of WARDYN_USER_DRIVE_HOST_ROOTS (which
	// Go does read): docker-compose.yaml binds this one host tree read-only at
	// the same path inside the wardynd container so the drive ceiling's
	// EvalSymlinks can run there. A mount mapping, never a ceiling — nothing in
	// Go reads it, by design.
	"WARDYN_USER_DRIVE_HOST_ROOT": true,
	// WARDYN_STAGE_CLAUDE is deliberately NOT here any more: it had an ENV.md
	// row, an exemption on this list, and no reader ANYWHERE — not in Go, not in
	// a script — so the exemption was the only thing keeping a dead row green,
	// while this list's own stated predicate ("read by compose/the operator
	// scripts") was false for it. The row is gone with it. If the knob is ever
	// implemented in scripts/setup.sh's staging branch (the sibling of the
	// WARDYN_IMPORT_AWS / WARDYN_IMPORT_SCM gates), document it and re-add it.
	"WARDYN_SETUP_MODE": true,
	"WARDYN_IMPORT_SCM": true, "WARDYN_FORCE_RESET": true,
	"WARDYN_DEFAULT_POLICY_AUTO": true,
	// The rest of the operator knobs install.sh + scripts/*.sh actually read.
	// Real configuration, documented in ENV.md's "Setup / operator scripts
	// (shell-only)" table, with no Go reader by design.
	"WARDYN_FORCE_STOP_HOST": true, "WARDYN_UP_NO_BROWSER": true,
	"WARDYN_SETUP_RUNNER_DISK_GB": true, "WARDYN_SETUP_RUNNER_LIMITS": true,
	"WARDYN_UP_SKIP_RUN_IMAGES": true, "WARDYN_SCM_SSH_HOSTS": true,
	"WARDYN_GEN_DEPLOY_KEY": true, "WARDYN_DEPLOY_KEY_HOST": true,
	// install.sh's own four: the one-line installer's version pin, its target
	// directory, the loopback port it publishes, and its answer to the closing
	// offer to build the Claude Code image.
	"WARDYN_VERSION": true, "WARDYN_HOME": true, "WARDYN_PORT": true,
	"WARDYN_BUILD_CLAUDE_IMAGE": true,
	// The desktop tier's MDM-managed directory: docker-compose.yaml bind-mounts
	// it read-only at /etc/wardyn and wardyn-desktop.sh exports it. Go never reads
	// it; it reads the POLICY FILE at the path inside that mount (WARDYN_DEFAULT_POLICY)
	// as a separate var.
	"WARDYN_MANAGED_DIR": true,
	// The desktop-tier installer's own image override — read only by
	// deploy/desktop/install.sh (`-gen-age-key`), never by Go. Documented in
	// ENV.md's "Setup / operator scripts" section.
	"WARDYN_INSTALL_IMAGE": true,
	// E-04: the kind quickstart / kind SSO walk's own knobs — read only by
	// deploy/kind/quickstart.sh, scripts/kind-sso-walk.sh and
	// deploy/kind/sso/overlay.sh, never by Go. Documented in ENV.md's "kind
	// quickstart / kind SSO walk" table.
	"WARDYN_QUICKSTART_CLUSTER": true, "WARDYN_QUICKSTART_HTTP_PORT": true,
	"WARDYN_QUICKSTART_SSH_PORT": true, "WARDYN_KIND_SSO_SERVICE_CIDR": true,
	"WARDYN_KIND_SSO_REBUILD": true, "WARDYN_KIND_SSO_DEX_PORT": true,
	"WARDYN_KIND_SSO_EVIDENCE": true, "WARDYN_KIND_SSO_ADMIN_TOKEN": true,
	"WARDYN_KIND_SSO_SEEN_PORT": true, "WARDYN_WALK_SEEN_URL": true,
	"WARDYN_KIND_SSO_NODE":      true,
	"WARDYN_KIND_SSO_TOKEN_TTL": true, "WARDYN_KIND_SSO_ROLE_CRED_TTL": true, "WARDYN_KIND_SSO_PROXY_INJECT": true,
	"WARDYN_KIND_SSO_SKIP_REAUTH_HOLD": true, "WARDYN_KIND_SSO_LEG": true,
	// The walk's throwaway local registry for a cold aws-sso image pull (#891) —
	// scripts/kind-sso-walk.sh only.
	"WARDYN_KIND_SSO_REGISTRY": true, "WARDYN_KIND_SSO_REGISTRY_PORT": true,
	// scripts/compose-sso-roles.sh's inputs (the compose SSO role walk), read
	// only by that script and ui/e2e/walk/sso-roles.spec.ts.
	"WARDYN_TEST_SSO_ROLES": true, "WARDYN_ROLES_WARDYND_IMAGE": true,
	"WARDYN_ROLES_PROXY_IMAGE": true, "WARDYN_ROLES_EVIDENCE": true,
	"WARDYN_KIND_SSO_PROFILE": true, "WARDYN_QUICKSTART_IMAGE_TAG": true,
	// The walk's own EXPORTS to ui/e2e/walk/sso-member.spec.ts and
	// ui/e2e/walk/sso-member-recovery.spec.ts (process.env, never Go) — outputs
	// of the walk, not operator inputs.
	"WARDYN_WALK_ADMIN_TOKEN": true, "WARDYN_WALK_FAKE_URL": true, "WARDYN_WALK_FAKE_CA": true,
	"WARDYN_WALK_PIN_ACCOUNT": true, "WARDYN_WALK_PIN_ROLE": true,
	"WARDYN_WALK_SSO_START_URL": true, "WARDYN_WALK_SSO_REGION": true,
	// #548: the walk's bedrock_sso model provider's model ARN and address.
	"WARDYN_WALK_BEDROCK_MODEL": true, "WARDYN_WALK_BEDROCK_BASE_URL": true,
	// 0.7.5: the cluster coordinates the recovery spec's cold-start case taints
	// the node and reads a pod phase with. Passed rather than guessed, so a
	// renamed cluster reds that case instead of making its 90 s hold vacuous.
	"WARDYN_WALK_KUBE_CONTEXT": true, "WARDYN_WALK_KUBE_NAMESPACE": true,
	"WARDYN_WALK_KUBE_NODE": true,
	// #285: the walk's two poll-ceiling overrides. Real operator inputs (unlike
	// the exports just above), but read only by ui/e2e/walk/helpers.ts
	// (process.env) and set only by scripts/kind-sso-walk.sh — never by Go.
	"WARDYN_WALK_SANDBOX_UP_MS": true, "WARDYN_WALK_LOGIN_DONE_MS": true,
	// The chart render ui/e2e/walk/sso-roles.spec.ts runs on, set per leg by
	// the walk — another walk output, read only via process.env.
	"WARDYN_WALK_ROLES_RENDER": true,
	// #202: docs/ENV.md's "Agent image scripts" table — deploy/images/** shell
	// constants and internal (never-exported) bash state, none read by Go.
	"WARDYN_AWS_SSO_LOGIN_COMMAND": true, "WARDYN_AWS_SSO_NOT_A_CODING_AGENT": true,
	"WARDYN_AWS_SSO_SELFRAN": true, "WARDYN_AWS_SSO_SELFRUN_BANNER": true,
	"WARDYN_AWS_SSO_SELFRUN_DONE": true, "WARDYN_AWS_SSO_SELFRUN_FAILED": true,
	"WARDYN_AWS_SSO_SELFRUN_PREP_STUCK": true, "WARDYN_CODEX_BIN_URL": true, "WARDYN_AGENT_ARCH": true,
	"WARDYN_CODEX_BIN_SHA256": true, "WARDYN_IDLE_PID": true,
	"WARDYN_NOVNC_GEOMETRY": true, "WARDYN_UI_PORT": true, "WARDYN_REC_WRAP": true,
	"WARDYN_SESSION_START": true, "WARDYN_SSH_AGENT_DIR": true,
	"WARDYN_WALK_ADO_MEMBER_EMAIL": true, "WARDYN_WALK_ADO_PROXY_URL": true,
}

var wardynVarLit = regexp.MustCompile(`WARDYN_[A-Z0-9_]+`)

// readVars returns every WARDYN_* string literal read in non-test .go under the
// envDocRoots — the full read surface the docs must cover.
//
// Two forms: a plain Go string literal ("WARDYN_X"), and the shell
// interpolation form (${WARDYN_X) a heredoc-emitting script embeds inside a Go
// raw string — WARDYN_KATA_VERSION (cmd/wardyn/setup.go's Kata install
// script) was invisible to the quoted-only form and undocumented in ENV.md
// with nothing to catch it. Deliberately NOT the bare wardynVarLit: run
// unscoped over these trees it also matches a var name split across a
// wrapped comment line and a dynamic-prefix concatenation literal
// ("WARDYN_ANTHROPIC_" + suffix), neither of which is a var to document.
//
// A third form, WARDYN_X= on a non-comment line, is an assignment emitted
// inside a format string (cmd/wardyn-runnerd/setup_host.go writes
// WARDYN_RUNNER_STATE_DIR into the unit's env file that way). The runner's
// deploy templates (deploy/runner/*.service, *.plist) are
// scanned for every WARDYN_ name they carry, since they exist to set them.
func readVars(t *testing.T, root string) map[string]bool { return scanVars(t, root, false) }

// readerVars is the reverse ratchet's view: only what reads a variable. A "WARDYN_X=" assignment
// written into a unit's env file and a name a deploy template merely carries set a variable; they
// read nothing, so a documented variable that only they mention has lost its reader.
func readerVars(t *testing.T, root string) map[string]bool { return scanVars(t, root, true) }

var (
	litAll     = regexp.MustCompile(`"(WARDYN_[A-Z0-9_]+)"|\$\{(WARDYN_[A-Z0-9_]+)[:}]|(WARDYN_[A-Z0-9_]+)=`)
	litReaders = regexp.MustCompile(`"(WARDYN_[A-Z0-9_]+)"|\$\{(WARDYN_[A-Z0-9_]+)[:}]`)
)

// lineVars returns the WARDYN_* names one source line counts for. A Go comment line counts for
// nothing, and in readers mode neither does a shell comment line inside an embedded script.
func lineVars(line string, readersOnly bool) []string {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "//") || (readersOnly && strings.HasPrefix(trimmed, "#")) {
		return nil
	}
	lit := litAll
	if readersOnly {
		lit = litReaders
	}
	var names []string
	for _, m := range lit.FindAllStringSubmatch(line, -1) {
		names = append(names, strings.Join(m[1:], ""))
	}
	return names
}

func scanVars(t *testing.T, root string, readersOnly bool) map[string]bool {
	t.Helper()
	seen := map[string]bool{}
	add := func(name string) {
		// A trailing "_" is a prefix (refuseRetiredModelEnv's "WARDYN_BEDROCK_")
		// or a template placeholder (WARDYN_ORG_URL__), not a variable to document.
		if !strings.HasSuffix(name, "_") {
			seen[name] = true
		}
	}
	for _, sub := range envDocRoots {
		err := filepath.WalkDir(filepath.Join(root, sub), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, line := range strings.Split(string(b), "\n") {
				for _, name := range lineVars(line, readersOnly) {
					add(name)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", sub, err)
		}
	}
	for _, glob := range []string{"*.service", "*.plist"} {
		files, err := filepath.Glob(filepath.Join(root, "deploy", "runner", glob))
		if err != nil || len(files) == 0 {
			t.Fatalf("deploy/runner/%s matched no file (err %v) — the runner's templates moved", glob, err)
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range templateVars(string(b), readersOnly) {
				add(name)
			}
		}
	}
	return seen
}

// templateVars is the WARDYN_* names a deploy/runner template names: every one for the forward
// ratchet, only the ones it expands (${WARDYN_X}) for the reverse ratchet's readers.
func templateVars(text string, readersOnly bool) []string {
	if !readersOnly {
		return wardynVarLit.FindAllString(text, -1)
	}
	var out []string
	for _, line := range strings.Split(text, "\n") {
		out = append(out, lineVars(line, true)...)
	}
	return out
}

// TestEnvDoc_ReaderScanCountsRunnerTemplateExpansions pins that a variable only a runner template
// expands (a unit's ExecStart) is a reader, while one it merely mentions in a comment is not.
func TestEnvDoc_ReaderScanCountsRunnerTemplateExpansions(t *testing.T) {
	unit := "# WARDYN_RUNNER_MENTIONED is only named here\nExecStart=__WARDYN_RUNNERD__ serve --state-dir ${WARDYN_RUNNER_STATE_DIR}\n"
	if got := templateVars(unit, true); !reflect.DeepEqual(got, []string{"WARDYN_RUNNER_STATE_DIR"}) {
		t.Errorf("readers in the unit = %v, want only WARDYN_RUNNER_STATE_DIR", got)
	}
	if got := templateVars(unit, false); !slices.Contains(got, "WARDYN_RUNNER_MENTIONED") {
		t.Errorf("the forward scan lost a name the unit mentions: %v", got)
	}
}

// TestEnvDoc_ReaderScanCountsOnlyReads pins what the reverse ratchet counts as a reader: a Go
// string literal and a real shell expansion do; a WARDYN_X= assignment (a dead writer) and a
// comment, Go or shell, do not. The forward ratchet still sees the assignment.
func TestEnvDoc_ReaderScanCountsOnlyReads(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		readers    []string
		all        []string
	}{
		{"go literal", `	v := os.Getenv("WARDYN_LIVE")`, []string{"WARDYN_LIVE"}, []string{"WARDYN_LIVE"}},
		{"real expansion feeding a flag", `exec runner --org "${WARDYN_ORG_URL:-}"`, []string{"WARDYN_ORG_URL"}, []string{"WARDYN_ORG_URL"}},
		{"dead writer", `	env += "WARDYN_DEAD=1\n"`, nil, []string{"WARDYN_DEAD"}},
		{"go comment", `	// reads ${WARDYN_COMMENTED} and "WARDYN_COMMENTED"`, nil, nil},
		{"shell comment", `# set ${WARDYN_COMMENTED} first`, nil, []string{"WARDYN_COMMENTED"}},
	} {
		if got := lineVars(tc.line, true); !reflect.DeepEqual(got, tc.readers) {
			t.Errorf("%s: readers of %q = %v, want %v", tc.name, tc.line, got, tc.readers)
		}
		if got := lineVars(tc.line, false); !reflect.DeepEqual(got, tc.all) {
			t.Errorf("%s: names on %q = %v, want %v", tc.name, tc.line, got, tc.all)
		}
	}
}

// documentedVars tokenizes docs/ENV.md into the exact WARDYN_* names it names.
// The regex is greedy, so WARDYN_GROUNDTRUTH_TOKEN_FILE yields exactly that one
// token and NOT its prefix WARDYN_GROUNDTRUTH_TOKEN — which is the whole point:
// both ratchets must compare whole names, never substrings.
func documentedVars(docText string) map[string]bool {
	documented := map[string]bool{}
	for _, m := range wardynVarLit.FindAllString(docText, -1) {
		documented[m] = true
	}
	return documented
}

// envDocForwardMissing is the forward ratchet's decision, split out from the
// test so a fixture doc can exercise it. Returns the Go-read vars docs/ENV.md
// does not name, sorted.
//
// Compare against the tokenized name set the reverse ratchet builds, not
// strings.Contains over the whole document: under a substring match any var
// that is a strict prefix of another documented var passes with its own row
// deleted — the secret WARDYN_GROUNDTRUTH_TOKEN, for one, is absorbed by
// WARDYN_GROUNDTRUTH_TOKEN_FILE.
func envDocForwardMissing(read map[string]bool, docText string) []string {
	documented := documentedVars(docText)
	var missing []string
	for v := range read {
		if envDocAllow[v] {
			continue
		}
		if !documented[v] {
			missing = append(missing, v)
		}
	}
	sort.Strings(missing)
	return missing
}

// TestEnvDoc_ForwardEveryReadIsDocumented ratchets one direction: every WARDYN_*
// literal read in non-test Go under cmd/ + internal/ must appear in docs/ENV.md
// (or the test-only allowlist). Adds a new env var without documenting it → fail.
func TestEnvDoc_ForwardEveryReadIsDocumented(t *testing.T) {
	root := repoRoot(t)
	for _, v := range envDocForwardMissing(readVars(t, root), readEnvDoc(t, root)) {
		t.Errorf("%s is read in non-test Go but undocumented in docs/ENV.md (add it there, or to envDocAllow if it is test-only)", v)
	}
}

// TestEnvDoc_ForwardRejectsPrefixAbsorbedRow is the counterfactual the forward
// ratchet could not make: delete the ONE docs/ENV.md row for a Go-read var that
// is a strict prefix of another documented var, and the ratchet must notice.
// WARDYN_GROUNDTRUTH_TOKEN (read by cmd/wardyn-tetragon-ingest) is the live
// example — it is a host-sensor bearer token, so an undocumented one is exactly
// the row an operator must not lose silently.
func TestEnvDoc_ForwardRejectsPrefixAbsorbedRow(t *testing.T) {
	const absorbed = "WARDYN_GROUNDTRUTH_TOKEN"
	root := repoRoot(t)
	read := readVars(t, root)
	if !read[absorbed] {
		t.Fatalf("%s is no longer read in non-test Go — repoint this counterfactual at another prefix-absorbed var", absorbed)
	}

	// Drop only that var's own row(s); the WARDYN_GROUNDTRUTH_TOKEN_FILE row
	// that would absorb it under a substring match stays, which is what makes
	// this a counterfactual.
	var kept []string
	dropped := 0
	for _, line := range strings.Split(readEnvDoc(t, root), "\n") {
		if strings.HasPrefix(line, "| `"+absorbed+"`") {
			dropped++
			continue
		}
		kept = append(kept, line)
	}
	if dropped == 0 {
		t.Fatalf("no docs/ENV.md row starts with | `%s` — the fixture no longer removes anything", absorbed)
	}
	fixture := strings.Join(kept, "\n")
	if !strings.Contains(fixture, absorbed) {
		t.Fatalf("fixture no longer contains %s as a substring, so it cannot prove the substring check was the bug", absorbed)
	}

	missing := envDocForwardMissing(read, fixture)
	found := false
	for _, v := range missing {
		if v == absorbed {
			found = true
		}
	}
	if !found {
		t.Errorf("forward ratchet passed docs/ENV.md with %s's row deleted (missing=%v) — it is matching substrings, not documented names: %s is still present inside %s_FILE", absorbed, missing, absorbed, absorbed)
	}
}

// flagVarRE matches boot_flags.go's flag-registration call sites: the CLI
// flag name and the WARDYN_* env var it also reads, in that order — the
// first two string-literal args every flagBool/flagEnv/flagDuration/
// flagIntEnv call leads with (internal/cliutil's FlagBool/FlagEnv/
// FlagDuration/FlagIntEnv all take (name, env, def, usage string)).
var flagVarRE = regexp.MustCompile(`\bflag(?:Bool|Env|Duration|IntEnv)\(\s*"([a-z0-9-]+)",\s*"(WARDYN_[A-Z0-9_]+)"`)

// envDocRowFor returns the docs/ENV.md table-row line for a given WARDYN_*
// var, or "" if there is none. Matches on "| `WARDYN_X`" (closing backtick
// immediately after the name), the same anchor documentedVars's tokenizer
// relies on to avoid a prefix-absorbed false match (WARDYN_X vs WARDYN_X_FILE).
func envDocRowFor(v string, docLines []string) string {
	prefix := "| `" + v + "`"
	for _, l := range docLines {
		if strings.HasPrefix(strings.TrimSpace(l), prefix) {
			return l
		}
	}
	return ""
}

// TestEnvDoc_RowsNameTheirFlag pins that every docs/ENV.md row for a
// flag-backed var names its flag, so no row can drop it silently. Derives
// every (flag, WARDYN_X) pair boot_flags.go actually registers and requires
// that var's docs/ENV.md row to contain the flag literal — skipping a row that
// says "No flag" (a var read once at boot with no CLI surface is a real shape,
// not an omission) and a var with no row at all
// (TestEnvDoc_ForwardEveryReadIsDocumented's job, not this test's).
func TestEnvDoc_RowsNameTheirFlag(t *testing.T) {
	root := repoRoot(t)
	src, err := os.ReadFile(filepath.Join(root, "cmd", "wardynd", "boot_flags.go"))
	if err != nil {
		t.Fatalf("read cmd/wardynd/boot_flags.go: %v", err)
	}
	pairs := flagVarRE.FindAllStringSubmatch(string(src), -1)
	if len(pairs) == 0 {
		t.Fatal("parsed 0 (flag, WARDYN_*) pairs out of boot_flags.go — the parse regressed or the flag helpers were renamed")
	}
	docLines := strings.Split(readEnvDoc(t, root), "\n")
	for _, p := range pairs {
		flagName, envVar := p[1], p[2]
		row := envDocRowFor(envVar, docLines)
		if row == "" || strings.Contains(row, "No flag") {
			continue
		}
		if !strings.Contains(row, "-"+flagName) {
			t.Errorf("docs/ENV.md's %s row does not name its flag (`-%s`, cmd/wardynd/boot_flags.go) — add \"(flag `-%s`)\" or \"No flag\" if that citation is wrong",
				envVar, flagName, flagName)
		}
	}
}

// envDocRetired lists WARDYN_* names a rename or merge removed from the read
// surface entirely, where the replacement's own docs/ENV.md row still spells
// the OLD name for cross-reference (so an operator who remembers it can find
// where it went) — unlike envDocAllow, these are not test-only and have no
// reader anywhere, in test Go or otherwise. Keep in sync with docs/ENV.md's
// "Renamed in 0.8" table and its "Removed in 0.9" list.
var envDocRetired = map[string]bool{
	// #203: folded into WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS's {app,pat} scope.
	"WARDYN_GIT_PAT_BROKER_ENFORCE_BRANCH_NS": true,
	// #203: renamed (docs/ENV.md's "Renamed in 0.8" table names the new spelling).
	"WARDYN_ALLOW_PLAINTEXT":        true,
	"WARDYN_ALLOW_PLAINTEXT_LISTEN": true,
	"WARDYN_PROXY_URL_OVERRIDE":     true,
	// #549: the retired model variables, documented as "boot refuses" in
	// docs/ENV.md. refuseRetiredModelEnv reads them by prefix; the three it
	// names in full are ordinary literals already.
	"WARDYN_ANTHROPIC_BASE_URL": true, "WARDYN_ANTHROPIC_GATEWAY_HEADER": true, "WARDYN_ANTHROPIC_GATEWAY_FORMAT": true,
	"WARDYN_OPENAI_BASE_URL": true, "WARDYN_OPENAI_GATEWAY_HEADER": true, "WARDYN_OPENAI_GATEWAY_FORMAT": true,
	"WARDYN_BEDROCK_REGION": true, "WARDYN_BEDROCK_MODEL": true, "WARDYN_BEDROCK_BASE_URL": true,
	"WARDYN_BEDROCK_AWS_PROFILE": true, "WARDYN_BEDROCK_AWS_SSO_REGION": true, "WARDYN_BEDROCK_AWS_DIR": true,
	// 0.9: the WARDYN_MEMBER_* aliases of the WARDYN_USER_* names, removed. docs/ENV.md's
	// "Removed in 0.9" list names them so an operator can find where each went.
	"WARDYN_MEMBER_MODE": true, "WARDYN_MEMBER_WORKSPACE_ROOTS": true, "WARDYN_MEMBER_WORKSPACE_ROOTS_MAP": true,
	"WARDYN_MEMBER_WRITABLE_ROOTS": true, "WARDYN_MEMBER_WRITABLE_DENY": true, "WARDYN_ALLOW_MEMBER_ENV_SECRET": true,
}

// TestEnvDoc_ReverseEveryRowHasReader ratchets the other direction: every
// WARDYN_* row in docs/ENV.md must still have a live reader in the tree.
// Deleting the last reader of a var but leaving its row → fail. Prevents doc rot
// (stale rows that outlive the code that read them).
func TestEnvDoc_ReverseEveryRowHasReader(t *testing.T) {
	root := repoRoot(t)
	docText := readEnvDoc(t, root)
	seen := readerVars(t, root)

	documented := documentedVars(docText)
	for v := range documented {
		if envDocAllow[v] {
			continue // documented purely as test-only; read only from _test.go
		}
		if envDocShellOnly[v] {
			continue // compose/scripts config; no Go reader by design
		}
		if envDocRetired[v] {
			continue // renamed/merged away; kept as a cross-reference only
		}
		if !seen[v] {
			t.Errorf("%s has a docs/ENV.md row but no reader in non-test Go under %v — delete the stale row (or add it to envDocAllow if it is test-only, or envDocShellOnly if compose/scripts read it)", v, envDocRoots)
		}
	}
}

// envDocE2EShellFiles are the Playwright-e2e-backend shell scripts whose
// WARDYN_E2E_* reads must also stay documented. readVars above walks
// only non-test .go under envDocRoots, so a var read EXCLUSIVELY by one of
// these scripts (WARDYN_E2E_PG_HOSTPORT chief among them: the one var an
// operator must set to run the UI e2e gate on a shared box) was invisible to
// both TestEnvDoc_Forward* and TestEnvDoc_ReverseEveryRowHasReader no matter
// how load-bearing it was — eleven of them were undocumented, ten of those
// eleven with nothing anywhere that would ever have caught it.
//
// Deliberately a curated FILE list, not a recursive scripts/+test/ walk: the
// rest of scripts/ (the demo-recording and ci-run harnesses chief among them)
// reads dozens of its own WARDYN_* vars that are real, but out of scope for
// this guard and not audited here — documenting those is separate work with its
// own review, not a side effect of closing this gap.
var envDocE2EShellFiles = []string{
	"scripts/e2e-backend.sh",
	"scripts/run-ui-e2e.sh",
	"scripts/screenshots.sh",
	"test/e2e/e2e.sh",
	"scripts/kind-sso-walk.sh",
	"deploy/kind/sso/overlay.sh",
	"scripts/lib/kind-sso-walk-ado.sh",
}

// readE2EShellVars returns every WARDYN_* token found in envDocE2EShellFiles.
// Same broad literal-scan approach as readVars (any WARDYN_* string, not just
// a confirmed `${VAR}` expansion) — a name that merely appears in a script's
// Usage/comment block still deserves a row.
func readE2EShellVars(t *testing.T, root string) map[string]bool {
	t.Helper()
	seen := map[string]bool{}
	for _, f := range envDocE2EShellFiles {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for _, m := range wardynVarLit.FindAllString(string(b), -1) {
			seen[m] = true
		}
	}
	return seen
}

// TestEnvDoc_E2EShellVarsAreDocumented is the forward ratchet's shell-side
// half for the Playwright e2e backend specifically: every WARDYN_* token read
// by envDocE2EShellFiles must appear as a literal token somewhere in
// docs/ENV.md. A new WARDYN_E2E_* var with no doc row fails here instead of
// drifting silently.
//
// This passes on the doc row alone, never on `envDocAllow[v] ||
// envDocShellOnly[v]`: the WARDYN_E2E_* vars are in envDocAllow, so an
// allowlist pass would mean a deleted row could never turn it red.
// envDocAllow/envDocShellOnly stay the gate for the other two ratchets above
// (which reason about Go readers, a question those maps genuinely answer);
// this one reasons about shell scripts, where the only question is "does
// docs/ENV.md say this name anywhere", so the check is that condition alone.
func TestEnvDoc_E2EShellVarsAreDocumented(t *testing.T) {
	root := repoRoot(t)
	documented := documentedVars(readEnvDoc(t, root))
	for v := range readE2EShellVars(t, root) {
		if documented[v] {
			continue
		}
		t.Errorf("%s is read by one of %v but does not appear anywhere in docs/ENV.md — add a row (or a prose mention) for it", v, envDocE2EShellFiles)
	}
}

// envDocOperatorScriptFiles + envDocOperatorScriptDirs are the shell/Dockerfile
// surfaces #202 brought under the forward ratchet, beyond envDocRoots (Go) and
// envDocE2EShellFiles (the Playwright e2e backend): install.sh, scripts/ci-run.sh,
// and every file under deploy/images/** — the corp-image authoring surface
// (Dockerfiles plus the agent-run scripts they bake in). Before this landed,
// 13 WARDYN_* names read here were undocumented anywhere and 11 more
// (WARDYN_CI_*) were documented only in docs/CI.md, which no ratchet read —
// both equally invisible to a name that stopped being read, or started being
// read, under deploy/images/.
var envDocOperatorScriptFiles = []string{
	"install.sh",
	"scripts/ci-run.sh",
}

// envDocOperatorScriptDirs are walked recursively — every regular file
// (Dockerfile, shell script, or otherwise), since deploy/images/** names
// appear in both kinds.
var envDocOperatorScriptDirs = []string{"deploy/images"}

// readOperatorScriptVars returns every WARDYN_* token found across
// envDocOperatorScriptFiles and envDocOperatorScriptDirs.
func readOperatorScriptVars(t *testing.T, root string) map[string]bool {
	t.Helper()
	seen := map[string]bool{}
	for _, f := range envDocOperatorScriptFiles {
		for _, m := range wardynVarLit.FindAllString(readRepo(t, filepath.Join(root, f)), -1) {
			seen[m] = true
		}
	}
	for _, d := range envDocOperatorScriptDirs {
		err := filepath.WalkDir(filepath.Join(root, d), func(path string, de os.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range wardynVarLit.FindAllString(string(b), -1) {
				seen[m] = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", d, err)
		}
	}
	return seen
}

// TestEnvDoc_OperatorScriptsVarsAreDocumented is the forward ratchet's third
// shell-side leg (#202): every WARDYN_* token read by install.sh,
// scripts/ci-run.sh or anything under deploy/images/** must appear as a
// literal token in docs/ENV.md, docs/CI.md OR docs/REPO-CI.md (the image-build knobs
// moved there with this repository's own CI notes) — scripts/ci-run.sh's own
// WARDYN_CI_* knobs are the CI doc's registry already (docs/ENV.md's "Setup /
// operator scripts" table points there rather than duplicating it), so this
// test reads both files rather than forcing a second copy of that table.
func TestEnvDoc_OperatorScriptsVarsAreDocumented(t *testing.T) {
	root := repoRoot(t)
	documented := documentedVars(readEnvDoc(t, root) + "\n" + readRepo(t, filepath.Join(root, "docs", "CI.md")) + "\n" + readRepo(t, filepath.Join(root, "docs", "REPO-CI.md")))
	for v := range readOperatorScriptVars(t, root) {
		if documented[v] {
			continue
		}
		t.Errorf("%s is read by install.sh, scripts/ci-run.sh or something under deploy/images/** but does not appear anywhere in docs/ENV.md, docs/CI.md or docs/REPO-CI.md — add a row (or a prose mention) for it", v)
	}
}

func readEnvDoc(t *testing.T, root string) string {
	t.Helper()
	return readRepo(t, filepath.Join(root, "docs", "ENV.md"))
}

// TestEnvDoc_ComposeForwardsProxySidecarEnvKnobs: a knob
// runner.ProxySidecarEnvKnobs forwards to a sidecar (docker Env / k8s pod
// Env — see that function's doc comment) first has to reach wardynd's OWN
// process env, and compose never inherits the operator's shell: unless
// docker-compose.yaml's wardynd `environment:` block explicitly passes a key
// through as `"${VAR:-}"`, setting it before `docker compose up` is silently
// inert.
//
// R-02: this reads runner.ProxySidecarEnvKnobNames() — the exported (cloned) name list
// ProxySidecarEnvKnobs itself iterates — directly, rather than calling
// ProxySidecarEnvKnobs() (which returns a key only when it is SET in this
// test process's env, via t.Setenv). The earlier shape hardcoded its own
// 3-name copy, t.Setenv'd exactly those, and asserted only
// len(knobs)==len(names): a 4th name added to sandbox.go's list would not be
// in this test's copy, so it would never be set, never appear in knobs, and
// the length check would keep passing — the guard could not have caught the
// very drift its own doc comment claimed to catch. Reading the exported
// names directly needs no env at all and cannot drift from sandbox.go by
// construction (there is only one list).
func TestEnvDoc_ComposeForwardsProxySidecarEnvKnobs(t *testing.T) {
	root := repoRoot(t)

	compose, err := os.ReadFile(filepath.Join(root, "deploy", "compose", "docker-compose.yaml"))
	if err != nil {
		t.Fatalf("read docker-compose.yaml: %v", err)
	}
	for _, key := range runner.ProxySidecarEnvKnobNames() {
		re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `:\s*"\$\{` + regexp.QuoteMeta(key) + `:-\}"\s*$`)
		if !re.Match(compose) {
			t.Errorf(`deploy/compose/docker-compose.yaml wardynd service does not forward %s as %s: "${%s:-}" — without it, setting the operator's shell env does nothing under compose (the sidecar knob is UNREACHABLE, not "off")`, key, key, key)
		}
	}
}

// repoRoot walks up from the test's working directory (the package dir) to the
// dir holding go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found walking up from test dir")
		}
		dir = parent
	}
}
