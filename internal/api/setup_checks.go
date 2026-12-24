// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/setup"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// setup_checks.go holds the /setup/status checklist rows extracted from
// handleSetupStatus — one small pure function per row, in the order the wizard
// renders them. "info" is used for permanent / non-fixable or purely-optional
// conditions so the operator is never shown a red they cannot clear. (The
// remaining rows still live beside their state in setup.go.) firstBrokeredRepoFromRuns
// below is the one exception to "pure": it needs the store to confirm a run was
// actually brokered, not just guess from a Repo string.

// SetupCheck is one environment/readiness row. Status is ok|warn|fail|info; "info" is a permanent, non-fixable condition (e.g. no
// /dev/kvm on macOS) that renders as informational, not as a clearable warning. Platform (linux|darwin|windows|wsl|any) selects
// the UI's environment copy.
// Blocking decides ONE thing: whether the console must not open on this install at all. setupGateActive redirects every route
// into the funnel while any row carries it. It is set on exactly three arms (TestSetupCheckBlocking): runnerCheck's fail (no
// runner configured; a runner whose Capabilities() errored is a substrate fault and never blocks), confinementFloorCheck's warn
// (a floor the runner cannot meet refuses every run), and ssoRBACCheck's warn (OIDC with no role mapping makes every human an
// admin).
// It is NOT "this needs fixing" or a severity ranking. Never carried by: rows graded through the CALLER's own credential rather
// than the install (llmProviderCheck's per_user and provider arms, bedrockProviderCheck's per_user arm, providerAccessCheck,
// awsSSOCredentialRow), since confiscating the console over a fact about one person is what this flag prevents; and advisory
// install rows (the SCM safest-path ladder, an ephemeral age key, TLS cookie posture, an acknowledged egress canary).
type SetupCheck struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Status   string `json:"status"`
	Platform string `json:"platform,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Fix      string `json:"fix,omitempty"`
	Blocking bool   `json:"blocking,omitempty"`
	// Cause narrows a row that can warn for more than one reason, the same
	// shape as SCMAccess.cause on the wire (ui/src/app/lib/types/setup.ts) — a
	// machine key, never prose, so a console reader can pick per-cause copy
	// without string-matching Detail. sso_rbac sets it ("default_role", #491:
	// #484's original no-role-map-and-no-admin-list warn leaves it empty), and so
	// does substrate_health ("runner_unreachable", "runner_auth", "sweep_stale").
	Cause string `json:"cause,omitempty"`
	// On aws_signin_reach rows only: whether wardynd's probe of the host goes
	// through a proxy (WARDYN_DAEMON_PROXY_URL), how long the probe took when
	// the host answered, and whether an enabled provider signs in through the
	// row's region. Absent from every other row.
	ViaProxy  *bool `json:"via_proxy,omitempty"`
	LatencyMS int   `json:"latency_ms,omitempty"`
	InUse     *bool `json:"in_use,omitempty"`
}

// runnerCheck grades the sandbox runner: no runner (or no live class) is the one
// FAIL on the checklist — runs cannot launch at all. CC2+ is ok; a CC1-only host
// is "info", not a warning: runs work, just at the weakest isolation.
func runnerCheck(rnr SetupRunner) SetupCheck {
	// A runner that is configured but could not report its capabilities is a
	// substrate fault, not a missing runner: sending every admin into the setup
	// funnel (Blocking) during an outage would hide the console that shows it.
	if rnr.Driver != "none" && rnr.capsUnreadable {
		return SetupCheck{
			ID: "runner", Label: "Sandbox runner", Status: "fail",
			Detail: "The sandbox runner is configured but did not report its capabilities, so runs cannot launch until it does.",
			Fix:    "The substrate_health row says what is wrong with the runner's substrate.",
		}
	}
	if rnr.Driver == "none" || len(rnr.ConfinementClasses) == 0 {
		return SetupCheck{
			ID: "runner", Label: "Sandbox runner", Status: "fail",
			Detail:   "No sandbox runner is configured, so runs cannot launch.",
			Fix:      "Start wardynd with -runner docker (built with -tags docker) so runs are confined and executed.",
			Blocking: true,
		}
	}
	labeled := make([]string, len(rnr.ConfinementClasses))
	hasCC2Plus := false
	for i, c := range rnr.ConfinementClasses {
		labeled[i] = tierLabel(types.ConfinementClass(c))
		if c != "CC1" {
			hasCC2Plus = true
		}
	}
	if !hasCC2Plus {
		fix := "Unlock the Wall or Vault tier: run `wardyn setup wall` (or `wardyn setup vault`) on the host — it detects your OS/Docker setup and prints the exact steps."
		// `wardyn setup wall`/`vault` probe and configure a
		// DOCKER host — meaningless advice on a k8s runner, where the lever is
		// pinning a cluster-registered RuntimeClass via Helm (README.md's
		// k8s.runtimeClasses.CC2/.CC3), not a command wardynd's own host runs.
		//
		// That Helm command has to be RUNNABLE: `helm upgrade --set …` exits
		// "requires 2 arguments" — no release, no chart — and the shape it
		// teaches (a bare --set, no -f) is the one
		// docs/OPERATIONS.md documents as resetting every OTHER value to chart
		// defaults, dropping exactly the values a Wardyn install cannot run
		// without. Name the release and chart, and re-pass the values file.
		// TestSetupFixHelmCommandsAreRunnable is the guard.
		if rnr.Driver == "k8s" {
			fix = "Unlock the Wall or Vault tier: register a gVisor (or Kata) RuntimeClass in the cluster, then pin it with `helm -n <namespace> upgrade <release> ./deploy/helm/wardyn -f your-values.yaml --set k8s.runtimeClasses.CC2=<name>` (or `.CC3=<name>`). Re-pass your values file — a bare `--set` resets every other value to the chart's defaults."
		}
		return SetupCheck{
			ID: "runner", Label: "Sandbox runner", Status: "info",
			Detail: "Only the Fence tier (weakest — a shared-kernel container) is available on this host; runs work but with the lowest isolation.",
			Fix:    fix,
		}
	}
	return SetupCheck{
		ID: "runner", Label: "Sandbox runner", Status: "ok",
		Detail: "Runner live with the Wall tier or stronger (" + strings.Join(labeled, ", ") + ").",
	}
}

// confinementFloorCheck warns when the operator's configured confinement
// floor (DefaultPolicy.MinConfinementClass) is a class this runner does NOT
// advertise: resolveEnforcedConfinement refuses every run on the default
// policy before it ever launches (invariant 5, fail closed), and without
// this row that shows up only as an opaque 422 on the first attempt, on a
// host that otherwise looks ready. MEMBERSHIP, not rank — the same contract
// resolveEnforcedConfinement itself enforces (M8): a Kata-only host
// advertises [CC1, CC3], no CC2, and still refuses a CC2 floor even though
// CC3 outranks it. No row at all — not even info — when there is nothing to
// warn about: no floor configured (policy runs unconfined-by-default, i.e.
// CC1), no advertised classes to compare against (runnerCheck already owns
// that failure), or the floor IS advertised.
func confinementFloorCheck(rnr SetupRunner, floor types.ConfinementClass) (SetupCheck, bool) {
	if floor == "" || len(rnr.ConfinementClasses) == 0 {
		return SetupCheck{}, false
	}
	if slices.Contains(rnr.ConfinementClasses, string(floor)) {
		return SetupCheck{}, false
	}
	advertised := strings.Join(rnr.ConfinementClasses, ", ")
	fix := fmt.Sprintf(
		"Lower the floor to a class this runner advertises (%s) — set WARDYN_DEFAULT_POLICY (or the Helm chart's defaultPolicy) to a policy JSON with that min_confinement_class; examples/policies/demo.json is a CC1 reference.",
		advertised)
	// Same shape as runnerCheck's: release, chart, and the
	// values file re-passed, or the pin lands as the only value the release has.
	if rnr.Driver == "k8s" {
		fix += fmt.Sprintf(" Or register the floor's RuntimeClass in the cluster and pin it: helm -n <namespace> upgrade <release> ./deploy/helm/wardyn -f your-values.yaml --set k8s.runtimeClasses.%s=<name> (pass your values file — a bare --set resets everything else to chart defaults).", floor)
	}
	return SetupCheck{
		ID: "confinement_floor", Label: "Confinement floor", Status: "warn",
		Detail: fmt.Sprintf("The configured confinement floor is %s, but this runner only advertises %s — every run on the default policy is refused before it launches.",
			floor, advertised),
		Fix:      fix,
		Blocking: true,
	}, true
}

// envBuilderCheck reports whether the per-run sandbox image builder is wired — the
// path a devcontainer build or a --image (bring-your-own-image) run needs. It is
// OFF by default on the bare binary (WARDYN_ENVBUILD unset, or wardynd not built
// with -tags docker) and ON in the compose stack, with no other setup signal, so a
// devcontainer/--image run that silently no-ops otherwise reads as a random failure.
// INFO (never a warning) when off: it is optional — only devcontainer/BYOI runs need
// it; a convention-image run does not.
func envBuilderCheck(wired bool) SetupCheck {
	if wired {
		return SetupCheck{
			ID: "env_builder", Label: "Sandbox image builder", Status: "ok",
			Detail: "The per-run image builder is wired: devcontainer builds and --image (bring-your-own-image) wraps will fire.",
		}
	}
	return SetupCheck{
		ID: "env_builder", Label: "Sandbox image builder", Status: "info",
		Detail: "The per-run image builder is off (the default on the bare binary AND every Helm/k8s install unless set): a --image " +
			"(bring-your-own-image) run is rejected, a devcontainer_repo run silently falls back to the convention image instead of building, " +
			"and a workspace with a registry/byo/custom base image chosen in the catalog REFUSES every run that uses it (the image can't be " +
			"wrapped with the agent runtime).",
		Fix: "Set WARDYN_ENVBUILD=true on a wardynd built with -tags docker, or use the compose stack (it enables the builder).",
	}
}

// sandboxStartCheck states the Kubernetes sandbox start deadlines (canon SETUP_CHECK.SANDBOX_START,
// mock packet M10). Always info: it describes a setting, it grades nothing. Absent off Kubernetes.
func sandboxStartCheck(d *SetupSandboxStart) (SetupCheck, bool) {
	if d == nil {
		return SetupCheck{}, false
	}
	start := formatStartDeadline(d.StartTimeoutSeconds)
	detail := "A sandbox has " + start + " to start. If no machine has room for it, it waits up to " +
		formatStartDeadline(d.CapacityWaitSeconds) + ", then fails."
	if d.CapacityWaitSeconds == 0 {
		detail = "A sandbox has " + start + " to start. Capacity wait is off, so a sandbox no machine has room for fails when that deadline passes."
	}
	return SetupCheck{ID: "sandbox_start", Label: "Sandbox start deadlines", Status: "info", Detail: detail}, true
}

// formatStartDeadline renders whole seconds as the shortest exact "1h", "15m", "90s" form.
func formatStartDeadline(seconds int) string {
	switch {
	case seconds > 0 && seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds > 0 && seconds%60 == 0:
		return fmt.Sprintf("%dm", seconds/60)
	}
	return fmt.Sprintf("%ds", seconds)
}

// k8sEgressContainmentCheck grades the k8s substrate's boot-time NetworkPolicy canary verdict (netpolProven, from
// setupRunnerInfo; a local value, not a wire field). Absent on a non-k8s driver (docker proves L0 structurally, no default
// route): only a Kubernetes egress claim rests on a packet filter that needs live proof.
// Graded FAIL, not warn, when unproven: the harder security claim (substrate.go: never render a green containment row the canary
// didn't prove), though sandboxes still create.
// netpolProven is "enforced" | "unenforced" | "acknowledged" | "". A LIVE wardynd reports only the first three (an indeterminate
// canary refuses to boot: internal/runner/k8s's newWithClient). "" covers three cases: a non-k8s driver, a daemon build that
// predates this computation, and a k8s driver whose Capabilities() call errored (setupRunnerInfo's early return). All three grade
// FAIL here, an honest "can't confirm", never a silent Enforcing; the last (capsUnreadable) points at substrate_health, since no
// upgrade changes a runner that did not answer. "refused" and "not_proven" are a later re-check that stopped proving enforcement:
// FAIL, and never the "unenforced" row's claim that the operator set the override. A substrate reporting no checkedAt keeps the
// boot-time rows (TestK8sEgressContainmentCheck_ReCheckedRows).
func k8sEgressContainmentCheck(driver, netpolProven string, capsUnreadable bool, checkedAt time.Time) (SetupCheck, bool) {
	if driver != "k8s" {
		return SetupCheck{}, false
	}
	const id, label = "k8s_egress_containment", "Egress containment"
	at := checkedAt.UTC().Format("2006-01-02 15:04") + " UTC"
	switch {
	case netpolProven == "enforced" && !checkedAt.IsZero():
		return SetupCheck{
			ID: id, Label: label, Status: "ok",
			Detail: "Enforcing · NetworkPolicy. A canary pod showed that a deny-all policy blocks egress. Last confirmed " + at +
				"; checked again every 10 minutes.",
		}, true
	case netpolProven == "refused":
		return SetupCheck{
			ID: id, Label: label, Status: "fail",
			Detail: "Not enforcing. The check at " + at + " showed that this cluster no longer blocks egress with a deny-all " +
				"NetworkPolicy, so new sandboxes are refused. Runs already going keep going.",
			Fix: "Restore NetworkPolicy enforcement in the cluster's CNI. Wardyn checks again every 10 minutes, and a restart checks at once.",
		}, true
	case netpolProven == "unenforced" && !checkedAt.IsZero():
		return SetupCheck{
			ID: id, Label: label, Status: "fail",
			Detail: "Not enforcing. The check at " + at + " showed that this cluster does not block egress with a deny-all " +
				"NetworkPolicy. The operator accepted that risk with WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1 (helm: " +
				"env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL), so new sandboxes are still created with egress unconfined. " +
				"Agent-sandbox runs are refused.",
			Fix: "Unset WARDYN_K8S_ALLOW_UNENFORCED_NETPOL (helm: env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL) and fix the cluster's " +
				"CNI/NetworkPolicy support to restore real confinement.",
		}, true
	case netpolProven == "not_proven":
		return SetupCheck{
			ID: id, Label: label, Status: "fail",
			// Two causes reach this row: checks that could not tell, and an acknowledged result in agent-sandbox
			// mode. The wire verdict does not say which, so neither is named in the Detail.
			Detail: "Not proven. The canary has not proved that this cluster blocks egress with a deny-all NetworkPolicy. " +
				"New sandboxes are refused until a check passes.",
			Fix: "Check that the cluster's API answers, that Wardyn can create pods and NetworkPolicies in the runs namespace, " +
				"and that pods there have a pod network and no existing default-deny NetworkPolicy. " +
				"Wardyn checks again every 10 minutes.",
		}, true
	}
	switch netpolProven {
	case "enforced":
		return SetupCheck{
			ID: id, Label: label, Status: "ok",
			Detail: "Enforcing · NetworkPolicy (the boot-time canary proved a deny-all policy actually blocks egress).",
		}, true
	case "acknowledged":
		// Never "ok" — an acknowledgment is not the canary proving
		// anything (phase B never even ran, see runEgressCanary's comment on
		// why running it would be theater behind an existing ambient deny).
		return SetupCheck{
			ID: id, Label: label, Status: "warn",
			Detail: "Acknowledged, not proven — the operator confirmed this cluster's ambient default-deny NetworkPolicy (applied " +
				"by the platform, not Wardyn) via WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1 (helm: env.WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY). " +
				"The boot-time canary could not independently confirm Wardyn's own deny-all policy takes effect: behind an existing " +
				"default-deny, that test can only ever also refuse, proving nothing either way, so it was skipped rather than run for show.",
			Fix: "Prove it instead of acknowledging it: exempt Wardyn's own pods from the platform's ambient policy (a " +
				"matchExpressions entry with key wardyn.managed, operator NotIn, values [\"true\"]) so the canary can run its real " +
				"deny-all test, then unset WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY (helm: env.WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY).",
		}, true
	case "unenforced":
		return SetupCheck{
			ID: id, Label: label, Status: "fail",
			Detail: "Not enforcing — the boot-time canary proved this cluster's CNI does not enforce NetworkPolicy. The " +
				"operator accepted that risk via WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1 (helm: env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL) " +
				"— every sandbox this substrate creates has UNCONFINED egress.",
			Fix: "Unset WARDYN_K8S_ALLOW_UNENFORCED_NETPOL (helm: env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL) and fix the cluster's " +
				"CNI/NetworkPolicy support to restore real confinement.",
		}, true
	default:
		if capsUnreadable {
			// The runner did not answer, so there is no verdict to be missing: upgrading wardynd would
			// not help. The substrate_health row says what is wrong.
			return SetupCheck{
				ID: id, Label: label, Status: "fail",
				Detail: "Indeterminate — the Kubernetes runner did not report its capabilities, so its NetworkPolicy canary verdict " +
					"is unknown and egress containment cannot be confirmed.",
				Fix: "The substrate_health row says what is wrong with the runner's substrate; this row clears once the runner answers.",
			}, true
		}
		return SetupCheck{
			ID: id, Label: label, Status: "fail",
			Detail: "Indeterminate — this control plane reports a Kubernetes runner but not its NetworkPolicy canary verdict, " +
				"so egress containment cannot be confirmed.",
			Fix: "Upgrade wardynd to a build that reports the canary verdict, and check its boot logs for the egress-canary result.",
		}, true
	}
}

// idleCPUSignalCheck is the "Idle detection" row (M10, SETUP_CHECK.IDLE_CPU_SIGNAL),
// pinned byte for byte by TestIdleCPUSignalCheck. Off is a warn, not an info:
// a run busy inside its sandbox with no attach and no egress can be stopped as
// idle, and its work lost.
func idleCPUSignalCheck(off bool) SetupCheck {
	const id, label = "idle_cpu_signal", "Idle detection"
	if off {
		return SetupCheck{
			ID: id, Label: label, Status: "warn",
			Detail: "Wardyn can't read this cluster's metrics API, so idle auto-stop sees only attaches and network traffic. " +
				"A run busy inside its sandbox with neither can be stopped as idle.",
			Fix: "Install metrics-server. If it is installed, check that the runner Role allows `list` on `pods` in " +
				"`metrics.k8s.io` (the chart adds it).",
		}
	}
	return SetupCheck{
		ID: id, Label: label, Status: "ok",
		Detail: "Idle auto-stop counts CPU work inside a sandbox, so a run that is busy but quiet isn't stopped.",
	}
}

// The fix a mechanism principal's provider row
// carries.
const (
	bedrockMechanismFix = "Sign in to the console (or use your own wdn_ API token) to see your own model access."
	// internalHostsCheckLabel names internalHostsCheck's dedicated row.
	// Detail is internalHostsDeclaredSentence
	// (site_config.go), reused verbatim from the write-time log, so it is
	// not repeated here.
	//
	internalHostsCheckLabel = "Internal hosts (SSRF guard override)"
)

// llmProviderCheck is the "LLM access" row: the caller's own model-provider
// access (providerAccessLLMCheck) when a provider is granted, else INFO — a
// model provider is OPTIONAL, needed only for agent-harness runs, so "no model"
// is a deliberate non-blocking state, never a gap the operator must clear.
func llmProviderCheck(access []SetupProviderAccess) SetupCheck {
	if chk, ok := providerAccessLLMCheck(access); ok {
		return chk
	}
	return SetupCheck{
		ID: "llm_provider", Label: "LLM access", Status: "info",
		Detail: "No model provider serves you (optional): needed only for agent-harness runs. Bring-your-own-container and interactive runs work without one.",
		Fix:    "Optional — an admin adds a model provider under Settings → Model providers, then you connect your own credential for it.",
	}
}

// ageKeyCheck warns when the secret store's age key is EPHEMERAL: a fresh identity is minted at every boot with none configured,
// so what is stored now is lost at the next restart, and that boot refuses to start over the rows it cannot decrypt
// (convertSecretStore). No earlier ephemeral key's rows can be present while this row shows (that refusal kept them from
// booting); the refusal is where the operator learns those are unrecoverable (#755).
// The Fix must never offer `helm: env.WARDYN_AGE_KEY` as the cluster answer: it renders the secret store's MASTER key as a
// plaintext literal in the Deployment object, readable by anything with `get deploy` and captured in every `helm get manifest`.
// The chart has two Secret-backed doors (secrets.ageKeyFromSecret over the postgres.dsn.secretRef Secret's `age-key` entry, or
// secrets.ageKeySecretRef.name) and refuses a render naming more than one, so the advice names them as an either/or in the
// chart's order. The host answer (-age-key, or the env var on a bare binary with no Deployment to leak into) stays
// (TestAgeKeyCheckFixSteersToASecretBackedKey).
func ageKeyCheck(durable bool) SetupCheck {
	if durable {
		return SetupCheck{
			ID: "age_key", Label: "Secret store durability", Status: "ok",
			Detail: "The secret store age key is durable; stored secrets survive a restart.",
		}
	}
	return SetupCheck{
		ID: "age_key", Label: "Secret store durability", Status: "warn",
		Detail: "The secret store uses an EPHEMERAL age key generated at boot: everything stored under it (API keys, GitHub App credentials) is lost at the next restart — no key set afterward can decrypt it — and the next boot refuses to start until those rows are deleted.",
		Fix: "Generate a durable key with `wardynd -gen-age-key`, then wire it as WARDYN_AGE_KEY: " +
			"on a host, -age-key or the env var; " +
			"on Helm, keep it in a Secret — secrets.ageKeyFromSecret=true (an `age-key` entry in the Secret postgres.dsn.secretRef names) or secrets.ageKeySecretRef.name for a separate one. " +
			"Not env.WARDYN_AGE_KEY — that renders the master key as a plaintext literal in the Deployment.",
	}
}

// secretStoreChecks are the credential-storage rows (design §3, canon SETUP_CHECK.*): store_external in store
// mode; kek_service (KEK_SERVICE; keyService is "Vault Transit at {host}", "Key Vault {vault}" or "AWS KMS in {region}") when a key
// service wraps every data key; else the age-key row, kek_local on a multi-user install (whoever holds the database and the local key
// reads every credential), and platform_shared while no WARDYN_PLATFORM_KEY_FILE is set (§2.13 c: one leak of
// the age key then also forges run identities and sessions).
func secretStoreChecks(external, keyService string, durable, multiUser, platformSeparate, kekRequired bool) []SetupCheck {
	if external != "" {
		return []SetupCheck{{ID: "store_external", Label: "Credential storage", Status: "ok",
			Detail: "Credentials are stored in " + external + ". Wardyn holds no key; every use is logged there."}}
	}
	if keyService != "" {
		unlock := "a Transit decrypt in Vault's audit log"
		switch {
		case strings.HasPrefix(keyService, "Key Vault"):
			unlock = "an unwrap in Key Vault's logs"
		case strings.HasPrefix(keyService, "AWS KMS"):
			unlock = "a Decrypt in AWS CloudTrail"
		}
		return []SetupCheck{{ID: "kek_service", Label: "Credential storage", Status: "ok",
			Detail: "Credentials stay sealed in Wardyn's database; the key that unlocks them is held in " + keyService +
				" and never leaves it. Wardyn holds no copy; each unlock is " + unlock + "."},
			platformSplitCheck(keyService, platformSeparate)}
	}
	checks := []SetupCheck{ageKeyCheck(durable)}
	if kekRequired {
		checks = append(checks, SetupCheck{
			ID: "kek_required_unmet", Label: "Credential key custody", Status: "fail",
			Detail: "This deployment requires a key service, but new credential writes are wrapped by the local key. This reports the posture; wardynd refuses to start in it.",
			Fix:    "Set WARDYN_KEK=transit, azurekv or awskms, then run `wardynd -rewrap`.",
		})
	}
	if durable && multiUser {
		checks = append(checks, SetupCheck{
			ID: "kek_local", Label: "Credential key", Status: "warn",
			Detail: "Credentials are encrypted with a key this deployment holds. Anyone with both the database and that key can read them. Connect a key service to keep the two apart.",
			Fix:    "Set WARDYN_KEK=transit with a Vault Transit key (docs/operations/secrets-and-keys.md), then run `wardynd -rewrap`.",
		})
	}
	if !platformSeparate {
		checks = append(checks, platformSplitCheck("", false))
	}
	return checks
}

// platformSplitShared is the platform_split warning's detail, local or key service.
const platformSplitShared = "Wardyn's own signing and session keys are protected by the same key as people's credentials."

// platformSplitCheck is the platform_split row (M5 S5, label "Platform key separation"). keyService
// is "" in local mode, where the boot keys' own key is WARDYN_PLATFORM_KEY_FILE; under a key service
// the split is a second key and identity there, which the credential identity cannot reach. In local
// mode the row is emitted only while the split is absent (secretStoreChecks).
func platformSplitCheck(keyService string, separate bool) SetupCheck {
	c := SetupCheck{ID: "platform_split", Label: "Platform key separation", Status: "warn", Detail: platformSplitShared}
	switch {
	case keyService == "" && !separate:
		c.Fix = "Mint a second key with `wardynd -gen-age-key`, point WARDYN_PLATFORM_KEY_FILE at it, run `wardynd -rewrap -rewrap-adopt-boot-keys` once (it says you have never moved the boot keys before), then restart wardynd with it set."
	case separate:
		c.Status, c.Fix = "ok", ""
		c.Detail = "Wardyn's own signing and session keys use a separate key and identity in " + keyService +
			"; the credential identity can't reach them."
	case strings.HasPrefix(keyService, "AWS KMS"):
		c.Fix = "AWS KMS has no separate platform key yet: the boot keys stay under the one KMS key, so grant kms:Decrypt on it to wardynd's role alone."
	case strings.HasPrefix(keyService, "Key Vault"):
		c.Fix = "Set WARDYN_AZURE_KEK_KEY_PLATFORM, WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM and WARDYN_AZURE_CLIENT_ID_PLATFORM to a second key pair and identity, run `wardynd -rewrap -rewrap-adopt-boot-keys` once, then restart."
	default:
		c.Fix = "Set WARDYN_VAULT_TRANSIT_KEY_PLATFORM and WARDYN_VAULT_ROLE_PLATFORM to a second Transit key and role, run `wardynd -rewrap -rewrap-adopt-boot-keys` once, then restart."
	}
	return c
}

// credentialStorageMode names the kind of store this deployment keeps
// people's credentials in, for /setup/status's credential_storage field
// (design F-3, packet F): "local" | "key_service" | "key_service_key_vault" |
// "vault" | "key_vault" — never a host, path or vault name. external and keyService are the same two
// Server-config strings secretStoreChecks (above) grades; the store kind rides
// on which of the store's two Describe() spellings external carries ("Vault
// at …" for vaultkv, "Key Vault …" for azurekv, secretstore/vaultkv and
// /azurekv), so telling them apart needs no third Server field.
func credentialStorageMode(external, keyService string) string {
	switch {
	case strings.HasPrefix(external, "Key Vault"):
		return "key_vault"
	case external != "":
		return "vault"
	case strings.HasPrefix(keyService, "Key Vault"):
		return "key_service_key_vault"
	case keyService != "":
		return "key_service"
	default:
		return "local"
	}
}

// siteConfigCheck reports whether an operator-wide corporate baseline (upstream
// proxy, egress redirects, default SCM hosts) has been authored yet. "info" for
// the unconfigured/fully-configured cases — it is optional and skippable, never
// a blocking gate. "warn" when it IS configured but names a secret present does
// not currently hold (danglingSiteConfigSecretRefs) — e.g. after a
// `wardyn site-config set corp-baseline.json` recovery whose secrets were
// never restored: the document round-trips fine and reads as fully configured,
// but every credentialed path through it (the upstream proxy, a redirect's
// token) is dead until the named secret is set.
func siteConfigCheck(sc types.SiteConfig, present map[string]bool) SetupCheck {
	// effectiveScmHosts, not ScmHosts: "is anything configured at all" must answer yes for an install whose git hosts come from
	// provider rows, and no for one whose only legacy entry is a host a disabled row has claimed (workspace_providers.go).
	// InternalHosts and UpstreamProxyNoProxy must be checked too: a document declaring ONLY InternalHosts (the one override that
	// LIFTS the proxy's private/reserved-IP SSRF guard, loud-warned at write time by logWarnInternalHostsDeclared) would
	// otherwise read as "No operator-wide site config yet" (TestSiteConfigCheck_InternalHostsOnlyIsNotUnconfigured).
	// WorkspaceProviders is included too: an operator who configured even all-disabled git provider rows has touched this
	// surface, whatever effectiveScmHosts derives from that state.
	if sc.UpstreamProxySecretRef == "" && sc.UpstreamProxyURL == "" && len(sc.EgressRedirects) == 0 &&
		len(effectiveScmHosts(sc)) == 0 && len(sc.InternalHosts) == 0 && len(sc.UpstreamProxyNoProxy) == 0 &&
		sc.WorkspaceProviders == nil {
		return SetupCheck{
			ID: "site_config", Label: "Site config (corporate baseline)", Status: "info",
			Detail: "No operator-wide site config yet (optional): a corporate upstream proxy, artifact-registry redirects, and default SCM hosts that every run would inherit.",
			Fix:    "Set one via PUT /api/v1/site-config (or the Network step — the Host proxy / Artifact redirect tabs).",
		}
	}
	if dangling := danglingSiteConfigSecretRefs(sc, present); len(dangling) > 0 {
		word := "secret"
		if len(dangling) > 1 {
			word = "secrets"
		}
		return SetupCheck{
			ID: "site_config", Label: "Site config (corporate baseline)", Status: "warn",
			Detail: fmt.Sprintf("An operator-wide site config is set, but %s %s is not set — every credentialed path through it (the upstream proxy / a redirect's token) is dead until it's restored.", word, strings.Join(dangling, ", ")),
			Fix:    "Restore the missing secret(s) with `wardyn secret set <name>`, or point the ref at a secret that exists.",
		}
	}
	return SetupCheck{
		ID: "site_config", Label: "Site config (corporate baseline)", Status: "info",
		Detail: "An operator-wide site config is set (upstream proxy / egress redirects / SCM hosts); every run inherits it.",
	}
}

// internalHostsCheck is the dedicated row for an InternalHosts declaration, the ONE operator override that LIFTS the proxy's
// private/reserved-IP SSRF guard. It reuses the sentence (internalHostsDeclaredSentence) the boot-time log carries
// (logWarnInternalHostsDeclared, site_config.go), so the console and the deployment log make the identical claim.
// Always "info", never "warn"/"fail": this states a fact about a declaration an operator wrote down on purpose
// (Liftable-validated at write time), not a problem, and setupGateActive only fires on warn/fail, so an install with nothing else
// configured stays gate-inactive with only this row present (TestInternalHostsCheck). (ok, bool) mirrors
// ssoRBACCheck/tlsCookiePostureCheck's "absent when not applicable" shape.
func internalHostsCheck(sc types.SiteConfig) (SetupCheck, bool) {
	if len(sc.InternalHosts) == 0 {
		return SetupCheck{}, false
	}
	return SetupCheck{
		ID: "internal_hosts", Label: internalHostsCheckLabel, Status: "info",
		Detail: internalHostsDeclaredSentence(sc.InternalHosts),
	}, true
}

// platformChecks are the platform rows — permanent and non-fixable, so always
// "info" (and absent on a platform they do not apply to).
func platformChecks(plat setup.Platform) []SetupCheck {
	var out []SetupCheck
	if plat.WSL {
		out = append(out, SetupCheck{
			ID: "platform_wsl", Label: "WSL networking", Status: "info", Platform: "wsl",
			Detail: "Running under WSL2: host<->sandbox networking is split. Reach the UI from Windows via localhost port-forwarding, and bind wardynd to a WSL-reachable address. With Docker Desktop's default NAT networking, sandbox->wardynd callbacks don't route in host mode — workspace Verify results never report and Record captures land empty.",
			Fix:    "Enable WSL2 mirrored networking ([wsl2] networkingMode=mirrored in %UserProfile%\\.wslconfig, then `wsl --shutdown`), or run the containerized stack (`make compose-up`) where callbacks route in-network.",
		})
	}
	if plat.OS == "darwin" {
		out = append(out, SetupCheck{
			ID: "platform_macos", Label: "macOS virtualization", Status: "info", Platform: "darwin",
			Detail: "macOS has no /dev/kvm; the Vault tier (CC3, hardware-virtualized) is unavailable — runs use container isolation.",
		})
	}
	return out
}

// artifactRepoCheck reports whether the operator has configured egress
// redirects (package-registry mirrors, or any other outbound redirect).
// Always "info": optional and non-blocking.
func artifactRepoCheck(sc types.SiteConfig) SetupCheck {
	if len(sc.EgressRedirects) == 0 {
		return SetupCheck{
			ID: "artifact_repo", Label: "Egress redirection", Status: "info",
			Detail: "No egress redirects configured (optional): point npm/pip/cargo/maven/go/nuget (or any other outbound host) at a corporate mirror/relay so runs never reach the public destination directly.",
			Fix:    "Set egress_redirects via PUT /api/v1/site-config (or the Corporate Network setup step).",
		}
	}
	ecos, network, tokened, inert, conflicted, secondPort, maySecondPort := map[string]bool{}, 0, 0, 0, 0, 0, 0
	decisions, portLosses := decideRedirects(sc, nil), secondPortLosses(sc)
	for i, r := range sc.EgressRedirects {
		if r.Ecosystem == "" {
			network++
		} else {
			ecos[r.Ecosystem] = true
		}
		// Either token source counts — a redirect taking its token from an
		// integration injects one exactly like a bare-secret row does, so
		// counting only the latter would under-report what is wired.
		// A refused row gets no token, so it is not counted as having one.
		switch decisions[i].verdict {
		case redirectInert:
			inert++
		case redirectConflict:
			conflicted++
		default:
			always, some := portLosses[i]
			if always {
				secondPort++
				continue
			}
			if some {
				maySecondPort++
			}
			if r.TokenSecretRef != "" || r.TokenIntegrationRef != "" {
				tokened++
			}
		}
	}
	// The "ecosystems: " clause is OMITTED, not rendered empty, when
	// every redirect is network-only — a bare "(ecosystems: ; 2 network-only)"
	// read as a truncated/broken row rather than "there are no ecosystem rows".
	parts := make([]string, 0, 2)
	if len(ecos) > 0 {
		parts = append(parts, "ecosystems: "+strings.Join(slices.Sorted(maps.Keys(ecos)), ", "))
	}
	parts = append(parts, fmt.Sprintf("%d network-only", network))
	detail := fmt.Sprintf("%d redirect(s) configured (%s); egress substitutes the corp destination in.",
		len(sc.EgressRedirects), strings.Join(parts, "; "))
	if tokened > 0 {
		detail += fmt.Sprintf(" %d with a token configured.", tokened)
	}
	// Independent findings, each of which makes the check a warning: an unusable redirect, a refused one, and a
	// checksum database that is, or may be, off. Each that applies is stated. A redirect refused on some runs only is
	// stated without a warning: it works on the others.
	var fixes []string
	if inert > 0 {
		detail += fmt.Sprintf(" %d stored redirect(s) have userinfo, a query string or a fragment in a URL, so they are not used and their public registry hosts are denied on every run.", inert)
		fixes = append(fixes, "Save each such redirect again with a URL that has no userinfo, query string or fragment; a registry token goes in token_secret_ref or token_integration_ref.")
	}
	if conflicted > 0 {
		detail += fmt.Sprintf(" %d redirect(s) carry a different token from an earlier redirect for the same host and port, so they are refused: no mirror entry and no token.", conflicted)
		fixes = append(fixes, "Give each such feed its own host, or the same token.")
	}
	if secondPort > 0 {
		detail += fmt.Sprintf(" %d redirect(s) with a token name another port of an earlier redirect's host, so they are refused on every run that reaches their public hosts: no mirror entry and no token.", secondPort)
		fixes = append(fixes, "Give each such mirror its own host, or the earlier redirect's port.")
	}
	if maySecondPort > 0 {
		detail += fmt.Sprintf(" %d redirect(s) with a token name another port of an earlier redirect's host; a run that also uses the earlier redirect refuses them.", maySecondPort)
	}
	if off := effectiveGoSumDBOffSettings(sc); len(off) > 0 {
		var what, unresolved, froms []string
		for _, o := range off {
			if o.Unresolved {
				unresolved = append(unresolved, o.From)
			} else {
				what = append(what, "for "+o.Mirror+" ("+strings.Join(o.Scopes, " and ")+"), set by the go redirect from "+o.From)
			}
			if !slices.Contains(froms, o.From) {
				froms = append(froms, o.From)
			}
		}
		if len(what) > 0 {
			detail += " Go checksum-database verification is OFF (go_checksum_db_off) " + strings.Join(what, "; ") + ": modules that mirror serves while it is off are not checked against sum.golang.org."
		}
		if len(unresolved) > 0 {
			detail += " Go checksum-database verification may be off depending on run egress; check go_checksum_db_off on the redirect from " + strings.Join(unresolved, " and from ") + "."
		}
		fixes = append(fixes, "Ensure the mirror proxies /sumdb/sum.golang.org, then clear go_checksum_db_off on the go redirect from "+strings.Join(froms, " and from ")+".")
	}
	if len(fixes) > 0 {
		return SetupCheck{ID: "artifact_repo", Label: "Egress redirection", Status: "warn", Detail: detail, Fix: strings.Join(fixes, " ")}
	}
	return SetupCheck{ID: "artifact_repo", Label: "Egress redirection", Status: "info", Detail: detail}
}

// permissionsPostureCheck grades the four capability-enforcement
// switches (capabilityKinds — egress_host, secret, workspace, image;
// capabilities.go) that gate member-narrowing/widening grants. An absent
// switch is capBatch.enforced's own documented default: FAIL-OPEN, i.e. that kind
// behaves exactly as an un-gated pre-0.6 deployment (capAllowed's doc
// comment). That is a deliberate, upgrade-safe DEFAULT, not a
// misconfiguration — a single-operator deployment may legitimately never
// enable any of them — so this row is always "info" and never escalates to
// warn/fail, and (like ready's own computation) never gates SetupStatus.Ready.
// It exists purely so an operator can see the posture without opening the
// Permissions screen.
func permissionsPostureCheck(enforcement map[string]bool) SetupCheck {
	var on, off []string
	for _, k := range capabilityKinds {
		if enforcement[k] {
			on = append(on, k)
		} else {
			off = append(off, k)
		}
	}
	joined := func(xs []string) string {
		if len(xs) == 0 {
			return "none"
		}
		return strings.Join(xs, ", ")
	}
	return SetupCheck{
		ID: "permissions_posture", Label: "Permission enforcement posture", Status: "info",
		Detail: fmt.Sprintf(
			"%d of %d permission kinds enforced. Enforced: %s. Fail-open (default allow, matching pre-0.6 behavior): %s.",
			len(on), len(capabilityKinds), joined(on), joined(off)),
	}
}

// governAdminRunsCheck is the Admin runs row (mock M10, SETUP_CHECK.GOVERN_ADMIN_RUNS),
// shown only while WARDYN_GOVERN_ADMIN_RUNS is on. Info while it governs
// someone; warn when no sign-in is configured, because then it governs no one
// and every launch is the admin, marked governance_exempt.
func governAdminRunsCheck(on, recordingExempt, oidcConfigured bool) (SetupCheck, bool) {
	if !on {
		return SetupCheck{}, false
	}
	if !oidcConfigured {
		return SetupCheck{
			ID: "govern_admin_runs", Label: "Admin runs", Status: "warn",
			Detail: "`WARDYN_GOVERN_ADMIN_RUNS` is on, but nobody signs in to this deployment, so it governs no one: every run is launched as the admin and marked `governance_exempt`.",
			Fix:    "Configure single sign-on, or unset `WARDYN_GOVERN_ADMIN_RUNS`.",
		}, true
	}
	recording := "Record Mode is refused for them."
	if recordingExempt {
		recording = "Record Mode is exempt; each recording is marked `governance_exempt` in the audit trail."
	}
	return SetupCheck{
		ID: "govern_admin_runs", Label: "Admin runs", Status: "info",
		Detail: "Admins' own runs are governed: each is bounded by the governance profile and grants that apply to that person. " + recording +
			" The admin token stays outside, as break-glass, and its runs are marked `governance_exempt` in the audit trail.",
	}, true
}
