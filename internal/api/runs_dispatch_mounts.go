// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// buildRunMounts assembles the sandbox bind mounts.
//
// Host bind mounts: copy the resolved POLICY's WorkspaceMounts into the spec.
// Mounts may be authored on a stored policy (admin-gated policy CRUD) OR
// INLINE on the create request by an admin / SSO-gated human operator
// (createRunRequest.InlinePolicy) — both flow through the SAME resolved
// RunPolicySpec here, so this is still the only path that populates
// spec.Mounts. They are NEVER chosen by the in-sandbox agent: the agent-run
// entrypoint has no access to this surface, so a prompt-injected agent can
// never pick a host mount (invariants 1 & 3). Every mount was already
// deny-list-validated by runner.ValidateMount at policy-write/inline-validate
// time (validatePolicySpec); the docker driver re-validates it
// defense-in-depth at sandbox-create time. runner.ValidateMount is unchanged.
// Extracted verbatim from dispatchRun.
//
// member is the run's member-mount posture (userMountPosture, workspace_refs.go).
// Its Sources decide which binds carry runner.Mount.MemberAuthored — the flag the
// driver's bind-time within-roots check keys on. Everything NOT in that set is
// operator/Wardyn-authored (the blessed credential mounts copied from the
// ceiling, an operator-owned workspace's dir) and
// lives under no member root by construction, so stamping it would refuse the
// very credential mounts a member-owned workspace's model run needs. The zero
// posture (every operator run) stamps nothing.
func buildRunMounts(policy types.RunPolicySpec, member userMountPosture) []runner.Mount {
	var mounts []runner.Mount
	for _, wm := range policy.WorkspaceMounts {
		// The retired host ~/.claude subscription mount never reaches a sandbox:
		// validatePolicySpec refuses it on every write, and a policy row stored
		// before that is dropped here as well as by the provider path's strip.
		if wm.Target == claudeCredTarget || wm.Target == claudeCredJSONTarget {
			continue
		}
		// The reserved drive targets (the drive and its two roots), re-checked on the stored policy. Every
		// AUTHORING seam refuses /home/agent/drive (validatePolicySpec,
		// validateWorkspaceSource, seedRequestWorkspace, wireWorkspaceSource) —
		// and none of them ran on a policy row written BEFORE the reservation
		// existed. resolvePolicy hands a stored spec to dispatch verbatim, so
		// such a row arrived here intact, and the driver's own gate then
		// refused the whole CreateSandbox: not the bind, the RUN. Every run
		// under that policy failed at STARTING with "denied workspace mount …:
		// target /home/agent/drive is reserved for the user drive" as its
		// failure_hint — a sentence about an internal reservation, handed to a
		// member, for a policy an operator wrote long before the rule.
		//
		// Dropped, not refused, which is buildRepoRecords' choice for the same
		// row on the repo side (runs_scm.go) and the same reasoning: the bind
		// is UNPERFORMABLE either way — the driver will not do it — so the only
		// question is whether the run comes up with one fewer mount or does not
		// come up at all. And it is the one direction that cannot lose data:
		// the target is the member's own drive, so a bind there would either be
		// shadowed by their drive or land in an empty directory.
		//
		// Loud, for the reason the repo-side collision is loud: the operator has
		// a policy row to fix and nothing else will tell them. The LOG is the
		// audience — this seam has no run warnings channel, and the member has
		// nothing to do about an operator's stored row.
		if runner.AuthoredTargetReserved(wm.Target) {
			slog.Warn("wardynd: stored policy binds a reserved drive target; dropping that mount",
				slog.String("source", wm.Source), slog.String("target", wm.Target))
			continue
		}
		mounts = append(mounts, runner.Mount{
			Source: wm.Source,
			Target: wm.Target,
			// Safe default: omitted read_only => read-only. RW only on explicit
			// read_only=false in the policy.
			ReadOnly: wm.ReadOnlyOrDefault(),
			// Keyed on SOURCE, the same key validateWorkspaceSources resolves the
			// owning workspace by — so a bind is member-authored here exactly when
			// the run-create gate treated it as member-authored.
			MemberAuthored: member.Sources[wm.Source],
			BoundRunner:    boundRunnerOf(member, wm.Source),
		})
	}
	return mounts
}

// boundRunnerOf is the runner member binds a folder at src to, "" for none.
func boundRunnerOf(member userMountPosture, src string) string {
	if rid, ok := member.Bound[src]; ok {
		return rid.String()
	}
	return ""
}

