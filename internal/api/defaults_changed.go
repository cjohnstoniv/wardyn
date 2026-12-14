// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// Defaults changed by an upgrade. Every release that changes a default with an effect an operator
// can see adds an entry here, and the same text to its CHANGELOG section "Defaults changed by this
// upgrade" (RELEASING.md). Setup status lists the entries newer than the release this deployment ran
// before, and only those whose Applies holds on this deployment's own configuration.

// upgradeEstate is the configuration the entries are asked about, read once per setup status call.
type upgradeEstate struct {
	Site types.SiteConfig
	// ClaimedPersonal counts claimed self-hosted runners a person owns. An organisation's runners
	// (0.9.3, owner_kind org) are left out of the entries before 0.11.0 and of the grant row: they did
	// not exist before 0.9.3, so no earlier default reached them, and nobody but an admin registers one.
	ClaimedPersonal int
	// ClaimedRunners counts claimed self-hosted runners of either owner kind, a person's or the
	// organisation's: both take local placement, which is what the 0.11.0 runner placeholders reach.
	ClaimedRunners int
	// ClaimedRC11Runners counts claimed runners whose last reported version is an 0.11.0-rc.11 release: their
	// caps name trace with no proven proxy image, so they no longer carry it. A runner never seen has no version.
	ClaimedRC11Runners int
	// OrgRecording is the organisation's runner-pool default recording setting; "" is preferred.
	OrgRecording types.RecordingRequirement
	// RecordingStoreOn: the server keeps recordings (WARDYN_RECORDING_STORE is not off).
	RecordingStoreOn  bool
	RunMaxAge         time.Duration
	AWSSSOProxyInject bool
	// SelfHostRestricted: the feature value self_host_runner is restricted; SelfHostNamed: a grant row
	// (allow or deny, any subject) names it.
	SelfHostRestricted, SelfHostNamed bool
	// CustomComponentOpen: a person with no grant of their own may define a custom component: no
	// deny for everyone names custom_component or `*`, and `feature` is not enforced unless an allow
	// for everyone covers it.
	CustomComponentOpen bool
	// K8sExecutor: the server's own executor is Kubernetes.
	K8sExecutor bool
	// K8sRunners counts claimed self-hosted runners that report a Kubernetes substrate (runnerwire.Caps.EndsUnkept) to
	// this process; a runner that has not connected here reports none, so it is not counted.
	K8sRunners int
	// UnreportedRunners counts claimed self-hosted runners this process holds no caps for (offline, or connected to
	// another replica), so whether they run on Kubernetes is unknown here.
	UnreportedRunners int
	// K8sRunService: the server's own Kubernetes executor gives each run a Service (WARDYN_K8S_RUN_SERVICE).
	K8sRunService bool
	// IdentityNarrowingEnforced: WARDYN_IDENTITY_NARROWING is enforce.
	IdentityNarrowingEnforced bool
	// CLISignIn: CLI sign-in is served (cliStore); CLISignInRequireCode is WARDYN_CLI_SIGN_IN_REQUIRE_CODE.
	CLISignIn, CLISignInRequireCode       bool
	PushHoldRemovals, ScrubProxyResponses bool
	// JavaTrustOff: WARDYN_SANDBOX_JAVA_TRUST is false, so no sandbox builds a Java trust store.
	JavaTrustOff                                                            bool
	EnvSecretPlaceholders, FileSecretPlaceholders, RunnerSecretPlaceholders bool
	GitPATBrokerOff, RefuseGitPATBrokerOff                                  bool
	// BedrockSigV4Lane: an enabled bedrock_sso provider whose lane dispatch would re-sign at the proxy.
	// AWSCLISigV4Lane: the same for an organisation component row that runs the AWS CLI. Both are
	// judged by dispatch's own awsSigV4Lane, so a lane that keeps its old path counts for neither.
	BedrockSigV4Lane, AWSCLISigV4Lane bool
	// UIGatewayOn: the UI-sandbox gateway is configured (uiGatewayEnabled), so relayed UI requests carry X-Forwarded-Prefix.
	UIGatewayOn bool
	// ModelUsageOn: the server stores model usage (WARDYN_MODEL_USAGE is not off).
	ModelUsageOn bool
	// RunUsageOn: runs' CPU and memory are read from outside the sandbox (WARDYN_RUN_USAGE is not off).
	RunUsageOn bool
	// OTLPSpans: the otlp audit sink sends spans (traces: true).
	OTLPSpans bool
	// SSHGatewayOn: the SSH gateway listens (WARDYN_SSH_LISTEN) with a host key, as the post-quantum posture reads it.
	SSHGatewayOn bool
	// SecretPatternPolicies: the default policy, a stored policy, or a governance unit's ceiling or overlay has an
	// llm_inspection that turns detect_secret_patterns on with a mode other than off. UnheldReviewPaths: a restriction
	// names require_review_paths without hold_unattended: hold. Only restrictions count: a revive re-seals the outer
	// layers alone, and a unit's review paths were already in the run's rules at its first dispatch. Both are read
	// only where the defaults row can show (a store that keeps a boot record).
	SecretPatternPolicies, UnheldReviewPaths bool
	// VMRunners counts claimed runners that report a Linux, Windows or macOS virtual machine offer to this process.
	// IgnoreVMBoundary: WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY holds a VM run to its runner's container classes.
	VMRunners        int
	IgnoreVMBoundary bool
	// ToolEnvComponent: an organisation component's plain config sets one of the tool variables dispatch also sets
	// (toolEnvNames).
	ToolEnvComponent bool
	// ServiceTokenWarn: the expiry sweep writes a service token's expiring row (the warn-days setting is above 0).
	ServiceTokenWarn bool
	// AWSSignInServer: WARDYN_AWS_SIGNIN is server; AWSSignInDoor: an enabled bedrock_sso provider or an
	// organisation AWS CLI component signs in to AWS.
	AWSSignInServer, AWSSignInDoor bool
	// GroundtruthSeries: /metrics writes the per-node wardyn_groundtruth_* counters (a sensor is on record).
	GroundtruthSeries bool
	// OwnPrefixedOrgMCP: an organisation MCP server's key starts with mcpOwnKeyPrefix, the namespace of people's own servers.
	OwnPrefixedOrgMCP bool
	// UpstreamProxyUnresolved: the site names an upstream proxy (URL or secret) that resolveUpstreamProxyURL cannot turn
	// into a URL the proxy can load, so a new run is failed and a revive refused.
	UpstreamProxyUnresolved bool
	// SSHTickets: WARDYN_SSH_TICKETS lets a person reach a run over the SSH gateway with a ticket.
	SSHTickets bool
}

// defaultChange is one registry entry.
type defaultChange struct {
	Release string // the first release, a candidate included, that shipped the change
	Name    string
	Changed string // what changed, one sentence
	Old     string // what to set to get the old behaviour
	Applies func(upgradeEstate) bool
	// MayApply, asked only where Applies is false, is the sentence the entry is shown with, ahead of Changed, when this
	// server cannot tell whether the entry applies; "" leaves the entry out. Nil for an entry that is always known.
	MayApply func(upgradeEstate) string
}

// inlinePolicyNote opens the secret-pattern entry where no stored policy turns the patterns on: an inline policy is not stored.
const inlinePolicyNote = "A template's inline_policy or a POST /runs inline_policy may turn detect_secret_patterns on, which this server " +
	"cannot see before a run; if one does, the following applies to its runs."