// resolveRunUpstreamProxy resolves the operator-wide upstream/corp proxy
// (site-config → ProxyConfig.UpstreamProxyURL). A locked-down corporate network
// may give the sandbox host NO direct internet route at all — the operator
// configures the corp CONNECT-proxy URL via PUT /api/v1/site-config either as a
// plain site_config.UpstreamProxyURL or (when it carries a credential) as
// site_config.UpstreamProxySecretRef naming the secret holding it;
// resolveUpstreamProxyURL prefers the plain URL when set. The resolved
// cred-bearing URL lands in the sidecar's rendered config, the SAME posture as
// RunToken: the proxy's memory and the run's sealed stored config (#1176),
// never on the sandbox side, masked from decision-log/stdout by the proxy — a deliberate,
// already-documented tradeoff (see runner.ProxyConfig.UpstreamProxyURL), not a
// new one. Fail SAFE: neither field configured, an unresolvable secret, a
// non-http URL, or a URL the sidecar itself would refuse (from either source —
// resolveUpstreamProxyURL runs the sidecar's OWN parser,
// proxy.ValidUpstreamProxyURL, not a narrower copy of it; in practice a port
// outside 1-65535 or a missing host) all return "" (direct egress, today's
// behavior) plus an audit event; none of them fail the run, crash dispatch, or
// ship a config that exits the wardyn-proxy sidecar 1 at startup — the sidecar
// exiting at container start would take the run's whole egress path with it
// instead of degrading to this audited fallback. The exception is a URL refused
// for its host's spelling alone (upstreamURLHostRefused): it is returned with
// the failure audited, so the sidecar refuses its config and the run stops
// rather than going around the proxy the operator named.
// Extracted verbatim from dispatchRun.
//
// noHop is why the run has no upstream hop whatever the site config holds (upstreamNoHopReason), or "": none is
// resolved, no secret is read, and the row says so with that reason.
func (s *Server) resolveRunUpstreamProxy(ctx context.Context, runID uuid.UUID, siteCfg types.SiteConfig, siteCfgErr error, noHop string) string {
	if noHop != "" {
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.upstream_proxy.resolve",
			runID.String(), "success", mustJSON(map[string]any{"in_effect": false, "reason": noHop})))
		return ""
	}
	if siteCfgErr != nil {
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.upstream_proxy.resolve",
			runID.String(), "failure", mustJSON(map[string]any{"in_effect": false, "reason": "site-config-read-error"})))
		return ""
	}
	if siteCfg.UpstreamProxyURL == "" && siteCfg.UpstreamProxySecretRef == "" {
		// Recorded too, so "no upstream configured" is told apart from "the event is missing".
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.upstream_proxy.resolve",
			runID.String(), "success", mustJSON(map[string]any{"in_effect": false, "reason": "not-configured"})))
		return ""
	}
	var getSecret func(context.Context, string) ([]byte, error)
	if s.cfg.Secrets != nil {
		// Operator namespace ONLY: the upstream proxy's own address is
		// never run through VetHost/the private-IP guard — it is expected to be
		// a private corp-network hop and CONNECTed to directly (the guard binds
		// only the NAME of the destination the upstream is asked to
		// dial, never the upstream's own address) — so a member-substitutable
		// secret here would let a member redirect every run's egress to a
		// server of their own choosing with no SSRF guard on that hop at all,
		// not merely widen what a vetted destination allows.
		// A closure, not the method value: the read carries its purpose
		// (the Audited store refuses a read without one), and the read guard
		// can see it.
		sec := s.cfg.Secrets.For("")
		getSecret = func(ctx context.Context, name string) ([]byte, error) {
			return sec.Get(secretstore.WithPurpose(ctx, secretstore.PurposeDispatch), name)
		}
	}
	detail := map[string]any{
		"secret_ref": siteCfg.UpstreamProxySecretRef, "url_configured": siteCfg.UpstreamProxyURL != "",
	}
	resolved, failReason := resolveUpstreamProxyURL(ctx, siteCfg.UpstreamProxyURL, siteCfg.UpstreamProxySecretRef, getSecret)
	if failReason != "" {
		detail["reason"] = failReason
		detail["in_effect"] = false
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.upstream_proxy.resolve",
			runID.String(), "failure", mustJSON(detail)))
		return resolved // "" (direct egress), or a URL refused for its host's spelling, which stops the run
	}
	detail["in_effect"] = resolved != ""
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.upstream_proxy.resolve",
		runID.String(), "success", mustJSON(detail)))
	return resolved
}

// envEnabled reports whether an operator env-toggle named by env is truthy
// (1/true/yes/on, case-insensitive; 0/false/no/off is false), via
// cliutil.EnvBool (#202). Unset/empty is false. It runs per request, so the
// name must be listed in envToggles: that list is what makes a garbage value
// a boot refusal instead of an exit 2 on the first request that reads it.
func envEnabled(env string) bool {
	return cliutil.EnvBool(env, false)
}

// envAllowAgentTelemetry lets agent-CLI telemetry through; see buildBaseSandboxEnv.
const envAllowAgentTelemetry = "WARDYN_ALLOW_AGENT_TELEMETRY"

// envMacOSVMs turns on macOS VM sandboxes (machine_kind macos_vm). Off, the default, create refuses the
// kind (machineKindRefusal) and the console is told the option is off (SetupFeatures.MacOSVMs), so
// nothing else about a run changes.
const envMacOSVMs = "WARDYN_MACOS_VMS"

// envSupportSessions turns on support sessions: a super admin may ask to help inside someone else's running run,
// and that run's owner may accept (support_grant.go). Off, the default, a request or an accept is refused with
// 409 support_disabled, every open help session closes at its next re-check, the sweep ends open grants as
// support_off, and the console is told the option is off (SetupFeatures.SupportSessions).
const envSupportSessions = "WARDYN_SUPPORT_SESSIONS"

// envAttachForward turns on port forwarding over the organisation (attach_forward.go): GET /runs/{id}/attach/forward
// relays one TCP connection to a port on the sandbox's own loopback, for a deployment whose SSH gateway is off. Off, the default,
// the route answers 409 run_forward_off and writes a run.port.forward failure row. Read only through attachForwardOn.
const envAttachForward = "WARDYN_ATTACH_FORWARD"

// envToggles names every switch this package reads with envEnabled.
// TestEnvTogglesListEveryEnvEnabledRead fails when a call site is missing here.
var envToggles = []string{envEgressSecondHuman, envCapabilitySecondHuman, envGovernanceSecondHuman, envAllowMemberEnvSecret, envAllowAgentTelemetry, envGitPATAPIBitbucketServer, envScheduledRuns, envMCPOwnSandbox, envMacOSVMs, envSupportSessions, envAttachForward}

// ValidateEnvToggles reads each envToggles switch once, so a value that is
// neither truthy nor falsey exits 2 at boot, in every auth mode, rather than
// killing the daemon mid-request later. cmd/wardynd calls it right after flag
// parsing.
func ValidateEnvToggles() {
	for _, name := range envToggles {
		cliutil.EnvBool(name, false)
	}
	if err := validateApprovalRulesSwitch(); err != nil {
		fmt.Fprintln(flag.CommandLine.Output(), err)
		os.Exit(2)
	}
	if err := validateIdentityNarrowingSwitch(); err != nil {
		fmt.Fprintln(flag.CommandLine.Output(), err)
		os.Exit(2)
	}
	warnRemovedMCPLocalServers()
}

// warnRemovedMCPLocalServers logs, at boot, that the removed switch is still set. It never exits: the
// deployment keeps running, and its servers meet WARDYN_MCP_OWN_SANDBOX and the organisation's setting.
func warnRemovedMCPLocalServers() {
	if os.Getenv("WARDYN_MCP_LOCAL_SERVERS") != "" {
		slog.Warn("WARDYN_MCP_LOCAL_SERVERS is no longer read: an MCP server that starts from a command runs only in a sandbox of its own, behind WARDYN_MCP_OWN_SANDBOX and the organisation's Local MCP servers setting")
	}
}

// noProxyFor builds the sandbox's NO_PROXY: the CONFIGURED proxy host plus
// loopback. An unparseable or host-less proxy URL falls back to the default
// sidecar alias rather than emitting an empty first entry — a bypass list
// starting with "," is one the sandbox's HTTP clients read differently from
// each other, and dispatch has already accepted the URL by this point.
func noProxyFor(proxyURL string) string {
	host := "wardyn-proxy"
	if u, err := url.Parse(proxyURL); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	return host + ",localhost,127.0.0.1,::1"
}