// k8sUnreportedRunnerNote opens the recorded-output entry when only a runner that has not reported here may run on Kubernetes.
const k8sUnreportedRunnerNote = "At least one claimed runner has not reported to this server (it may be offline, or connected to another replica), " +
	"so whether it runs on Kubernetes is unknown here; if this runner runs on Kubernetes, the following applies to it."

const customComponentDenyBody = `{"subject_type": "all", "capability": "feature", "value": "custom_component", "effect": "deny"}`

// defaultChanges is the registry, oldest first.
var defaultChanges = []defaultChange{
	{
		Release: "0.8.9", Name: "run_components",
		Changed: "Runs can carry custom components that add destinations and credentials: anyone may define their own (custom_component), " +
			"a component's secret may be delivered as an environment variable or a file, and no autonomy cap applies to them.",
		Old: "Deny custom components to everyone (POST /api/v1/permissions/grants with " + customComponentDenyBody + "), " +
			"or set components.deny_resident_delivery: true and components.autonomy_cap in the site config.",
		Applies: func(e upgradeEstate) bool {
			c := e.Site.Components
			return e.CustomComponentOpen && (c == nil || !c.DenyResidentDelivery || c.AutonomyCap == "")
		},
	},
	{
		Release: "0.9.0", Name: "run_max_age_cap",
		Changed: "WARDYN_RUN_MAX_AGE became every new run's lifetime cap, not only a reaper stop: a run no profile or pool gives an end " +
			"ends at creation plus the max age, no_end is refused, and no one can extend a run past it.",
		Old: "No setting keeps the reaper stop without the cap; unsetting WARDYN_RUN_MAX_AGE removes both.",
		Applies: func(e upgradeEstate) bool {
			return e.RunMaxAge > 0
		},
	},
	{
		Release: "0.9.1", Name: "self_host_runner_restricted",
		Changed: "Minting a token for a runner of one's own needs the self_host_runner permission, which is restricted: " +
			"people who are not admins are refused (403 capability_feature) until an allow names it.",
		Old: "POST /api/v1/permissions/grants with " + selfHostGrantBody + ".",
		Applies: func(e upgradeEstate) bool {
			return e.SelfHostRestricted && !e.SelfHostNamed
		},
	},
	{
		Release: "0.9.1", Name: "aws_sso_config_env",
		Changed: "With AWS SSO proxy-inject on (the default), WARDYN_AWS_SSO_CONFIG_B64 reaches the sandbox as a plain environment variable: " +
			"it holds the start URL, region, account id and role name, no token, and docker inspect or a pod spec shows them.",
		Old: "No setting restores it: WARDYN_AWS_SSO_PROXY_INJECT=off, which made it a secret again by writing the AWS sign-in token into the sandbox, was removed in 0.10.0.",
		Applies: func(e upgradeEstate) bool {
			return e.AWSSSOProxyInject && hasEnabledProvider(e.Site, types.ModelProviderBedrockSSO)
		},
	},
	{
		Release: "0.9.2", Name: "internal_hosts_on_runners",
		Changed: "Self-hosted (laptop) runners receive the organisation's internal_hosts, so a run there reaches hosts that resolve to private addresses; " +
			"before, they were dropped for every local run.",
		Old: "No setting sends them to the cluster only; a suffix laptops must not reach has to come out of internal_hosts, which removes it everywhere.",
		Applies: func(e upgradeEstate) bool {
			return len(e.Site.InternalHosts) > 0 && e.ClaimedPersonal > 0
		},
	},
	{
		Release: "0.9.3-rc.2", Name: "recording_preferred",
		Changed: "Recording defaults to preferred: a run a non-recording laptop runner takes goes ahead unrecorded and says why (runner_declined), " +
			"where a runner older than 0.9.3 recorded it regardless.",
		Old: `Set "recording": "required" in PUT /api/v1/runner-pool-defaults, beside the stored pool_id and barrier (read them first with GET; ` +
			"a write that leaves barrier out clears it). A run only a non-recording runner could take is then refused instead of running unrecorded.",
		Applies: func(e upgradeEstate) bool {
			return e.ClaimedPersonal > 0 && e.RecordingStoreOn && e.OrgRecording != types.RecordingRequired
		},
	},
	{
		Release: "0.9.3-rc.2", Name: "runner_recording_follows_org",
		Changed: "A laptop runner records a run only when its organisation keeps recordings: with the recording store off, runs are marked org_off " +
			"and nothing is uploaded, where before the runner recorded and its upload failed.",
		Old: "Turn the organisation's recording store on (WARDYN_RECORDING_STORE pg or fs); the runner's own --recording-store stays its ceiling.",
		Applies: func(e upgradeEstate) bool {
			return e.ClaimedPersonal > 0 && !e.RecordingStoreOn
		},
	},
	{
		Release: "0.11.0-rc.4", Name: "k8s_run_service",
		Changed: "Each run on the server's Kubernetes cluster gets its own Service: its agent reaches its proxy through a ClusterIP Service and EndpointSlice, " +
			"and each run takes one Service address and counts against a services quota. When the chart manages its two admission policies " +
			"(k8s.admissionPolicies.create), it renders them, which needs Kubernetes 1.30 or later.",
		Old: "Set k8s.runService.enabled=false (WARDYN_K8S_RUN_SERVICE=off).",
		Applies: func(e upgradeEstate) bool {
			return e.K8sRunService
		},
	},
	{
		Release: "0.11.0-rc.7", Name: "push_hold_removals",
		Changed: "A push that removes a file matching require_review_paths is held. An unattended run's push is refused instead, " +
			"unless its policy sets push_rules.hold_unattended to hold. Runs with review paths need runners at 0.10.4 or later.",
		Old: "Set WARDYN_PUSH_HOLD_REMOVALS=false.",
		Applies: func(e upgradeEstate) bool {
			return e.PushHoldRemovals
		},
	},
	{
		Release: "0.11.0-rc.8", Name: "identity_narrowing_enforced",
		Changed: "Identity narrowing is enforced: a unit or group decider needs the host's egress_host grant to approve an egress host request, " +
			"and restrictions on every user type a sign-in matches apply. While a restriction names a user type other than a person's own, " +
			"a stale or truncated group snapshot refuses their launch or revive (groups_snapshot_stale) until they sign in again or mint a new API token.",
		Old: "Set WARDYN_IDENTITY_NARROWING=audit to record only; start with audit to read what enforce changes first.",
		Applies: func(e upgradeEstate) bool {
			return e.IdentityNarrowingEnforced
		},
	},
	{
		Release: "0.11.0-rc.10", Name: "cli_sign_in_require_code",
		Changed: "A CLI sign-in needs its code typed: the approve page no longer shows the code wardyn login prints, so the person types it there.",
		Old:     "Set WARDYN_CLI_SIGN_IN_REQUIRE_CODE=false.",
		Applies: func(e upgradeEstate) bool {
			return e.CLISignIn && e.CLISignInRequireCode
		},
	},
	{
		Release: "0.11.0-rc.10", Name: "secret_placeholders",
		Changed: "An env_secret or file_secret grant whose scope names a host reaches the sandbox as a placeholder, which the proxy fills only in the " +
			"Authorization header of a request to that host. A grant that misses a placeholder limit gets the value as before.",
		Old: "Set WARDYN_ENV_SECRET_PLACEHOLDERS=false or WARDYN_FILE_SECRET_PLACEHOLDERS=false.",
		Applies: func(e upgradeEstate) bool {
			return e.EnvSecretPlaceholders || e.FileSecretPlaceholders
		},
	},
	{
		Release: "0.11.0-rc.10", Name: "runner_secret_placeholders",
		Changed: "A runner_resident env_secret or file_secret grant whose scope names a host reaches a self-hosted runner, a person's or the organisation's, " +
			"as a placeholder, and its requests to that host leave from the organisation's network. A grant that misses a placeholder limit is delivered to the runner as before.",
		Old: "Set WARDYN_RUNNER_SECRET_PLACEHOLDERS=false.",
		Applies: func(e upgradeEstate) bool {
			return e.RunnerSecretPlaceholders && e.ClaimedRunners > 0
		},
	},
	{
		Release: "0.11.0-rc.10", Name: "proxy_response_scrub",
		Changed: "The run's proxy hides the exact bytes of a credential it holds when an upstream response echoes them, as <secret-hidden>; " +
			"a runner older than 0.10 is refused most new runs until it is upgraded.",
		Old: "Set WARDYN_PROXY_RESPONSE_SCRUB=false, for new dispatches.",
		Applies: func(e upgradeEstate) bool {
			return e.ScrubProxyResponses
		},
	},
	{
		Release: "0.11.0-rc.10", Name: "git_pat_broker_off_refused",
		Changed: "While WARDYN_GIT_PAT_BROKER is off, an operator's run whose git_pat would sit in the sandbox is refused, as a member's run already was.",
		Old:     "Set WARDYN_GIT_PAT_BROKER_OFF_REFUSED=false.",
		Applies: func(e upgradeEstate) bool {
			return e.GitPATBrokerOff && e.RefuseGitPATBrokerOff
		},
	},
	{
		Release: "0.11.0-rc.10", Name: "aws_sigv4_at_proxy",
		Changed: "Eligible Bedrock and AWS CLI lanes are re-signed at the proxy: a bedrock_sso lane or an AWS CLI component's lane gets a placeholder key pair " +
			"when the proxy can sign for all its AWS hosts. Some requests, such as presigned URLs, are then refused, and such runs are refused on runners older than 0.10.",
		Old: "Set WARDYN_AWS_SIGV4_AT_PROXY=off.",
		Applies: func(e upgradeEstate) bool {
			return e.BedrockSigV4Lane || e.AWSCLISigV4Lane
		},
	},
	{
		Release: "0.11.0-rc.11", Name: "provider_extra_headers_bound",
		Changed: "A model provider's extra_headers are sent only on a call to its gateway's configured host, port and scheme (or an alias host of it); " +
			"a direct call to another port or scheme of the gateway host no longer receives them. The /wardyn/llm/ route is unchanged.",
		Old: "Call the gateway on its configured base_url port and scheme.",
		Applies: func(e upgradeEstate) bool {
			return hasProviderExtraHeaders(e.Site)
		},
	},
	{
		Release: "0.11.0-rc.11", Name: "ui_forwarded_prefix",
		Changed: "Every request the UI-sandbox gateway relays to an app carries X-Forwarded-Prefix, the path the browser used up to the app's root " +
			"(/r/<run-id>/<app>, behind WARDYN_BASE_PATH in path mode). An app that trusts its proxy's prefix header and was also started with that path as its base path now gets the prefix twice.",
		Old: "No setting removes the header; an app that ignores it is unchanged, and an app that reads it should keep one source of its base path.",
		Applies: func(e upgradeEstate) bool {
			return e.UIGatewayOn
		},
	},
	{
		Release: "0.11.0-rc.11", Name: "model_usage_unknown_shape",
		Changed: "A model call on the brokered route or through an Azure Foundry gate to a path Wardyn does not parse is now recorded " +
			"as an uncounted call (unknown_shape) with its route template, so a run's uncounted calls can rise where they read 0, each such call " +
			"stores one more usage row, and on a runner whose audit spool is full such a call can be refused for lack of room for that row.",
		Old: "No setting restores only the old coverage. WARDYN_MODEL_USAGE=off stops recording these calls, and also stops every model " +
			"token count, on the run page, the API and wardyn_model_tokens_total.",
		Applies: func(e upgradeEstate) bool { return e.ModelUsageOn },
	},
	{
		Release: "0.11.0-rc.11", Name: "run_usage",
		Changed: "Runs record the CPU time and peak memory their sandbox used, read from outside it every 30 seconds " +
			"and once at teardown (Docker stats, the Kubernetes metrics API, or the runner), and the run start histogram " +
			"gains a confinement_class label.",
		Old:     "Set WARDYN_RUN_USAGE=off to stop the readings; the label stays.",
		Applies: func(e upgradeEstate) bool { return e.RunUsageOn },
	},
	{
		Release: "0.11.0-rc.11", Name: "otlp_spans_sampled",
		Changed: "The otlp audit sink marks the spans it builds from audit rows, and the log records carrying their ids, as sampled (W3C trace flag 01). " +
			"Where a Collector tail_sampling configuration has an unconditional trace_flags policy, it now keeps every trace containing a Wardyn span, " +
			"including a caller-correlated trace whose incoming traceparent was not sampled; before, no Wardyn span carried the flag.",
		Old: "Replace or scope the unconditional trace_flags policy, for example to the services that should keep it, and sample Wardyn's traces with a " +
			"string_attribute policy on the sink's service_name inside an and policy with a probabilistic one. A policy added beside an unconditional " +
			"trace_flags policy does not reduce what it keeps.",
		Applies: func(e upgradeEstate) bool { return e.OTLPSpans },
	},
	{
		Release: "0.11.0-rc.11", Name: "sandbox_java_trust",
		Changed: "Where a sandbox's image has a keytool, JAVA_TOOL_OPTIONS gains -Djavax.net.ssl.trustStore=/tmp/wardyn-java/truststore.p12 " +
			"(the JDK's default trust plus the run's CAs), and a JVM prints Picked up JAVA_TOOL_OPTIONS on stderr.",
		Old: "Set WARDYN_SANDBOX_JAVA_TRUST=false. For one image or command, name your own trust store on the java command line, " +
			"or as -Djavax.net.ssl.trustStore in JAVA_TOOL_OPTIONS, JDK_JAVA_OPTIONS or _JAVA_OPTIONS.",
		Applies: func(e upgradeEstate) bool { return !e.JavaTrustOff },
	},
	{
		Release: "0.11.0-rc.12", Name: "sandbox_java_proxy",
		Changed: "Where JAVA_TOOL_OPTIONS gains the Java trust store, it also gains the run's proxy properties (-Dhttp.proxyHost, " +
			"-Dhttp.proxyPort, -Dhttps.proxyHost, -Dhttps.proxyPort and -Dhttp.nonProxyHosts), so a JVM that Maven or Gradle forks uses the proxy.",
		Old: "Name a proxy property in JAVA_TOOL_OPTIONS, JDK_JAVA_OPTIONS or _JAVA_OPTIONS, and Wardyn adds none. " +
			"WARDYN_SANDBOX_JAVA_TRUST=false drops the proxy properties with the trust store.",
		Applies: func(e upgradeEstate) bool { return !e.JavaTrustOff },
	},
	{
		Release: "0.11.0-rc.12", Name: "run_trace_drop",
		Changed: "With features.run_tracing on, a run placed on a runner that cannot carry its trace starts without call tracing " +
			"instead of failing with runner_proxy_setting_unsupported; a run.trace.drop row names the cause.",
		Old: "None: such a run used to fail. To trace later runs, upgrade the runner, or name its proxy image " +
			"ghcr.io/cjohnstoniv/wardyn-proxy by tag, or a mirror's copy by the release digest once the runner runs 0.11.0-rc.12 or later.",
		Applies: func(e upgradeEstate) bool { return siteFeatureOn(e.Site, featureRunTracing) && e.ClaimedRunners > 0 },
	},
	{
		Release: "0.11.0-rc.12", Name: "run_trace_proxy_image",
		Changed: "A runner carries trace only when its caps also name the proxy image it proved trace on, and an 0.11.0-rc.11 runner names none. " +
			"With features.run_tracing on, a traced run placed on it starts without call tracing, with a run.trace.drop row whose cause is runner_version; " +
			"a revive or move of a traced run onto it is refused. Such a run stays untraced; the POST /runs warning names the cause and says the run stays untraced unless its runner can carry trace when the run is dispatched.",
		Old: "None: such a run used to carry its trace. Upgrade the runner to 0.11.0-rc.12, and later runs on it are traced.",
		Applies: func(e upgradeEstate) bool {
			return siteFeatureOn(e.Site, featureRunTracing) && e.ClaimedRC11Runners > 0
		},
	},
	{
		Release: "0.11.0-rc.12", Name: "k8s_recorded_output_stdout",
		Changed: "A recorded task run on a Kubernetes runner now streams on GET /runs/{id}/output/stream while it runs, and GET /runs/{id}/output serves it " +
			"as source stdout, complete once the capture is final, where it read source recording, always incomplete, after the run ended. " +
			"The output also sits unmasked in the agent container's log on its node until the pod is deleted, as an unrecorded run's does: " +
			"anyone with pods/log on the namespace can read it, not only pods/exec, and a cluster log collector may ship it off the node and keep it " +
			"after the pod is deleted. Before this change a recorded run's terminal output was in neither place. In the default stream mode, an agent image whose " +
			"wardyn-rec is older than this release makes no live copy: nothing streams and the output reads empty and incomplete, though a usable terminal recording " +
			"can still fill it after the run exits. Two kinds of image can keep an older wardyn-rec: a ref in WARDYN_AGENT_IMAGES that names an older image, " +
			"and a registered pre-wrapped image built FROM an older agent-base. A run started before the upgrade whose recording recovery is still pending " +
			"gets an output gap after it, because the server reads the runner's current capability.",
		Old: "Point any older WARDYN_AGENT_IMAGES ref at a current image, and rebuild registered pre-wrapped images on the current agent-base. " +
			"To read the output from the recording as before, set recording_output: recording-only in the policy (added in 0.11.0-rc.13) " +
			"only once every image the run can use has a wardyn-rec from 0.11.0-rc.13 or later: a task on an image whose wardyn-rec predates 0.11.0-rc.13 does not start, because that wardyn-rec rejects the -recording-only flag and runs nothing.",
		Applies: func(e upgradeEstate) bool {
			return (e.K8sExecutor || e.K8sRunners > 0) && e.RecordingStoreOn
		},
		MayApply: func(e upgradeEstate) string {
			if e.UnreportedRunners > 0 && e.RecordingStoreOn {
				return k8sUnreportedRunnerNote
			}
			return ""
		},
	},
	{
		Release: "0.11.0-rc.13", Name: "recovery_rehearsal_incomplete",
		Changed: "A recovery rehearsal that passed before can now end incomplete (exit 5): when a drive home its allocations or run holds name " +
			"is not in the set, or when the manifest was taken by an earlier release (it has no drive_homes_named).",
		Old:     "None: take the manifest again with this release.",
		Applies: func(upgradeEstate) bool { return false },
		MayApply: func(upgradeEstate) string {
			return "If you rehearse recovery with a manifest taken before this upgrade, the following applies; this server cannot see rehearsals."
		},
	},
	{
		Release: "0.11.0-rc.13", Name: "maven_proxy_settings",
		Changed: "The full image no longer ships ~/.m2/settings.xml: it adds its proxy default (wardyn-proxy:3128, ids wardyn-http and wardyn-https) " +
			"to Maven's packaged global settings, so a derived image that edits /home/agent/.m2/settings.xml must create it first. A run whose " +
			"workspace scan found Maven or Gradle, or that has no scan, gets a ~/.m2/settings.xml naming the run's proxy where none exists.",
		Old: "None: an existing ~/.m2/settings.xml stops Wardyn creating that file, but on the full image the global proxy entries still apply " +
			"unless that file overrides the ids wardyn-http and wardyn-https.",
		Applies: func(upgradeEstate) bool { return true },
	},
	{
		Release: "0.11.0-rc.13", Name: "secret_patterns_gitleaks_rules",
		Changed: "detect_secret_patterns also runs the 217 gitleaks v8.30.1 rules that apply to text: a block-mode policy blocks on what it blocked " +
			"before plus providers' prefixed tokens and keys, and the keyword-then-value and generic rules report at the new level info. " +
			"A span with more than a rule can judge is an incomplete rule pass, which blocks in block mode when the rule's severity is at or above " +
			"block_min_severity, whatever on_scanner_error says.",
		Old: "None: no setting runs the old catalog alone, and detect_secret_patterns: false turns off both. " +
			"The info findings block only where a policy sets block_min_severity: info.",
		Applies: func(e upgradeEstate) bool {
			a := e.Site.Assistant // an assistant run's own policy scans for secret patterns in block mode
			return e.SecretPatternPolicies || (a != nil && (a.Compose || a.Review))
		},
		MayApply: func(upgradeEstate) string { return inlinePolicyNote },
	},
	{
		Release: "0.11.0-rc.13", Name: "prefixed_token_fields",
		Changed: "Template fields, extra gateway headers and image records also refuse providers' prefixed tokens (GitLab, Anthropic, OpenAI, npm, " +
			"PyPI, SendGrid and others): a value stored before that a prefixed token matches is refused when it is next saved, " +
			"and an extra gateway header at proxy start.",
		Old:     "None: such a value has to come out of the field before it is saved again, and out of the header before the proxy starts.",
		Applies: func(upgradeEstate) bool { return true },
	},
	{
		Release: "0.11.0-rc.13", Name: "hybrid_key_exchange_links",
		Changed: "Links between Wardyn components (wardynd's internal listener, each proxy's control calls, the proxy's decision-sink session " +
			"with wardyn-runnerd and a replica's peer dial) require a hybrid post-quantum key exchange and refuse a peer that negotiates none. " +
			"Runners and proxies from v0.10.1 on offer one by default; a peer built with an explicit classical-only group list is refused.",
		Old: "None: a peer built with a classical-only group list has to offer X25519MLKEM768, SecP256r1MLKEM768 or SecP384r1MLKEM1024; " +
			"in Go's FIPS mode, one of the two SecP groups.",
		Applies: func(upgradeEstate) bool { return true },
	},
	{
		Release: "0.11.0-rc.13", Name: "ssh_gateway_no_group14_sha1",
		Changed: "The SSH gateway no longer offers diffie-hellman-group14-sha1. Under GODEBUG=fips140=on, the -fips image's default, " +
			"it offers no curve25519-sha256 or diffie-hellman-group14-sha256 either.",
		Old: "None: a client has to offer mlkem768x25519-sha256, curve25519-sha256, a NIST curve or diffie-hellman-group14-sha256.",
		Applies: func(e upgradeEstate) bool {
			return e.SSHGatewayOn
		},
	},
	{
		Release: "0.11.0-rc.13", Name: "redirect_url_parts_refused",
		Changed: "A redirect URL with userinfo, a query string or a fragment is refused on save, and a stored one is no longer used: a run goes on " +
			"without that redirect's mirror, config files and token, and such an ecosystem row's public registry hosts are denied on every run, " +
			"even under allow_all_egress.",
		Old: "None: save the redirect again with a plain URL, and rotate any registry credential ever put in a redirect URL. " +
			"A wardyn site-config set file or an MDM file that still holds such a URL is refused whole until it is changed.",
		Applies: func(e upgradeEstate) bool {
			return slices.ContainsFunc(e.Site.EgressRedirects, func(r types.EgressRedirect) bool { return unsafeRedirectReason(r) != "" })
		},
	},
	{
		Release: "0.11.0-rc.14", Name: "git_author_from_config",
		Changed: "Inside a task, a repository's own user.name and user.email, and the home's global ones, name the commit author instead of " +
			"the run's person. The run's person stays the default author, written at the start of git's XDG file instead of GIT_AUTHOR_*, " +
			"and the committer stays the run.",
		Old:     "None: where neither the repository's nor the home's git config sets user.name and user.email, the run's person is the author as before.",
		Applies: func(upgradeEstate) bool { return true },
	},
	{
		Release: "0.11.1", Name: "revived_task_unattended",
		Changed: "A revived task run that gains review paths from a restriction is marked unattended, so with push_rules.hold_unattended unset " +
			"the proxy refuses a push that would need review instead of holding it for an approval nobody is there to give.",
		Old: "Set push_rules.hold_unattended to hold to keep the hold.",
		Applies: func(e upgradeEstate) bool {
			return e.UnheldReviewPaths
		},
	},
	{
		Release: "0.11.2-rc.1", Name: "vm_run_meets_cc3_floor",
		Changed: "A virtual machine run meets a CC3 confinement floor or request with its own VM boundary: a macOS VM run on a Mac runner is no " +
			"longer refused for one, and the run is recorded CC3. The runner is still asked to accept it at the strongest class it offers, which " +
			"routes the run and does not change the VM's isolation.",
		Old: "Set confinement_floors.ignore_vm_boundary in the governance profile, or WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY " +
			"(chart runner.ignoreVMBoundary), to hold a VM run to its runner's container classes as before. A 0.11.1 server ignores " +
			"ignore_vm_boundary in a stored profile, and saving the profile there drops it: set it again after upgrading back.",
		Applies: func(e upgradeEstate) bool { return e.VMRunners > 0 && !e.IgnoreVMBoundary },
		MayApply: func(e upgradeEstate) string {
			if e.UnreportedRunners > 0 && !e.IgnoreVMBoundary {
				return vmUnreportedRunnerNote
			}
			return ""
		},
	},
	{
		Release: "0.11.2-rc.1", Name: "run_state_paused",
		Changed: "A paused run reads state PAUSED on GET /runs/{id} and GET /runs as soon as the pause has answered. The run is still stored " +
			"as RUNNING, and paused_at and paused_reason still carry the pause.",
		Old:     "None: read paused_at, or paused_reason, to tell a paused run from a running one, as before.",
		Applies: func(upgradeEstate) bool { return true },
	},
	{
		Release: "0.11.2-rc.1", Name: "component_tool_env_replaces",
		Changed: "An organisation component's plain config replaces GOTMPDIR, GOCACHE and GOMODCACHE where dispatch set them, and puts its " +
			"MAVEN_OPTS and GRADLE_OPTS options before dispatch's, so Wardyn's JVM proxy properties still win a conflict. The full agent image's " +
			"login profile now keeps a Go cache path already set, so the three paths need the refreshed image; an older image's login shell " +
			"still resets them.",
		Old:     "Take the variable out of the component's config to keep dispatch's value.",
		Applies: func(e upgradeEstate) bool { return e.ToolEnvComponent },
	},
	{
		Release: "0.11.2-rc.1", Name: "ssh_print_proxy_form",
		Changed: "With SSH tickets on, wardyn run ssh --print and --config show the wardyn run ssh-proxy form the connection itself uses, " +
			"instead of the key form. --json and --key are unchanged.",
		Old:     "None: pass --key to print the key form.",
		Applies: func(e upgradeEstate) bool { return e.SSHTickets },
	},
	{
		Release: "0.11.2-rc.2", Name: "k8s_class_canary_withdraws",
		Changed: "On Kubernetes, a confinement class the NetworkPolicy canary does not prove is withdrawn: it is no longer offered, and a create of it " +
			"is refused with the class and the reason, while the other classes keep starting. A create of a class not yet checked waits for its " +
			"first check. Only the general canary still refuses boot.",
		Old:     "None: fix what the canary reports for the class (the setup status row names it), and the class is offered again.",
		Applies: func(e upgradeEstate) bool { return e.K8sExecutor || e.K8sRunners > 0 },
		MayApply: func(e upgradeEstate) string {
			if e.UnreportedRunners > 0 {
				return k8sUnreportedRunnerNote
			}
			return ""
		},
	},
	{
		Release: "0.11.2-rc.2", Name: "service_token_expiring_audit",
		Changed: "A service identity's API token gets one service_identity.token.expiring audit row 14 days before it expires, written once per " +
			"token by an hourly sweep on the sweeper leader. No notice is sent unless a channel sets service_token_expiring.",
		Old:     "Set WARDYN_SERVICE_TOKEN_EXPIRY_WARN_DAYS=0 (flag -service-token-expiry-warn-days) to turn it off.",
		Applies: func(e upgradeEstate) bool { return e.ServiceTokenWarn },
	},
	{
		Release: "0.12.0-rc.1", Name: "aws_signin_server",
		Changed: "An AWS sign-in for a bedrock_sso model provider or an AWS CLI component runs in wardynd, with no sign-in sandbox: wardynd asks " +
			"AWS IAM Identity Center for the link and code, and needs to reach oidc.<region>.amazonaws.com and portal.sso.<region>.amazonaws.com itself.",
		Old:     "Set WARDYN_AWS_SIGNIN=sandbox.",
		Applies: func(e upgradeEstate) bool { return e.AWSSignInServer && e.AWSSignInDoor },
	},
	{
		Release: "0.12.0-rc.1", Name: "groundtruth_node_counters",
		Changed: "The wardyn_groundtruth_*_total counters on /metrics are one series per node. Each carries a node label (empty for the Compose " +
			"sensor) and keeps its last value while the node is listed, up to 7 days after its last beat, so a dashboard or alert on a bare name " +
			"now reads one series per node.",
		Old: "None: read the new wardyn_groundtruth_observed_live, wardyn_groundtruth_dropped_live, wardyn_groundtruth_dropped_unmapped_live or " +
			"wardyn_groundtruth_observed_by_kind_live{kind} gauge for the sum over the live nodes, or sum by (...) over the counters. " +
			"The same applies to the OTLP metrics export.",
		Applies: func(e upgradeEstate) bool { return e.GroundtruthSeries },
	},
	{
		Release: "0.12.0-rc.1", Name: "own_mcp_server_keys",
		Changed: "A person's own MCP server's tools are mcp__own-<name>__<tool> in runs created after the upgrade. A person's rules and walls " +
			"that name such a server's tools as mcp__<name>__<tool> no longer apply to it in those runs; organisation MCP servers keep their " +
			"names, and a run created before the upgrade keeps its names. An organisation MCP server whose key starts own- is in the " +
			"namespace of people's own servers until it is renamed, and saving it again asks for another name.",
		Old: "None: change the rules and walls to the new name, and rename every organisation MCP server whose key starts own- " +
			"(a name that starts with the word Own).",
		Applies: func(e upgradeEstate) bool { return e.OwnPrefixedOrgMCP },
		MayApply: func(e upgradeEstate) string {
			if e.CustomComponentOpen {
				return ownMCPUnseenNote
			}
			return ""
		},
	},
	{
		Release: "0.12.0-rc.1", Name: "upstream_proxy_unresolved_refused",
		Changed: "A run stops when the site's upstream proxy cannot be resolved. With upstream_proxy_url or upstream_proxy_secret_ref set and " +
			"no http:// proxy URL the proxy can load, a new run is failed and a revive is refused with upstream_proxy_unresolved: a secret " +
			"that cannot be read or does not exist, a reserved secret name, no secret store, or a value that is not a loadable http:// URL. " +
			"The run.upstream_proxy.resolve audit row names the reason.",
		Old:     "None: check Site settings, the upstream proxy URL or that its secret exists and holds an http:// URL with a host and port.",
		Applies: func(e upgradeEstate) bool { return e.UpstreamProxyUnresolved },
	},
}