// buildBaseSandboxEnv assembles dispatchRun's baseline non-secret sandbox
// env (invariant 1: the run token never appears here): proxy routing, the
// toolchain-fidelity env the run's workspaces actually need (needs — Go's
// tempdir/cache redirect, the JVM proxy sysprops and Maven's proxies-only
// settings.xml, since JVMs ignore HTTP(S)_PROXY; nil needs = no workspace
// context, full set), and
// git commit attribution carrying the sub/act delegation chain. Every later
// phase in dispatchRun only adds to this map, never removes from it.
func buildBaseSandboxEnv(run types.AgentRun, proxyURL string, needs *toolchainNeeds) map[string]string {
	env := map[string]string{
		"WARDYN_RUN_ID":    run.ID.String(),
		"WARDYN_PROXY_URL": proxyURL,
		// Standard proxy env: agents using HTTP_PROXY-aware clients route
		// through the wardyn-proxy automatically (L2 enforcement). BOTH cases:
		// curl (and others, post-httpoxy) deliberately IGNORE uppercase
		// HTTP_PROXY for plain-http URLs and honor only the lowercase form —
		// without it, an http:// fetch bypasses the proxy, fails DNS in the
		// sandbox, and the header-injection path never fires.
		"HTTP_PROXY":  proxyURL,
		"HTTPS_PROXY": proxyURL,
		"http_proxy":  proxyURL,
		"https_proxy": proxyURL,
		// Exclude the proxy itself and loopback from proxy traversal. DERIVED
		// from proxyURL, not the literal "wardyn-proxy": that name is
		// only the default per-run sidecar alias, and -proxy-url /
		// WARDYN_SANDBOX_PROXY_URL moves it. With an override the sandbox's own
		// HTTP_PROXY named a host that was NOT in its NO_PROXY, so a
		// proxy-aware client reaching the proxy's local /wardyn/... routes tried
		// to reach the proxy THROUGH the proxy — while a name that resolves to
		// nothing sat in the bypass list. On the default URL the derived value
		// is byte-identical to what shipped.
		"NO_PROXY": noProxyFor(proxyURL),
		"no_proxy": noProxyFor(proxyURL),
		// Git commit attribution: carry the sub/act delegation chain into the commit
		// graph so an agent's commits are traceable to the governed run — AUTHOR is
		// the human who authorized the run (sub), COMMITTER is the agent run (act).
		// git reads these env vars without touching the image. (Deterministic
		// Run-Id/On-Behalf-Of commit trailers need an in-image prepare-commit-msg
		// hook — tracked as a follow-up.)
		"GIT_AUTHOR_NAME":     run.CreatedBy,
		"GIT_AUTHOR_EMAIL":    gitEmailLocal(run.CreatedBy) + "@wardyn.local",
		"GIT_COMMITTER_NAME":  "wardyn-agent:" + run.Agent,
		"GIT_COMMITTER_EMAIL": run.ID.String() + "@agent.wardyn.local",
		// The pre-exec clone (agent-run-lib.sh's clone_one) runs on a TTY exec
		// (driver.go's ExecCreateOptions.TTY — needed for the agent CLI itself),
		// so an unauthorized/blocked/misconfigured URL that would otherwise fail
		// fast instead makes git see a terminal and sit at a credential prompt
		// FOREVER (nobody is there to answer it — clone_one's own stdin isn't
		// wired to a human). These three turn that hang back into the documented
		// log-and-continue: git exits non-zero immediately, clone_one's `else`
		// branch logs it as the governance signal it is, and the run proceeds.
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_ASKPASS":         "",
		"SSH_ASKPASS":         "",
		// npm's cache, redirected under the agent's HOME cache root alongside
		// the Go toolchain env below so a k8s run's npm installs land inside
		// disk_mib too (issue #164) instead of on the ephemeral container's
		// unmetered writable layer. Unconditional (unlike the Go/JVM env
		// below): npm ships in every agent image, not just workspaces a scan
		// detected as needing it. An organisation's component may replace it,
		// as it may the Go cache paths (componentReplacesEnv).
		types.NpmCacheEnv: "/home/agent/.cache/npm",
	}
	// Agent-CLI telemetry, suppressed by default. Claude Code phones home to a
	// Datadog host on first run; in a Confined run that host is the FIRST pending
	// egress approval a pilot sees — before the host their task actually needs —
	// which reads as if Wardyn itself is exfiltrating. Suppress it at the source so
	// the approval queue shows only task-relevant egress. An operator who WANTS
	// agent telemetry sets WARDYN_ALLOW_AGENT_TELEMETRY (1/true/yes/on) to omit
	// these; default-unset keeps the suppression on.
	for name, value := range agentTelemetryEnv() {
		env[name] = value
	}
	// Toolchain-fidelity env — REQUIREMENTS-DRIVEN, never platform-wide: a
	// workspace run gets exactly what its scans detected (needs), and only a
	// run with no workspace context at all (needs == nil: ad-hoc/BYO/scan/
	// login/composer) keeps the full set, because nothing was scanned and
	// nothing declared. The runtime consumers are env-driven no-ops when a
	// key is absent (agent-run's make_toolchain_dirs, the attach shell guard).
	if needs == nil || needs.goTools {
		// GOTMPDIR: the sandbox mounts /tmp NOEXEC, but `go test` compiles+EXECS
		// its test binaries in $TMPDIR → "permission denied". Point it at the
		// agent's exec-allowed HOME cache root. NOT a plain-env-only fix: the
		// full image's login profile (/etc/profile.d/toolchains.sh) sources on
		// every login shell (exec task mode's `/bin/sh -lc`) and re-exports
		// GOTMPDIR/GOCACHE/GOMODCACHE after this env lands, which would undo an
		// env-only relocation the moment a task ran that way — so the profile
		// names the SAME paths this dispatch env sets (deploy/images/full/Dockerfile)
		// and keeps a value already in the environment (`${GOCACHE:-path}`), so an
		// organisation component's own value also survives a login shell.
		// TestFullImageToolchainEnvMatchesDispatch pins both.
		env["GOTMPDIR"] = "/home/agent/.cache/gotmp"
		env["GOCACHE"] = "/home/agent/.cache/go-build" // already inside the cache volume
		// GOMODCACHE, not GOPATH: moving GOPATH itself would relocate
		// /home/agent/go/bin too, losing the installed tool binaries it carries.
		env["GOMODCACHE"] = "/home/agent/.cache/go/mod"
	}
	if needs == nil || needs.jvmTools {
		// MAVEN_OPTS: the JVM proxy sysprops reach the JVM Maven runs in and
		// the JVMs it forks. With Maven 3.9's native transport, Maven's own
		// downloads did not use them; they used the proxy in settings.xml. So
		// Maven's proxy also rides settings.xml: the mirror's generated file
		// carries it (hostrules.EmitArtifactConfig), and with no mirror
		// agent-run writes WARDYN_ARTIFACT_DEFAULTS_B64's proxies-only
		// ~/.m2/settings.xml for Maven Central, only where the image has none
		// of its own.
		// GRADLE_OPTS: Gradle is the same JVM-networking case — java.net's proxy
		// selector reads the same sysprops, so the exact same opts string.
		// NOT covered here (need image/build-time FILE config, not env): apt
		// and a per-project gradle.properties for repos that don't launch via
		// the gradle/gradlew wrapper JVM.
		env["MAVEN_OPTS"] = mavenProxyOpts(proxyURL)
		env["GRADLE_OPTS"] = mavenProxyOpts(proxyURL)
		if settings := hostrules.MavenProxySettings(proxyURL); settings != "" {
			env["WARDYN_ARTIFACT_DEFAULTS_B64"] = encodeArtifactConfig(map[string]string{".m2/settings.xml": settings})
		}
	}
	return env
}