// ownMCPUnseenNote opens the own-server entry where no organisation server key is known to start own-: a person's own MCP server,
// saved or defined on a run, is not listed by this server.
const ownMCPUnseenNote = "A person's own MCP server, saved or defined on a run, is not listed by this server; if anyone has one, " +
	"the following applies to the tool rules and walls that name it."

// vmUnreportedRunnerNote opens the VM entry when only a runner that has not reported here may offer virtual machines.
const vmUnreportedRunnerNote = "At least one claimed runner has not reported to this server (it may be offline, or connected to another replica), " +
	"so whether it offers virtual machines is unknown here; if this runner does, the following applies to its VM runs."

// toolEnvNames are the variables the 0.11.2 change lets an organisation component's plain config set over dispatch's value.
var toolEnvNames = []string{"GOTMPDIR", "GOCACHE", "GOMODCACHE", "MAVEN_OPTS", "GRADLE_OPTS"}

// toolEnvComponent reports whether an organisation component's plain config names a variable of toolEnvNames.
func (s *Server) toolEnvComponent(ctx context.Context) (bool, error) {
	cs, ok := s.cfg.Store.(store.ComponentStore)
	if !ok {
		return false, nil
	}
	rows, err := cs.ListComponents(ctx, "")
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(c types.Component) bool {
		return c.Owner == "" && slices.ContainsFunc(toolEnvNames, func(n string) bool { _, set := c.Definition.Config[n]; return set })
	}), nil
}

// ownPrefixedOrgMCP reports whether an organisation MCP component's server key starts with mcpOwnKeyPrefix, as orgMCPKeyFree
// refuses a save to.
func (s *Server) ownPrefixedOrgMCP(ctx context.Context) (bool, error) {
	cs, ok := s.cfg.Store.(store.ComponentStore)
	if !ok {
		return false, nil
	}
	rows, err := cs.ListComponents(ctx, "")
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(c types.Component) bool {
		return c.Owner == "" && c.Definition.MCP != nil && strings.HasPrefix(mcpSlug(c.Name), mcpOwnKeyPrefix)
	}), nil
}

// siteUpstreamProxyFails reports whether the site names an upstream proxy that dispatch would refuse a run for: the
// same resolution as dispatch's, read as a status read.
func (s *Server) siteUpstreamProxyFails(ctx context.Context, site types.SiteConfig) bool {
	if site.UpstreamProxyURL == "" && site.UpstreamProxySecretRef == "" {
		return false
	}
	var getSecret func(context.Context, string) ([]byte, error)
	if s.cfg.Secrets != nil {
		sec := s.cfg.Secrets.For("")
		getSecret = func(ctx context.Context, name string) ([]byte, error) {
			return sec.Get(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), name)
		}
	}
	_, why := resolveUpstreamProxyURL(ctx, site.UpstreamProxyURL, site.UpstreamProxySecretRef, getSecret)
	return why != ""
}