// interactiveBootSeed returns the text an interactive run fires at sandbox
// boot as WARDYN_INTERACTIVE_SEED, or "" when it fires nothing. ONE definition,
// because two sides have to agree on it: applyDispatchModeEnv delivers the
// seed, and resolveRunAutonomy grades it before the run exists — a gate with
// its own copy of this predicate would refuse one set of runs while dispatch
// seeded another.
//
// The reservedRunTasks exclusion is load-bearing, not defensive:
// server-launched record/verify/login runs (runs_create_validate.go) are
// INTERACTIVE runs that carry a non-empty, server-set Task ("workspace
// record", etc.) — without it they would boot-seed `claude "workspace record"`
// into what is supposed to be a plain record-mode sandbox, and the login box
// would boot-seed over its own login flow.
func interactiveBootSeed(interactive bool, task string) string {
	if !interactive || reservedRunTasks[task] || strings.TrimSpace(task) == "" {
		return ""
	}
	return task
}

// applicationRun is the interactive application (#1994) as dispatch resolves
// it: a run whose boot seed is a startup command (not an agent's starting
// prompt) and whose policy declares the app it serves. It is the predicate
// applicationServer applies to a request, read off the resolved run.
func applicationRun(p dispatchParams, seed string) bool {
	return seed != "" && p.InteractiveStart != "agent" && len(p.Policy.UIApps) > 0
}

// applyDispatchModeEnv sets dispatchRun's run-mode discriminator env vars
// (scan-only / exec task mode / interactive-start / boot-seed / tool-approval
// posture) plus the non-secret grant-id maps (WARDYN_GITHUB_GRANT_ID /
// WARDYN_GIT_PAT_GRANTS / WARDYN_SSH_GRANTS) that let the in-sandbox helpers
// mint the credentials they're eligible for, plus WARDYN_GIT_BROKER_REPOS
// (which of those are served by the git broker instead). Every branch here
// only decides which keys land in sandboxEnv, none of them change
// dispatchRun's own control flow.
//
// Returns the ssh_key and git_pat grant hosts it withheld because the run is
// BROKERED for that forge (dropBrokeredGrants) — both nil in the ordinary case.
// The caller warns and audits each; neither must ever be silent.
//
// Takes dispatchParams whole rather than the twelve values it reads: the
// positional form put GitPATGrants and SSHGrants — adjacent map[string]string
// arguments carrying DIFFERENT credential families — side by side at every
// call site, re-opening one layer down the exact swap hazard dispatchParams
// itself exists to close (see its doc).
func applyDispatchModeEnv(sandboxEnv map[string]string, run types.AgentRun, p dispatchParams) (droppedSSH, droppedPAT []string) {
	// Governed repo SCAN run: after cloning, the entrypoint runs wardyn-scan (which
	// walks ~/work and PUTs ScanFacts to the brokered scan-results route) INSTEAD of
	// the agent. A non-nil WorkspaceID marks a scan run — UNLESS the run is
	// interactive (an interactive workspace-linked run is Record Mode, a
	// human-driven sandbox, never a scan); no agent CLI / model call happens on a
	// scan.
	if (run.WorkspaceID != nil || run.SourceID != nil) && !p.Interactive {
		sandboxEnv["WARDYN_SCAN_ONLY"] = "1"
	}
	// An assistant run: agent-run starts the relay that carries the session's turns, never the agent's own task loop.
	if run.Task == assistantRunTask && run.WorkspaceID == nil && run.SourceID == nil {
		sandboxEnv["WARDYN_ASSISTANT"] = "1"
	}
	// exec task mode (BYOA/CI lane): agent-run runs the task as a plain shell
	// command instead of the agent harness. Only the discriminator rides env —
	// everything above/below (clone, grants, egress, recording) is identical.
	if p.TaskMode == "exec" {
		sandboxEnv["WARDYN_TASK_MODE"] = "exec"
	}
	// A service: the supervisor's settings come from the spec frozen on the run (serviceEnv).
	serviceEnv(sandboxEnv, run.Service)
	// interactive_start=agent: the attach shell opens IN the image's agent CLI
	// instead of a bare shell. Consumed by attach-bashrc.sh (the image's
	// ~/.bashrc), which the tmux/bash attach chain sources — the same seam its
	// existing prep-done wait already rides. Gated on `interactive` HERE rather
	// than in a doc comment, so "ignored for a non-interactive run" is
	// structurally true: a batch run can never carry this env no matter what
	// the request said.
	if p.Interactive && p.InteractiveStart == "agent" {
		sandboxEnv["WARDYN_INTERACTIVE_START"] = "agent"
	}
	// Boot seed: an interactive run's Task, when non-empty, is no
	// longer discarded — it fires once at sandbox boot, in the same persistent
	// session the human's attach later joins (interactiveStart above decides
	// whether it reads as an initial prompt or a startup command; that
	// interpretation lives entirely image-side, in agent-run's --boot-seed
	// branch — nothing here needs to know which). See interactiveBootSeed for
	// which tasks never seed.
	if seed := interactiveBootSeed(p.Interactive, run.Task); seed != "" {
		sandboxEnv["WARDYN_INTERACTIVE_SEED"] = seed
		if p.SeedAutoTools {
			sandboxEnv["WARDYN_SEED_AUTO_TOOLS"] = "1"
		}
		// The interactive application (#1994): its startup command is the app, so
		// the image starts it again on a revive, which it never does for any other
		// seed. Decided here from the resolved run, never from the request's env: a
		// user variable of this name is refused by every user-env writer below
		// (component config and env_secret both reject the WARDYN_ prefix and
		// never overwrite a set variable).
		if applicationRun(p, seed) {
			sandboxEnv["WARDYN_APPLICATION_RUN"] = "1"
		}
	}
	// Tool-approval posture: "hold" routes an AUTONOMOUS run's own
	// tool calls to a Wardyn approval instead of running unsupervised —
	// consumed by agent-run's autonomous branch (its hold branch runs claude
	// under --permission-mode manual with wardyn-toolgate as the permission
	// prompt tool). Gated on `!interactive` for the same structural reason
	// InteractiveStart above is gated on `interactive`: an interactive run's
	// supervised-seed posture is SeedAutoTools's job, so this can't ride one no
	// matter what the request said.
	if p.holdLane() {
		sandboxEnv["WARDYN_TOOL_APPROVALS"] = "hold"
		// The same ceiling the approval-expiry sweeper actually expires a
		// PENDING approval at (Config.ApprovalExpiryAfter — see the field's
		// doc). agent-run's hold branch reads it to size MCP_TOOL_TIMEOUT and
		// wardyn-toolgate defaults -deadline from it (RL-1): without this, a
		// tool call's wait is bounded by their own hardcoded literals instead
		// of the operator's real, possibly-raised, ceiling.
		sandboxEnv["WARDYN_APPROVAL_EXPIRY_AFTER"] = p.ApprovalExpiryAfter.String()
	}
	// The RESOLVED autonomy level, read off the run row the launch gate froze
	// it on (resolveRunAutonomy, runs_autonomy.go) rather than off a dispatch
	// parameter, so the sandbox and the audit trail cannot be told two levels
	// for one run.
	//
	// An ANNOUNCEMENT, never the mechanism — the same posture WARDYN_USER_DRIVE
	// takes. What constrains the agent is the launch branch above plus the
	// managed-settings file generated from this same level
	// (runs_dispatch_agentpolicy.go), so an agent that ignores this key still
	// has both and one that fabricates it still has neither. It exists so the
	// image's launcher can SAY which level it came up under, which is what
	// makes a MISSING agent-side layer visible from inside the sandbox instead
	// of only in the control plane. Absent for every run no rubric bound.
	if run.AutonomyLevel != "" {
		sandboxEnv["WARDYN_AUTONOMY_LEVEL"] = string(run.AutonomyLevel)
	}
	applyHarnessSetEnv(sandboxEnv, p.Harnesses)
	if p.FirstGitHubGrantID != nil {
		sandboxEnv["WARDYN_GITHUB_GRANT_ID"] = p.FirstGitHubGrantID.String()
	}
	// The repos this run is BROKERED for — the SAME map confineGitBrokerEgress
	// keys on, so the sandbox's answer to "is my GitHub access brokered?" cannot
	// drift from the control plane's. wardyn-git-helper refuses to mint a GitHub
	// credential exactly when this is set (resolveGrantForHost): non-empty means
	// the /wardyn/gh/ route exists AND the broker-managed hosts are denied, so
	// the token belongs proxy-side only. A github_token grant with no repos
	// declared anywhere is NOT brokered — no route, no deny — and keeps the
	// helper as its credential path, unchanged. Non-secret: repo names only,
	// space-separated canonical "<org>/<repo>", sorted for a stable env value.
	if len(p.GitGrants) > 0 {
		repos := slices.Sorted(maps.Keys(p.GitGrants))
		sandboxEnv["WARDYN_GIT_BROKER_REPOS"] = strings.Join(repos, " ")
	}
	// git_pat grants: surface the {host: grant_id} map so the git-credential
	// helper can mint the stored PAT for a matched non-GitHub host. Non-secret
	// (grant ids, not the PAT); the value is returned only through the brokered mint.
	// A PAT for a BROKERED forge is withheld for the same reason the ssh_key is —
	// see dropBrokeredGrants.
	gitPATGrants, droppedPAT := dropBrokeredGrants(p.GitPATGrants, p.GitGrants, brokeredForgeHost)
	// The point of the PAT broker, and the half that is easy to leave out: when
	// the never-resident lane is on, the grant ids must NOT reach the sandbox.
	// Leaving them here would let the in-sandbox credential helper mint the PAT
	// exactly as before, and the credential would be resident despite the broker
	// — the feature would look like it worked while changing nothing.
	//
	// agent-run learns which hosts to route through the broker from
	// WARDYN_GIT_PAT_BROKER_HOSTS below, which carries host names only and no
	// grant id, so it cannot be used to mint anything.
	if p.PATBroker && len(gitPATGrants) > 0 {
		addGitBrokerHosts(sandboxEnv, slices.Sorted(maps.Keys(gitPATGrants))...)
		gitPATGrants = nil
	}
	if len(gitPATGrants) > 0 {
		if b, merr := json.Marshal(gitPATGrants); merr == nil {
			sandboxEnv["WARDYN_GIT_PAT_GRANTS"] = string(b)
		}
	}
	// ssh_key grants: surface the {host: grant_id} map so agent-run can wire the
	// clone onto the proxy's ssh agent (SSH has NO credential-helper seam, so the
	// proxy signs the SSH sign-in with the key it holds). Non-secret (grant ids,
	// not the key); the key never enters the sandbox. See GrantSSHKey.
	sshGrants, droppedSSH := dropBrokeredGrants(p.SSHGrants, p.GitGrants, brokeredForgeSSHHost)
	if len(sshGrants) > 0 {
		if b, merr := json.Marshal(sshGrants); merr == nil {
			sandboxEnv["WARDYN_SSH_GRANTS"] = string(b)
		}
	}
	return droppedSSH, droppedPAT
}

// addGitBrokerHosts adds entries to WARDYN_GIT_PAT_BROKER_HOSTS, the list
// agent-run rewrites onto the proxy's /wardyn/git/<host>/ broker path. Two lanes
// write it — the git_pat broker and the Azure DevOps Entra lane — so it merges,
// sorted and without duplicates. An entry is a host or `<user>@<host>`.
func addGitBrokerHosts(sandboxEnv map[string]string, entries ...string) {
	have := strings.Fields(sandboxEnv["WARDYN_GIT_PAT_BROKER_HOSTS"])
	for _, e := range entries {
		if !slices.Contains(have, e) {
			have = append(have, e)
		}
	}
	slices.Sort(have)
	sandboxEnv["WARDYN_GIT_PAT_BROKER_HOSTS"] = strings.Join(have, " ")
}