// secretPatternsOn reports whether li runs the secret-pattern catalog.
func secretPatternsOn(li *types.LLMInspectionSpec) bool {
	return li != nil && li.DetectSecretPatterns && llmModeOn(li.Mode)
}

// unheldReviewPaths reports whether a push-rules block names review paths without hold_unattended: hold.
func unheldReviewPaths(paths []string, hold string) bool {
	return len(paths) > 0 && hold != types.HoldUnattendedHold
}

// overlayUnheldReviewPaths is unheldReviewPaths for a restriction's or a composed unit's push-rules overlay.
func overlayUnheldReviewPaths(p *types.PushRulesOverlay) bool {
	if p == nil || p.RequireReviewPaths == nil {
		return false
	}
	hold := ""
	if p.HoldUnattended != nil {
		hold = *p.HoldUnattended
	}
	return unheldReviewPaths(*p.RequireReviewPaths, hold)
}

func hasEnabledProvider(sc types.SiteConfig, kind types.ModelProviderKind) bool {
	if sc.ModelProviders == nil {
		return false
	}
	for _, p := range sc.ModelProviders.Providers {
		if p.Kind == kind && !p.Disabled {
			return true
		}
	}
	return false
}

// hasProviderExtraHeaders reports whether some enabled provider in sc sets extra_headers (only a custom_endpoint can).
func hasProviderExtraHeaders(sc types.SiteConfig) bool {
	if sc.ModelProviders == nil {
		return false
	}
	return slices.ContainsFunc(sc.ModelProviders.Providers, func(p types.ModelProvider) bool {
		return !p.Disabled && len(p.ExtraHeaders) > 0
	})
}