// applyRepoCloneEnv surfaces the repo(s) to clone (the legacy single run.Repo
// plus each onboarded WorkspaceRepo on the resolved policy) as sandbox env the
// agent-run launcher reads before running the agent — non-secret; invariant 1
// preserved. Extracted verbatim from dispatchRun — pure map mutation, no
// branch here changes control flow. See buildRepoRecords for the validation
// (repoFieldSafe, allowed-prefix targets, dedup) it relies on.
func applyRepoCloneEnv(sandboxEnv map[string]string, run types.AgentRun, policy types.RunPolicySpec) {
	// The drop sentences are create's to surface (they ride the 201); here the
	// slog.Warn inside buildRepoRecords is the whole record.
	repos, _ := buildRepoRecords(run.Repo, policy.WorkspaceRepos)
	if repos != "" {
		sandboxEnv["WARDYN_REPOS"] = repos
	}
	// The legacy single-repo pair stays for every run that clones something. When
	// every record was dropped while one names the run's repo, agent-run's legacy
	// fallback would clone it at the default target and ref in the dropped
	// record's place, so the pair is withheld.
	if repos == "" && legacyRepoNamed(run.Repo, policy.WorkspaceRepos) {
		return
	}
	if slug := strings.TrimSpace(run.Repo); slug != "" && repoFieldSafe(slug) {
		sandboxEnv["WARDYN_REPO_SLUG"] = slug
		if url := repoCloneURL(slug); url != "" {
			sandboxEnv["WARDYN_REPO_URL"] = url
		}
	}
}

// applyEphemeralDirsEnv surfaces a run's ephemeral workspace-source targets as
// WARDYN_EPHEMERAL_DIRS (comma-separated in-sandbox paths with no host mount
// and no clone — the sandbox entrypoint mkdirs them). No-op when there are
// none.
// ponytail: a plain mkdir'd directory has no size cap; a tmpfs mount (with a
// size limit) is the upgrade path if an unbounded scratch dir ever needs one.
func applyEphemeralDirsEnv(sandboxEnv map[string]string, dirs []string) {
	if len(dirs) == 0 {
		return
	}
	sandboxEnv["WARDYN_EPHEMERAL_DIRS"] = strings.Join(dirs, ",")
}

// splitSecretEnv moves the CREDENTIAL-BEARING keys out of the composed sandbox
// env into the second map runner.SandboxSpec.SecretEnv carries — the half a
// driver must deliver without writing the value into its own (readable) object
// model. Only two lanes ever name a key here: resolveEnvSecretGrants (env_secret
// grant values) and applyBedrockTransport (resident SigV4 / captured-SSO
// credentials); both report their names rather than having them re-derived, so
// the classification cannot drift from the write.
//
// Dispatch composes ONE env map and splits it once, at the end, so every
// "is this variable already set?" refusal along the way (resolveEnvSecretGrants'
// own overwrite guard, runner.SetSandboxCATrustVars' onlyIfUnset) still sees the whole
// environment rather than half of it.
//
// Move, not copy: a key left in both maps would reach a k8s Pod spec twice —
// once as a secretKeyRef and once INLINE — and the inline copy is exactly the
// API-readable leak the split exists to close. A named key that is absent (a
// grant that resolved and was later dropped) is simply skipped; nil is returned
// when nothing is credential-bearing, so an ordinary run's spec is unchanged.
func splitSecretEnv(sandboxEnv map[string]string, keys []string) map[string]string {
	secretEnv := map[string]string{}
	for _, k := range keys {
		v, ok := sandboxEnv[k]
		if !ok {
			continue
		}
		secretEnv[k] = v
		delete(sandboxEnv, k)
	}
	if len(secretEnv) == 0 {
		return nil
	}
	return secretEnv
}

// applyUserDriveEnv announces the drive mounted at /home/agent/drive to the
// sandbox as "<target>:ro" or "<target>:rw" — the one in-sandbox signal that a
// run has that persistent storage and whether it may write to it. No-op for the
// runs that carry no drive there, which is most of them; the other drives are
// at their own paths under /home/agent/drives and /home/agent/shared.
//
// It is an ANNOUNCEMENT, never the mechanism: the mount itself is made by the
// driver from SandboxSpec.Drives, so an agent that ignores this variable still
// gets the drive, and one that fabricates it still gets nothing. That split is
// what lets it be non-secret env (invariant 1) beside WARDYN_EPHEMERAL_DIRS —
// and it is why the value names the in-container target and the mode and
// nothing else: the object name, the host path and the drive's name are
// admin-facing, and a member's own run must not be able to read back the
// storage object it was allocated.
//
// The mode suffix is `ro`/`rw` rather than a boolean because that is what the
// mount reads as everywhere else a human sees one (`docker inspect`, `mount`,
// the console's own chip), and a variable an agent is expected to print in a
// startup banner should not need a translation table.
func applyUserDriveEnv(sandboxEnv map[string]string, drives []types.DriveMount) {
	for _, drive := range drives {
		if drive.Target == runner.DriveTarget {
			sandboxEnv["WARDYN_USER_DRIVE"] = drive.Target + ":" + driveAuditMode(drive.ReadOnly)
		}
	}
}