// changedDefaults returns the entries newer than previous whose Applies holds on e.
func changedDefaults(registry []defaultChange, previous string, e upgradeEstate) []defaultChange {
	var out []defaultChange
	for _, d := range registry {
		if !releaseNewer(d.Release, previous) {
			continue
		}
		if d.Applies(e) {
			out = append(out, d)
		} else if d.MayApply != nil {
			if note := d.MayApply(e); note != "" {
				d.Changed = note + " " + d.Changed // d is a copy: the registry keeps its own text
				out = append(out, d)
			}
		}
	}
	return out
}

// defaultsChangedCheck grades the defaults_changed row. It is information, never a warning: each
// entry is a choice the release made that the operator may keep, and the row stays until the next
// upgrade.
func defaultsChangedCheck(previous string, changed []defaultChange) (SetupCheck, bool) {
	if len(changed) == 0 {
		return SetupCheck{}, false
	}
	noun := "defaults"
	if len(changed) == 1 {
		noun = "default"
	}
	detail := []string{fmt.Sprintf("Since %s, %d %s changed in a way that reaches this deployment's configuration.", previous, len(changed), noun)}
	fix := []string{"For the old behaviour:"}
	for _, d := range changed {
		detail = append(detail, fmt.Sprintf("%s %s: %s", d.Release, d.Name, d.Changed))
		fix = append(fix, fmt.Sprintf("%s: %s", d.Name, d.Old))
	}
	return SetupCheck{ID: "defaults_changed", Label: "Defaults changed by this upgrade", Status: "info",
		Detail: strings.Join(detail, " "), Fix: strings.Join(fix, " ")}, true
}