// auditDriveMount records run.drive.mount, one row per drive dispatch attached
// to this sandbox, in the run's order. Silent when no drive was attached — an audit action
// that fires on every run is noise an operator learns to skip past. A macOS VM
// run's `target` is the guest's path (runner.MacGuestPath); the mount keeps the
// container path.
//
// Called AFTER CreateSandbox has returned, never beside the spec assembly: the
// driver re-runs the drive's ceiling and deny matrix at bind time and can still
// refuse, so an earlier emit wrote `success` for a mount the next event
// (run.create failure) contradicted. See the call site in runs_dispatch.go.
//
// Its own event rather than a field on the run's policy snapshot, because the
// drive is the ONE thing in a run's spec that OUTLIVES the run: "which run
// mounted whose storage, in which mode" is a question asked months later about
// data that is still there. Actor SYSTEM — a member ticked a checkbox, and what
// is recorded is dispatch's own resolution of that flag into an object.
//
// Target names the storage, not the run id — the run is already named by the
// event's own run id, so spending the target on it a second time made the row's
// one rendered detail redundant. The console's Audit tab renders a row as time,
// actor, action and `target`, and nothing at all from `data` (`AuditTab`), so
// this is the only place the storage reaches a screen.
//
// WHICH storage it names depends on WHO can read the row, and that is
// driveAuditTarget's whole subject: a member reads their own run's rows through
// GET /audit?run_id=, so a share's absolute host path anywhere on this row would
// hand them the operator's filesystem layout — the exact thing
// driveShareIsBindable refuses to put in a refusal and applyUserDriveEnv refuses
// to put in the sandbox. A share's target is therefore "<drive>/<home>"; a
// managed object's name is Wardyn's own and stays verbatim.
//
// `object` carries the same name, and the reason is that "anywhere on this row"
// is the whole claim: masking the Target while the payload still spelled
// <host_root>/<home> moved the operator's filesystem layout one field over,
// inside the same row GET /audit?run_id= hands the run's creator whole. So a
// share's `object` is "<drive>/<home>" as well, and a super admin reads the root
// from GET /drives — which withholds it from a security admin — rather than from a
// member-readable audit row. A MANAGED object is untouched on both fields: its
// name is Wardyn's own and discloses nothing about the host. `drive` is the
// per-person HOME SEGMENT — not the drive object's name, which is what the same
// key carries on the drive.grant.* rows
// (userDriveGrantAuditData). Neither ever enters the sandbox env, which carries
// the target and the mode and nothing else (applyUserDriveEnv), so an agent
// cannot read back the object it was allocated. `enforcement` is what actually
// binds the drive's bytes (types.StorageEnforcement), logged beside the mount so
// a size read back in a later dispute carries its caveat instead of reading as a
// promise. `drive_id` and the in-sandbox `target` say which drive went where
// when a run attaches several. Seven fields, matching docs/AUDIT-ACTIONS.md.
//
// A TEAM drive's row adds `team` and `mounted_by`, the run's creator: the folder
// is the whole group's, so "who mounted it" is no longer implied by whose it is.
//
// The nil test lives HERE rather than at the assembly site for a mechanical
// reason worth stating: dispatchRun sits at its gocyclo ceiling, so one more
// branch there is a lint failure. It belongs with the payload anyway.
//
// A drive the run got through its issuer portal adds `portal`, the portal's id. portals, when given, maps each such drive
// id to that portal, set at create from the fold: a team drive mounted through a group allocation names none, so it is
// never inferred from the portal that created the run.
func (s *Server) auditDriveMount(ctx context.Context, runID uuid.UUID, mountedBy string, machine types.MachineKind, drives []types.DriveMount, portals ...map[uuid.UUID]uuid.UUID) {
	for i := range drives {
		drive := &drives[i]
		target := drive.Target
		if machine.IsMacOSVM() {
			target = runner.MacGuestPath(target)
		}
		data := map[string]any{
			"backend":     drive.Backend,
			"drive":       drive.HomeName,
			"drive_id":    drive.DriveID,
			"enforcement": drive.Enforcement,
			"mode":        driveAuditMode(drive.ReadOnly),
			"object":      driveAuditTarget(drive),
			"target":      target,
		}
		if drive.Team {
			data["team"], data["mounted_by"] = true, mountedBy
		}
		for _, byDrive := range portals {
			if portal, ok := byDrive[drive.DriveID]; ok {
				data["portal"] = portal
			}
		}
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.drive.mount",
			driveAuditTarget(drive), "success", mustJSON(data)))
	}
}

// driveAuditTarget is what run.drive.mount's Target names, and it differs by
// backend because the row's READER differs from the reader every other field on
// it was written for.
//
// A member can read their own run's rows (auditScope lets the run's creator
// through GET /audit?run_id=), and the console's Audit tab renders `target` and
// nothing from `data`. For a MANAGED object that is exactly right: the name is
// Wardyn's own — `wardyn-drive-<home>`, `wardyn-drive-<slug>-<home>` — it says
// which volume or claim the run was handed, and it discloses nothing about the
// host.
//
// For a SHARE the object name is `<host_root>/<home>`, an absolute path on the
// operator's filesystem, and putting it on the member's own run page
// contradicted two rules the same tree already states for the same reader:
// driveShareIsBindable names the HOME and never the resolved path ("the
// operator's filesystem layout stays where GET /drives already keeps it"), and
// applyUserDriveEnv carries the target and the mode and nothing else. So a
// share's target is "<drive>/<home>" — which drive, whose directory — and the
// absolute path is on the row NOWHERE, `object` included (auditDriveMount calls
// this for that field too): a payload the same reader can fetch is not a place
// to keep it. A super admin reads the root from GET /drives, which
// withholds it from a security admin.
//
// A mount that carries no DriveName (an older control plane, a hand-written
// -spec) falls back to the home alone rather than to the object: the fallback
// for "I cannot name the drive" must not be "then disclose the path".
func driveAuditTarget(drive *types.DriveMount) string {
	if drive.Backend != types.DriveBackendHostPath {
		return drive.ObjectName
	}
	if drive.DriveName == "" {
		return drive.HomeName
	}
	return drive.DriveName + "/" + drive.HomeName
}

// driveAuditMode renders a drive's mode as the SAME two words the sandbox env
// (applyUserDriveEnv) and the run.drive.mount audit row use — one vocabulary
// for the machine-facing surfaces, so a log line and a run's env agree.
//
// NOT the console, which is a HUMAN surface and says "Read-only"/"Writable"
// (MODE_RO/MODE_RW in ui/src/app/lib/user-drives-copy.ts, frozen copy). Those
// two vocabularies are deliberately different and must not be reconciled: `ro`
// is what a mount reads as in `docker inspect` and in `mount`, and a chip in a
// table is prose.
func driveAuditMode(readOnly bool) string {
	if readOnly {
		return "ro"
	}
	return "rw"
}

// recordSandboxRef publishes the run's sandbox ref, with one retry: the write is idempotent and the
// failure it usually sees is a transient connection blip. The ref on the run's row is the only handle a
// kill, a sweep or another replica has to the sandbox, so a caller never starts a run whose ref was lost.
func (s *Server) recordSandboxRef(ctx context.Context, runID uuid.UUID, ref string) error {
	err := s.cfg.Store.SetSandboxRef(ctx, runID, ref)
	if err != nil {
		err = s.cfg.Store.SetSandboxRef(ctx, runID, ref)
	}
	return err
}

// recordStartedSandbox records what CreateSandbox started: its ref, then a VM's machine.
func (s *Server) recordStartedSandbox(ctx context.Context, run types.AgentRun, sb runner.Sandbox) error {
	if err := s.recordSandboxRef(ctx, run.ID, sb.Ref); err != nil {
		return err
	}
	if err := s.recordVMMachine(ctx, run, sb); err != nil {
		return err
	}
	s.recordProxyAddr(ctx, run.ID, sb.ProxyAddr)
	s.recordDesktopVMSignIns(ctx, run, sb)
	s.auditKeychainTrust(ctx, run, sb)
	s.auditNoNetworkProxyOnly(ctx, run, sb)
	s.auditGuestSensorStart(ctx, run, sb)
	s.auditSandboxStart(ctx, run, sb)
	return nil
}

// keychainTrustNote is the note on a macOS VM run's row when its guest could not trust the run's proxy
// CA in its System keychain.
const keychainTrustNote = "This macOS VM's System keychain does not trust the run's proxy CA, so an app that checks only the keychain fails TLS through the proxy; the run goes on."