// releaseTips is the newest migration each release before deployment_versions shipped (migration
// 0190), oldest first, read from the release tags. It places a deployment's first record: the
// newest migration the database held before is the newest one its previous release shipped. It
// never grows: every later upgrade finds the release it ran before in deployment_versions.
var releaseTips = []struct{ release, tip string }{
	{"0.8.8", "0132_run_pause_settles.sql"},
	{"0.8.9", "0137_run_components.sql"},
	{"0.9.0", "0177_member_drives.sql"},
	{"0.9.1", "0179_runner_arch.sql"},
	{"0.9.2", "0179_runner_arch.sql"},
	{"0.9.3-rc.1", "0179_runner_arch.sql"},
	{"0.9.3-rc.2", "0180_run_recording.sql"},
}

// releaseForMigration is the oldest release whose newest migration is the latest one at or before
// prior. Releases that shipped the same newest migration cannot be told apart, so the oldest is
// taken and the row may name a change the deployment already had, never miss one. A database older
// than 0.8.8 places as 0.8.8, which lists the same entries.
func releaseForMigration(prior string) string {
	best := releaseTips[0]
	for _, r := range releaseTips {
		if r.tip <= prior && r.tip > best.tip {
			best = r
		}
	}
	return best.release
}

// previousRelease is the release this deployment ran before current, and false when there is none
// to compare with: no record yet, or a fresh database. A first record takes the newer of the release
// placed by the prior migration and the release that last started a run here.
func previousRelease(o store.UpgradeOrigin, current string) (string, bool) {
	switch {
	case !o.Recorded:
		return "", false
	case o.Previous != "":
		return o.Previous, true
	case o.PriorMigration == "":
		return "", false
	}
	prev := releaseForMigration(o.PriorMigration)
	if releaseNewer(o.LastRunRelease, prev) && releaseNewer(current, o.LastRunRelease) {
		prev = o.LastRunRelease
	}
	return prev, true
}