// auditKeychainTrust writes a denied run.dispatch row when a macOS VM's guest could not trust the run's
// proxy CA in its System keychain. The run goes on: the tools that read the CA bundle still trust it.
// Only the fixed codes are written (runner.KeychainTrust.Known), never the guest's text. A trusted CA,
// or none attempted (a container, a Linux guest, an older runner or guest), writes nothing. Denied, not
// failure: the dispatch went ahead, and run get reads a failure row as the run's failure.
func (s *Server) auditKeychainTrust(ctx context.Context, run types.AgentRun, sb runner.Sandbox) {
	k := sb.KeychainTrust.Known()
	if k == nil || k.Status == runner.KeychainTrusted {
		return
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "denied",
		mustJSON(map[string]any{"note": keychainTrustNote, "keychain_trust": k.Status, "keychain_trust_reason": k.Reason})))
}

// noNetworkProxyOnlyNote is the note on a No network run's row when nothing proves isolation below its proxy.
const noNetworkProxyOnlyNote = "Wardyn has no proof that this No network run has isolation below its proxy. Treat it as enforced by the proxy only."

// auditNoNetworkProxyOnly writes a denied run.dispatch row when a No network run on Kubernetes may have the
// proxy's isolation only (runner.Sandbox.NoNetworkProxyOnly): its namespace's NetworkPolicy was not proven
// enforced when the sandbox was created. It writes only for a run whose stored preset is No network, whatever
// the runner sent: the row says "this No network run". "pod_enforced" writes nothing. An empty field writes
// "not_proven" for a No network run on Kubernetes, since a driver or runner from before this field sent none,
// and nothing for any other run. Only fixed codes are written, never the runner's text. Denied, not failure,
// for the reason auditKeychainTrust gives.
func (s *Server) auditNoNetworkProxyOnly(ctx context.Context, run types.AgentRun, sb runner.Sandbox) {
	if !noNetworkPreset(run.WallPreset) {
		return
	}
	code := sb.NoNetworkProxyOnly
	switch code {
	case "pod_enforced":
		return
	case "":
		if !s.runOnKubernetes(run) {
			return
		}
		code = "not_proven"
	case "netpol_not_enforced", "netpol_ambient_acknowledged", "netpol_not_proven":
	default:
		code = "not_proven"
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "denied",
		mustJSON(map[string]any{"note": noNetworkProxyOnlyNote, "no_network_isolation": "proxy_only", "network_policy": code})))
}

// recordVMMachine writes the virtual hardware a VM run was started with (#2996). A VM whose machine is
// missing from the runner's answer, incomplete for its kind (CompleteFor) or cannot be written never
// runs: it could not later be checked against a move or a restore. A container run writes nothing.
func (s *Server) recordVMMachine(ctx context.Context, run types.AgentRun, sb runner.Sandbox) error {
	if !run.MachineKind.IsVM() {
		return nil
	}
	if !sb.Machine.CompleteFor(run.MachineKind) {
		return errors.New("the runner did not say which machine it started the VM on")
	}
	st, ok := s.cfg.Store.(interface {
		SetRunVMMachine(context.Context, uuid.UUID, types.VMMachine) error
	})
	if !ok {
		return errors.New("this store cannot record a VM's machine")
	}
	// One write with the machine, so a later boot's report replaces an earlier one's and a lost write
	// ends the boot. The report is taken from the Sandbox field, never what the runner put in Machine.
	m := *sb.Machine
	m.DesktopViewOnlyAsked = run.MachineKind.IsMacOSVM() && run.BackgroundOnly()
	m.DesktopForcedViewOnly = m.DesktopViewOnlyAsked && sb.DesktopForcedViewOnly
	return st.SetRunVMMachine(ctx, run.ID, m)
}

// abortUnrecordedSandbox ends a dispatch whose sandbox ref could not be recorded, while this dispatch
// still knows the ref: it stops the sandbox, then fails the run from STARTING, which leaves a kill that
// won in the meantime as it stands. Its own row states the lost write and nothing about containment: a
// stop that failed (stopSandboxOrAudit), a state write that failed (failAndRevoke) and a revocation that
// failed (revokeRunCascade) are each their own row. Bounded as the kill cascade is.
func (s *Server) abortUnrecordedSandbox(ctx context.Context, runID uuid.UUID, ref string, cause error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
	defer cancel()
	slog.ErrorContext(ctx, "wardynd: SetSandboxRef failed; stopping the sandbox and failing the run",
		slog.String("run_id", runID.String()), slog.String("sandbox_ref", ref), slog.Any("err", cause))
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.create",
		runID.String(), "failure", mustJSON(map[string]any{"sandbox_ref": ref, "set_sandbox_ref_error": auditStepSetSandboxRef})))
	s.stopSandboxOrAudit(ctx, runID, ref, "run.create")
	s.failAndRevoke(ctx, runID, types.RunStarting,
		"the sandbox was created but its reference could not be persisted, so the run could not be tracked")
}

// auditLostStart records a dispatch whose STARTING->RUNNING write did not apply: the run was killed or
// stopped mid-dispatch, or the store failed (cause). The note states only what was observed: whether
// the teardown actually happened is stopSandboxOrAudit's to report, never this event's to assert.
func (s *Server) auditLostStart(ctx context.Context, runID uuid.UUID, ref string, cause error) {
	data := map[string]any{
		"sandbox_ref": ref,
		"note":        "run left STARTING by a concurrent kill/stop during CreateSandbox; dispatch aborted",
	}
	if cause != nil {
		// A store fault, not a concurrent kill: the note must not claim one (#2806).
		data["note"] = "the run could not be moved from STARTING to RUNNING after CreateSandbox because the store failed; dispatch aborted"
		data["error"] = auditStep(ctx, auditStepMarkRunning, cause, slog.String("run_id", runID.String()))
	}
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.dispatch",
		runID.String(), "failure", mustJSON(data)))
}

// applyHarnessSetEnv names the run's harness set for the image's launcher:
// WARDYN_HARNESSES, the ids in set order, and WARDYN_START_HARNESS, the one that
// starts with the run ("" when none does). Non-secret, and absent for a run
// launched without the set, which an older image reads exactly as before.
func applyHarnessSetEnv(sandboxEnv map[string]string, harnesses []types.RunHarness) {
	// The "none" placeholder is stored with the selection but is no harness for the launcher: it
	// has no agent-run, so naming it would make the image's PID 1 exit 1.
	ids := make([]string, 0, len(harnesses))
	start := ""
	for _, h := range harnesses {
		if h.Harness == noHarnessCLI {
			continue
		}
		ids = append(ids, h.Harness)
		if h.Starts {
			start = h.Harness
		}
	}
	if len(ids) == 0 {
		return
	}
	sandboxEnv["WARDYN_HARNESSES"] = strings.Join(ids, " ")
	sandboxEnv["WARDYN_START_HARNESS"] = start
}