// releaseNewer reports whether release a is newer than b. A release is MAJOR.MINOR.PATCH with an
// optional -rc.N, which sorts before the release itself; anything else is never newer.
func releaseNewer(a, b string) bool {
	pa, okA := parseRelease(a)
	pb, okB := parseRelease(b)
	if !okA || !okB {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

// parseRelease reads MAJOR.MINOR.PATCH[-rc.N] as four numbers; the fourth is N, or a value above any
// N for a release with no -rc.
func parseRelease(v string) ([4]int, bool) {
	var out [4]int
	core, rc, hasRC := strings.Cut(v, "-rc.")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	out[3] = int(^uint(0) >> 1)
	if hasRC {
		n, err := strconv.Atoi(rc)
		if err != nil || n < 0 {
			return out, false
		}
		out[3] = n
	}
	return out, true
}

// upgradeEstate reads the configuration the registry and the self_host_runner_grant row ask about.
// Any read that fails leaves both rows out (false): nothing is guessed.
func (s *Server) upgradeEstate(ctx context.Context, site types.SiteConfig) (upgradeEstate, bool) {
	e := upgradeEstate{Site: site, RecordingStoreOn: s.cfg.RecordingStore != nil, RunMaxAge: s.cfg.RunMaxAge, AWSSSOProxyInject: s.cfg.AWSSSOProxyInject,
		IdentityNarrowingEnforced: identityNarrowingEnforced(),
		CLISignIn:                 s.cliStore() != nil, CLISignInRequireCode: s.cfg.CLISignIn.RequireCode,
		PushHoldRemovals: s.cfg.PushHoldRemovals, ScrubProxyResponses: s.cfg.ScrubProxyResponses,
		JavaTrustOff:          !s.cfg.SandboxJavaTrust,
		EnvSecretPlaceholders: s.cfg.EnvSecretPlaceholders, FileSecretPlaceholders: s.cfg.FileSecretPlaceholders,
		RunnerSecretPlaceholders: s.cfg.RunnerSecretPlaceholders,
		GitPATBrokerOff:          s.cfg.DisableGitPATBroker, RefuseGitPATBrokerOff: s.cfg.RefuseGitPATBrokerOff,
		UIGatewayOn:      s.uiGatewayEnabled(),
		ModelUsageOn:     !s.cfg.ModelUsageOff,
		RunUsageOn:       s.usageOn(),
		OTLPSpans:        s.cfg.TraceSpans,
		SSHGatewayOn:     s.cfg.SSHListenAddr != "" && len(s.cfg.SSHHostKey) > 0,
		IgnoreVMBoundary: s.cfg.IgnoreVMBoundary,
		ServiceTokenWarn: s.cfg.ServiceTokenWarnDays > 0,
		SSHTickets:       s.cfg.SSHTickets,
		AWSSignInServer:  s.cfg.AWSSignInServer,
	}
	// The k8s driver reads WARDYN_K8S_RUN_SERVICE when it registers, and boot exits on a value that is
	// not a boolean; it is read here only where that driver is this server's executor.
	if slices.Contains(s.configuredExecutors(), "k8s") {
		e.K8sExecutor = true
		e.K8sRunService = cliutil.EnvBool("WARDYN_K8S_RUN_SERVICE", true)
	}
	fail := func(what string, err error) (upgradeEstate, bool) {
		slog.WarnContext(ctx, "wardynd: setup status: "+what, slog.Any("err", err))
		return upgradeEstate{}, false
	}
	if err := s.runnerEstate(ctx, &e); err != nil {
		return fail("list runners", err)
	}
	// A store that keeps no boot record (store.PG always does; some test doubles do not) can show only
	// the grant row, which needs a claimed runner: stop before the grant reads.
	if _, versioned := s.cfg.Store.(store.DeploymentVersionStore); !versioned && e.ClaimedPersonal == 0 {
		return upgradeEstate{}, false
	}
	if ps, ok := s.cfg.Store.(store.RunnerPoolStore); ok {
		d, err := ps.GetRunnerPoolOrgDefaults(ctx)
		if err != nil {
			return fail("read runner pool defaults", err)
		}
		e.OrgRecording = d.Recording
	}
	restricted, err := s.cfg.Store.ListCapabilityRestrictions(ctx)
	if err != nil {
		return fail("list capability restrictions", err)
	}
	e.SelfHostRestricted = restricted[capFeature][featureSelfHostRunner]
	enf, err := s.cfg.Store.GetCapabilityEnforcement(ctx)
	if err != nil {
		return fail("read capability enforcement", err)
	}
	grants, err := s.cfg.Store.ListCapabilityGrants(ctx)
	if err != nil {
		return fail("list capability grants", err)
	}
	componentDenied, componentAllowed := false, false
	for _, g := range grants {
		if g.Capability != capFeature {
			continue
		}
		if g.Value == featureSelfHostRunner {
			e.SelfHostNamed = true
		}
		if g.SubjectType == types.CapabilitySubjectAll && (g.Value == featureCustomComponent || g.Value == capWildcard) {
			componentDenied = componentDenied || g.Effect == types.CapabilityDeny
			componentAllowed = componentAllowed || g.Effect == types.CapabilityAllow
		}
	}
	e.CustomComponentOpen = !componentDenied && (!enf[capFeature] || componentAllowed)
	// Only the defaults row asks about policies, units and restrictions, and it shows only with a boot record.
	if _, versioned := s.cfg.Store.(store.DeploymentVersionStore); versioned {
		if what, err := s.policyEstate(ctx, &e); err != nil {
			return fail(what, err)
		}
	}
	if e.BedrockSigV4Lane, e.AWSCLISigV4Lane, err = s.awsSigV4Lanes(ctx, site); err != nil {
		return fail("list organisation components", err)
	}
	// Read only where the entry can apply: with the server sign-in on.
	if e.AWSSignInServer {
		if e.AWSSignInDoor, err = s.awsSignInDoor(ctx, site); err != nil {
			return fail("list organisation components", err)
		}
	}
	// A store with no per-node sensor rows keeps no sensor record to read, as the metrics scrape reads it.
	if _, ok := s.cfg.Store.(store.GroundtruthSensorStore); ok {
		e.GroundtruthSeries = len(s.groundtruthCountNodes(ctx)) > 0
	}
	e.UpstreamProxyUnresolved = s.siteUpstreamProxyFails(ctx, site)
	return e, true
}

// awsSignInDoor reports whether an enabled bedrock_sso provider or an organisation AWS CLI component exists:
// each has an AWS sign-in.
func (s *Server) awsSignInDoor(ctx context.Context, site types.SiteConfig) (bool, error) {
	if site.ModelProviders != nil && slices.ContainsFunc(site.ModelProviders.Providers, func(p types.ModelProvider) bool {
		return p.Kind == types.ModelProviderBedrockSSO && !p.Disabled
	}) {
		return true, nil
	}
	cs, ok := s.cfg.Store.(store.ComponentStore)
	if !ok {
		return false, nil
	}
	rows, err := cs.ListComponents(ctx, "")
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(c types.Component) bool {
		snap := types.RunComponent{ComponentID: &c.ID, Definition: c.Definition}
		return c.Owner == "" && runComponents{attached: []attachedComponent{{snapshot: snap}}}.awsCLI() != nil
	}), nil
}

// runnerEstate counts the claimed runners the estate fields ask about.
func (s *Server) runnerEstate(ctx context.Context, e *upgradeEstate) error {
	rs, ok := s.cfg.Store.(store.RunnerStore)
	if !ok {
		return nil
	}
	runners, err := rs.ListRunners(ctx)
	if err != nil {
		return err
	}
	for _, r := range runners {
		if r.State != types.RunnerClaimed {
			continue
		}
		e.ClaimedRunners++
		if caps, ok := s.runnerLastCaps(r.ID); !ok {
			e.UnreportedRunners++
		} else if caps.EndsUnkept {
			e.K8sRunners++
		} else if caps.LinuxVM != nil || caps.WindowsVM != nil || caps.MacOSVM != nil {
			e.VMRunners++
		}
		if runner.ReleaseAtLeast(r.Version, "0.11.0-rc.11") && !runner.ReleaseAtLeast(r.Version, "0.11.0-rc.12") {
			e.ClaimedRC11Runners++
		}
		if r.OwnerKind != types.RunnerOwnerOrg {
			e.ClaimedPersonal++
		}
	}
	return nil
}

// policyEstate sets the estate fields that policies, units, restrictions and organisation components decide. A failed read
// returns what it was reading and its error.
func (s *Server) policyEstate(ctx context.Context, e *upgradeEstate) (string, error) {
	policies, err := s.cfg.Store.ListPolicies(ctx)
	if err != nil {
		return "list policies", err
	}
	units, err := s.unitRowsForWrite(ctx)
	if err != nil {
		return "list governance units", err
	}
	var restrictions []types.Restriction
	if rs, ok := s.cfg.Store.(store.RestrictionStore); ok {
		if restrictions, err = rs.ListRestrictions(ctx); err != nil {
			return "list restrictions", err
		}
	}
	e.SecretPatternPolicies = secretPatternsOn(s.cfg.DefaultPolicy.LLMInspection) ||
		slices.ContainsFunc(policies, func(p types.RunPolicy) bool { return secretPatternsOn(p.Spec.LLMInspection) })
	for _, u := range units {
		e.SecretPatternPolicies = e.SecretPatternPolicies || secretPatternsOn(u.Ceiling.LLMInspection) ||
			(u.Overlay != nil && secretPatternsOn(u.Overlay.LLMInspection))
	}
	for _, r := range restrictions {
		e.UnheldReviewPaths = e.UnheldReviewPaths || overlayUnheldReviewPaths(r.Spec.PushRules)
	}
	if e.ToolEnvComponent, err = s.toolEnvComponent(ctx); err != nil {
		return "list organisation components", err
	}
	if e.OwnPrefixedOrgMCP, err = s.ownPrefixedOrgMCP(ctx); err != nil {
		return "list organisation components", err
	}
	return "", nil
}

// awsSigV4Lanes reports whether an enabled bedrock_sso provider, and an organisation AWS CLI row,
// has a lane dispatch would re-sign at the proxy. Each is judged by dispatch's awsSigV4Lane on the
// hosts dispatch would hand it. With no host it stops at the first shared switch that is off, else at
// no_aws_host: only then are the lanes worth judging and the component rows worth reading.
func (s *Server) awsSigV4Lanes(ctx context.Context, site types.SiteConfig) (bedrock, cli bool, err error) {
	if _, why := s.awsSigV4Lane(nil); why.Code != awsSigV4WhyNoAWSHost {
		return false, false, nil
	}
	signs := func(hosts []string) bool { _, why := s.awsSigV4Lane(hosts); return why.Code == "" }
	if site.ModelProviders != nil {
		bedrock = slices.ContainsFunc(site.ModelProviders.Providers, func(p types.ModelProvider) bool {
			return p.Kind == types.ModelProviderBedrockSSO && !p.Disabled && signs(gatewaySignedHosts(providerBedrockHosts(p), bedrockSSOGatewayOf(p)))
		})
	}
	cs, ok := s.cfg.Store.(store.ComponentStore)
	if !ok {
		return bedrock, false, nil
	}
	rows, err := cs.ListComponents(ctx, "")
	if err != nil {
		return false, false, err
	}
	// The row as a run would attach it: awsCLI keeps an organisation row that runs the AWS CLI, with
	// the hosts dispatch re-signs on.
	cli = slices.ContainsFunc(rows, func(c types.Component) bool {
		snap := types.RunComponent{ComponentID: &c.ID, Owner: c.Owner, SelfDefined: c.Owner != "", Definition: c.Definition}
		row := runComponents{attached: []attachedComponent{{snapshot: snap}}}.awsCLI()
		return row != nil && signs(row.Hosts)
	})
	return bedrock, cli, nil
}

// upgradeChecks is the self_host_runner_grant and defaults_changed rows, in that order, for an operator.
func (s *Server) upgradeChecks(ctx context.Context, site types.SiteConfig) []SetupCheck {
	e, ok := s.upgradeEstate(ctx, site)
	if !ok {
		return nil
	}
	var out []SetupCheck
	if chk, ok := selfHostGrantCheck(e); ok {
		out = append(out, chk)
	}
	if chk, ok := s.defaultsChangedRow(ctx, e); ok {
		out = append(out, chk)
	}
	return out
}

// defaultsChangedRow is the defaults_changed row: left out with no boot record, on a fresh database,
// or when no entry newer than the previous release applies here.
func (s *Server) defaultsChangedRow(ctx context.Context, e upgradeEstate) (SetupCheck, bool) {
	vs, ok := s.cfg.Store.(store.DeploymentVersionStore)
	if !ok {
		return SetupCheck{}, false
	}
	o, err := vs.UpgradeOrigin(ctx, version.Version)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: setup status: read deployment versions", slog.Any("err", err))
		return SetupCheck{}, false
	}
	prev, ok := previousRelease(o, version.Version)
	if !ok {
		return SetupCheck{}, false
	}
	return defaultsChangedCheck(prev, changedDefaults(defaultChanges, prev, e))
}
