// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
)

// policy.go carries the RUN POLICY seam — RunPolicy plus every shape its spec is made of: the
// unknown-domain FirstUseMode, optional outbound LLM-inspection config, the mounts/repos a run's
// workspace is composed from, and sandbox resource caps. Split out of types.go at the size gate;
// the package doc (describing the PACKAGE, not this file) is left as written.

// RunPolicy is the declarative policy attached to runs: egress allowlist,
// approval rules, and the maximum credential scopes a run may be granted.
// Workspace-local configuration may only NARROW a policy, never widen it.
type RunPolicy struct {
	ID        uuid.UUID     `json:"id"`
	Name      string        `json:"name"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
	Spec      RunPolicySpec `json:"spec"`
}

// FirstUseMode controls how the egress proxy handles an UNKNOWN domain — one that is neither
// explicitly allowed nor denied — under an allowlist policy. It widens the legacy
// first_use_approval boolean into three explicit modes while staying wire-compatible:
// UnmarshalJSON still accepts the old bool (true => deny_with_review, false => always_deny). Inert
// under allow-all egress.
type FirstUseMode string

const (
	// FirstUseAlwaysDeny hard-denies an unknown domain and logs it, without ever
	// raising it for human approval. (legacy first_use_approval=false)
	FirstUseAlwaysDeny FirstUseMode = "always_deny"
	// FirstUseDenyWithReview raises a pending approval and denies the in-flight
	// request immediately; once a human approves, a later retry passes. The
	// sandbox connection is never held open. (legacy first_use_approval=true)
	FirstUseDenyWithReview FirstUseMode = "deny_with_review"
	// FirstUseWaitForReview raises a pending approval and HOLDS the connection
	// open until it is approved/denied or the proxy's hold deadline passes — the
	// request transparently completes if approved in time. On deadline it fails
	// closed (403) with the approval left pending, degrading to deny_with_review.
	FirstUseWaitForReview FirstUseMode = "wait_for_review"
)

// Normalize maps an empty or unrecognised value to always_deny (fail closed,
// matching the legacy boolean zero value).
func (m FirstUseMode) Normalize() FirstUseMode {
	switch m {
	case FirstUseAlwaysDeny, FirstUseDenyWithReview, FirstUseWaitForReview:
		return m
	default:
		return FirstUseAlwaysDeny
	}
}

// RaisesApproval reports whether an unknown domain is escalated to a human
// rather than hard-denied (true for both review modes).
func (m FirstUseMode) RaisesApproval() bool {
	n := m.Normalize()
	return n == FirstUseDenyWithReview || n == FirstUseWaitForReview
}

// Valid reports whether m is empty (unset => default always_deny) or one of the
// three known modes. Used to reject a hand-authored policy with a garbage value
// at the API boundary; runtime reads still fail closed via Normalize.
func (m FirstUseMode) Valid() bool {
	switch m {
	case "", FirstUseAlwaysDeny, FirstUseDenyWithReview, FirstUseWaitForReview:
		return true
	default:
		return false
	}
}

// UnmarshalJSON accepts BOTH the legacy boolean form (true => deny_with_review,
// false => always_deny) and the new string form, so old stored policies whose
// first_use_approval is a JSON boolean keep decoding without a migration.
func (m *FirstUseMode) UnmarshalJSON(b []byte) error {
	t := bytes.TrimSpace(b)
	if len(t) == 0 || string(t) == "null" {
		*m = FirstUseAlwaysDeny
		return nil
	}
	switch t[0] {
	case 't', 'f': // legacy boolean
		var legacy bool
		if err := json.Unmarshal(t, &legacy); err != nil {
			return err
		}
		if legacy {
			*m = FirstUseDenyWithReview
		} else {
			*m = FirstUseAlwaysDeny
		}
		return nil
	default:
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			return err
		}
		// Stored verbatim (not normalized) so validatePolicySpec can reject a
		// garbage value; every runtime read fails closed via Normalize.
		*m = FirstUseMode(s)
		return nil
	}
}

// MaxAllowedDomainsPerSpec is the hostile-input ceiling on one allowed_domains list; the policy
// validators and the composer's overlay check share it.
const MaxAllowedDomainsPerSpec = 256

type RunPolicySpec struct {
	// AllowedDomains is the L2 egress allowlist (exact hosts or "*." wildcards).
	AllowedDomains []string `json:"allowed_domains"`
	// DeniedDomains always wins over AllowedDomains.
	DeniedDomains []string `json:"denied_domains,omitempty"`
	// AllowAllEgress switches L2 egress from default-deny to "allow all (deny-list only)" mode: the
	// proxy allows ANY non-denied PUBLIC host, AllowedDomains may be empty. SECURITY: denied_domains
	// STILL wins, the SSRF/private-IP guard is unaffected, and credential injection STILL requires
	// an EXACT allowlist entry, so allow-all never widens where a secret may be injected.
	AllowAllEgress bool `json:"allow_all_egress,omitempty"`
	// RefuseIPLiterals refuses, under allow_all_egress, every request whose host is an IP address in
	// any spelling (dotted, bare decimal, hex, octal, bracketed or zoned v6, v4-mapped). An address
	// listed exactly in AllowedDomains is still allowed. True only ever narrows.
	RefuseIPLiterals bool `json:"refuse_ip_literals,omitempty"`
	// FirstUseApproval controls how an unknown domain is handled: always_deny,
	// deny_with_review, or wait_for_review. Accepts the legacy boolean on the
	// wire. Inert under allow-all.
	FirstUseApproval FirstUseMode `json:"first_use_approval"`
	// FirstUseHoldSeconds bounds how long a wait_for_review connection is HELD
	// open awaiting a decision before the proxy refuses it. 0/absent keeps the
	// built-in 30s default; a positive value overrides it. Only wait_for_review
	// holds. See internal/egress/proxy configureHold.
	FirstUseHoldSeconds int `json:"first_use_hold_seconds,omitempty"`
	// MaxHolds caps concurrent wait_for_review holds. 0/absent keeps the
	// built-in 16 default. The (N+1)th concurrent held connection fails fast
	// rather than consuming an unbounded goroutine.
	MaxHolds int `json:"max_holds,omitempty"`
	// AllowedMethods optionally restricts HTTP methods (empty = all).
	AllowedMethods []string `json:"allowed_methods,omitempty"`
	// HostRules are per-host method and path rules, one set per layer (HostRuleSet): each set that names
	// a host must allow a request on it, by first match inside that set. Composition appends each
	// layer's sets and never merges them. The proxy inspects every rule host, refuses one it cannot
	// inspect, and allowed_methods still applies on top. Empty imposes nothing.
	HostRules []HostRuleSet `json:"host_rules,omitempty"`
	// MinConfinementClass refuses to launch below this class.
	MinConfinementClass ConfinementClass `json:"min_confinement_class"`
	// EligibleGrants is the ceiling of credential scopes a run may request.
	EligibleGrants []GrantSpec `json:"eligible_grants,omitempty"`
	// AutoStopAfter stops idle sandboxes after this many seconds. 0/absent
	// means never reaped, same as an explicit negative (the reaper skips <=
	// 0); negative exists only to state never-reap intent explicitly.
	AutoStopAfterSec int `json:"auto_stop_after_sec,omitempty"`
	// WorkspaceMounts are host bind mounts injected into the sandbox. TRUST BOUNDARY: authored only
	// on a stored policy or inline create-run request by an admin/SSO-gated operator, never chosen
	// by the in-sandbox agent. validatePolicySpec runs runner.ValidateMount (the same deny-list the
	// docker driver enforces) at write time and again, defense-in-depth, at sandbox-create.
	WorkspaceMounts []WorkspaceMount `json:"workspace_mounts,omitempty"`
	// WorkspaceRepos are additional git repos attached to a run, paralleling WorkspaceMounts for
	// git-cloned (rather than bind-mounted) sources. Same admin/inline authoring surface and trust
	// boundary as WorkspaceMounts: never agent-chosen. validatePolicySpec enforces a unique-target
	// invariant across ALL WorkspaceMounts + WorkspaceRepos dests, so a clone can never land on a
	// bind target or shadow another repo's checkout.
	WorkspaceRepos []WorkspaceRepo `json:"workspace_repos,omitempty"`
	// LLMInspection optionally enables OUTBOUND content inspection at the proxy for brokered LLM
	// routes. Nil/omitted => OFF (the safe default). A guardrail + visibility layer, NOT
	// exfiltration prevention (see internal/contentscan + threatmodel §5.1).
	LLMInspection *LLMInspectionSpec `json:"llm_inspection,omitempty"`
	// UIApps declares the in-sandbox loopback HTTP apps the UI gateway may relay to a browser.
	// OPERATOR-AUTHORED, same trust boundary as WorkspaceMounts: an app is a NAME, a loopback PORT
	// and a PATH — never a command string. The gateway serves ONLY a declared port; `ssh -L` stays
	// the undeclared-port escape hatch.
	UIApps []UIApp `json:"ui_apps,omitempty"`
	// Resources caps sandbox CPU/memory/PIDs/disk. Nil, or a zero field, means "use the platform
	// default" — dispatch fills conservative defaults so EVERY run is capped, the multi-tenant
	// safety control that keeps one runaway/prompt-injected agent from OOM-killing the host,
	// fork-bombing it, or filling storage and taking down sibling runs.
	Resources *ResourceLimits `json:"resources,omitempty"`
	// ToolRules narrows an autonomous run's tool use from a BINARY (`tool_approvals`'s `auto`/`hold`)
	// to a policy: naming a TOOL and an effect (allow/hold/deny) lets "read freely, ask before shell,
	// never fetch the web" become expressible. Operator-authored and evaluated outside the sandbox
	// (proxy-side), so a compromised agent can't rewrite its own rules; it only narrows, and applies
	// only to a run already in `hold`, so a bad rule at worst asks more or refuses a call. Empty
	// preserves today's behaviour.
	ToolRules []ToolRule `json:"tool_rules,omitempty"`
	// ToolArgRules refuses an MCP tool call by its arguments: each rule names one tool's exact name and the
	// conditions its arguments must meet (eq, in, prefix, min, max on a JSON pointer). It only refuses: a
	// call that passes is then decided by tool_rules as before, and the layers' rules are appended, never
	// merged, so a layer can add a rule and never remove one. Evaluated proxy-side.
	ToolArgRules []ToolArgRule `json:"tool_arg_rules,omitempty"`
	// GitPushAnyBranch turns OFF branch-namespace confinement for THIS run's brokered pushes (GitHub
	// App, opted-in git_pat and Azure DevOps Entra lanes). By default the broker forwards a push only
	// under refs/heads/wardyn/<run-id>/, so an agent can't rewrite main — right for an autonomous run,
	// wrong for a human-driven sandbox using an external tool with its own branch names. true =
	// forward to any branch the granted token may write, audited per push; the grant's own GitHub
	// ruleset still bounds what the token can touch. Operator-authored, never agent-settable.
	//
	// ponytail: whole-namespace off, not a per-run allowed-prefix list — add a
	// prefix list when someone needs an external tool AND confinement at once.
	GitPushAnyBranch bool `json:"git_push_any_branch,omitempty"`
	// PushRules declares CONTENT rules for this run's brokered git pushes — WHAT a push may touch,
	// alongside GitPushAnyBranch's WHERE. Nil (every pre-existing policy) means no content rules,
	// byte-identical to that prior wire shape, since every reader keys off IsSet. A policy that sets
	// PushRules while this run's only git-capable grant is ssh_key is legal but UNENFORCEABLE (SSH
	// has no broker seam) — composer.Grade surfaces that as a medium-risk WARNING, never a refusal.
	PushRules *PushRulesSpec `json:"push_rules,omitempty"`
	// AzureDevOpsCapabilities chooses THIS run's capabilities on the per-person Azure DevOps lane,
	// in place of the provider row's default_profile — which is what lets a saved policy act as a
	// saved access profile. It chooses only WITHIN the row's capability_ceiling: dispatch refuses a
	// run naming anything outside it, and the resolver re-checks the live ceiling on every request.
	// Empty/absent keeps the row's default_profile. Inert for a run not on that lane.
	AzureDevOpsCapabilities []adoscope.Capability `json:"azure_devops_capabilities,omitempty"`
	// GitHubCapabilities is AzureDevOpsCapabilities' GitHub twin, with the same meaning: THIS
	// run's GitHub capabilities in place of the GitHub provider row's default_profile, chosen only
	// within the row's capability_ceiling. Empty/absent keeps the row's default_profile. The git
	// lane reads it: a list without code_write withholds the run's pushes to github.com (its tokens
	// are read-only and the proxy refuses the push).
	GitHubCapabilities []ghscope.Capability `json:"github_capabilities,omitempty"`
	// HarnessInnerWalls chooses the harness's own walls inside Wardyn's: its sandbox and where its
	// approvals happen (#2822). Nil keeps what the run's harness, lane and autonomy level give today.
	// A choice only narrows: the create door refuses a run whose walls it cannot meet, a looser one
	// included, so a policy never widens what Wardyn allows.
	HarnessInnerWalls *HarnessInnerWalls `json:"harness_inner_walls,omitempty"`
	// Desktop sets the desktop's clipboard and file-transfer rules by direction (#2967). Nil is
	// the defaults: paste in and upload allowed, copy out and download blocked.
	Desktop *DesktopControls `json:"desktop,omitempty"`
	// Outage is the policy's say over its runs' outage terms (#4082): a shorter allowance than the site's, strict, and
	// what a long outage does to an unattended run. Nil takes the site's allowance, not strict, kept.
	Outage *OutageControls `json:"outage,omitempty"`
	// Recording is how much of a run under this policy is recorded (RecordingLevel); empty chooses
	// nothing, and the organisation's level applies (types.RecordingChoice). A ceiling's level is a
	// minimum: a policy under it may record more, never less.
	Recording RecordingLevel `json:"recording,omitempty"`
	// RecordingOutput is where a recorded run's terminal output is kept (RecordingOutput); empty is stream. A
	// ceiling's recording-only is a minimum: a policy under it may not stream.
	RecordingOutput RecordingOutput `json:"recording_output,omitempty"`
	// DataOut is the run's rule for content leaving it (docs/POLICIES.md#data_out). "" is allowed.
	DataOut TransferRule `json:"data_out,omitempty"`
	// LocalFolders are the walls for folders from a person's computer (docs/POLICIES.md#local_folders). nil is none.
	LocalFolders *LocalFolderRules `json:"local_folders,omitempty"`
	// Kernel is the run's in-kernel controls (docs/POLICIES.md#kernel). Nil asks for none.
	Kernel *KernelControls `json:"kernel,omitempty"`
}

// HarnessInnerWalls is a harness's own walls inside the sandbox. On a policy each field is a choice
// ("" chooses nothing on that axis); on a run or a Review fact it is what the harness launches with,
// where an empty SandboxMode is the harness's own default, which Wardyn does not set.
type HarnessInnerWalls struct {
	SandboxMode string `json:"sandbox_mode,omitempty"`
	Approvals   string `json:"approvals,omitempty"`
}

// The inner-wall values. InnerSandboxWorkspaceWrite and InnerSandboxReadOnly name the harness's
// own sandbox modes; Wardyn binds Codex to them where its sandbox starts (CC2 workspace-write on a
// background run, CC3 both), and the create door refuses them anywhere else.
const (
	InnerSandboxOff            = "off"
	InnerSandboxWorkspaceWrite = "workspace-write"
	InnerSandboxReadOnly       = "read-only"

	InnerApprovalsHarness = "harness" // the harness asks the person at its prompt
	InnerApprovalsWardyn  = "wardyn"  // the call waits on a Wardyn approval (the hold lane)
	InnerApprovalsNone    = "none"    // nothing asks
)

// PushRulesSpec declares content rules for a run's brokered git pushes — the counterpart to
// GitPushAnyBranch's branch confinement: WHAT a push may touch, not WHERE it may land.
// A closed struct, deliberately not
// a free-form rules map: an open map evades the strict-field JSON decoder and the doc-census test,
// so a typo'd key would silently do nothing instead of failing at write time. This type stores and
// validates; how DenyPathSegments entries MATCH is the git broker's
// (internal/egress/proxy/push_rules.go), reading them on both brokered lanes.
type PushRulesSpec struct {
	// DenyPaths are path patterns (e.g. ".github/workflows/**") the broker
	// refuses in a push: "**" crosses path segments, "*" and "?" do not, and
	// the pattern is anchored at the repository root. A trailing "/" means
	// everything beneath the directory (DenyPathSegments).
	DenyPaths []string `json:"deny_paths,omitempty"`
	// MaxInspectPackMiB caps how much of an incoming push the broker buffers
	// before refusing it as too large. 0/absent takes the broker's own default,
	// below the authored maximum so raising this is a real remedy; bounded
	// 0..64 by validatePolicySpec.
	MaxInspectPackMiB int `json:"max_inspect_pack_mib,omitempty"`
	// RequireReviewPaths are patterns in DenyPaths' language whose match HOLDS
	// a push for an admin's decision instead of refusing it. A deny match wins
	// over a review match; an unattended run refuses rather than holding.
	RequireReviewPaths []string `json:"require_review_paths,omitempty"`
	// HoldSeconds is how long a held push waits for that decision before it
	// is refused. 0/absent means 120; bounded 0..600 by validatePolicySpec.
	HoldSeconds int `json:"hold_seconds,omitempty"`
	// HoldUnattended says what a push that require_review_paths matches does on an unattended run. "hold"
	// holds it for an approver's decision, up to hold_seconds, instead of refusing it at once; a hold that
	// runs out leaves the request pending, so the same commits go through once it is approved (#3926). ""
	// and "refuse" refuse it, as before. In a ceiling, "refuse" forbids "hold" below it. A push rule set
	// carries the policy's value, since each set is a copy of the policy's push_rules.
	HoldUnattended string `json:"hold_unattended,omitempty"`
	// DenyNewExecutables refuses a push that adds an executable file or makes an existing file
	// executable; an edit to a file that was executable already passes. Where the pack does not
	// show the base, the forge must (GitHub lanes only), or the push is refused. false/absent is off.
	DenyNewExecutables bool `json:"deny_new_executables,omitempty"`
	// MaxFileSizeMiB refuses a push that introduces a file larger than this many MiB, or one whose
	// size the pack does not carry and the forge cannot show unchanged. 0/absent is off; bounded
	// 0..1024 by validatePolicySpec.
	MaxFileSizeMiB int `json:"max_file_size_mib,omitempty"`
	// DenyAll refuses every push to every remote: content, ref updates and deletes. It only adds a
	// refusal, so a meet ORs it and a ceiling's true is kept. false/absent is off.
	DenyAll bool `json:"deny_all,omitempty"`
}

// The values of PushRulesSpec.HoldUnattended.
const (
	HoldUnattendedHold   = "hold"
	HoldUnattendedRefuse = "refuse"
)

// IsSet reports whether this spec carries an actual rule — NOT a bare != nil. An all-zero-but-non-nil
// *PushRulesSpec (a literal `push_rules: {}`) says nothing about what a push may touch and must
// read exactly like an absent one wherever consulted (composer's clamp/risk grade, the broker's
// advertisement/enforcement) — one method so those readers can't drift.
func (s *PushRulesSpec) IsSet() bool {
	return s != nil && (len(s.DenyPaths) > 0 || len(s.RequireReviewPaths) > 0 || s.MaxInspectPackMiB > 0 ||
		s.MaxFileSizeMiB > 0 || s.DenyNewExecutables || s.DenyAll)
}

// DenyPathSegments is the one reading of a push_rules.deny_paths entry, shared by write-time
// validation and the broker's matcher so the two cannot disagree. A leading "/" is dropped
// (patterns anchor at the root either way); a trailing "/" means everything beneath (the
// .gitignore/CODEOWNERS spelling), so "infra/" reads as "infra/**". An empty, "." or ".." segment
// is refused — git never stores such a path, so it would silently match nothing and read as
// enforcement that isn't there. Invalid UTF-8 and leading/trailing whitespace are refused too (a
// near-certain typo).
func DenyPathSegments(pattern string) ([]string, error) {
	if !utf8.ValidString(pattern) {
		return nil, fmt.Errorf("%q is not valid UTF-8", pattern)
	}
	p := strings.TrimPrefix(pattern, "/")
	if strings.TrimSpace(p) != p {
		return nil, fmt.Errorf("%q has leading or trailing whitespace (almost certainly a typo)", pattern)
	}
	if strings.HasSuffix(p, "/") {
		p += "**"
	}
	segs := strings.Split(p, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return nil, fmt.Errorf("%q has an empty, \".\" or \"..\" path segment, which no git path contains", pattern)
		}
	}
	return segs, nil
}

// ToolEffect is what a matching ToolRule does with the call.
type ToolEffect string

const (
	// ToolAllow runs the call with no human in the loop. It is still recorded.
	ToolAllow ToolEffect = "allow"
	// ToolHold raises an approval and blocks — today's behaviour for every call.
	ToolHold ToolEffect = "hold"
	// ToolDeny refuses the call without asking anyone.
	ToolDeny ToolEffect = "deny"
	// ToolApproveEach makes every call of one remote MCP tool wait for a person's yes on that
	// call and its exact arguments; the proxy then sends exactly what was approved, once. It is
	// stricter than hold (which leaves the asking to the harness) and looser than deny. It is
	// available with no switch: nothing names it until a policy, a wall or a person writes it,
	// and writing it can only make a tool stricter.
	ToolApproveEach ToolEffect = "approve_each"
)

// ValidToolEffect reports whether e is one of the four effects. A closed enum,
// checked at every ingest point: an unrecognised effect must be a 400, never a
// silently-ignored rule that reads as enforcement.
func ValidToolEffect(e ToolEffect) bool {
	switch e {
	case ToolAllow, ToolHold, ToolApproveEach, ToolDeny:
		return true
	}
	return false
}

// ToolEffectStrictness is the one order every layer ranks tool effects by: allow < hold <
// approve_each < deny. Clamp, meet, Leq and the proxy's strictest-of-sets all call it, so a new
// effect cannot be ranked differently in two places. "" is no opinion and ranks below allow, so
// a caller that starts from "" and takes the stricter ends on the first real effect. An effect
// this build does not know ranks with deny: a table that forgot it fails closed, never open.
func ToolEffectStrictness(e ToolEffect) int {
	switch e {
	case "":
		return -1
	case ToolAllow:
		return 0
	case ToolHold:
		return 1
	case ToolApproveEach:
		return 2
	}
	return 3
}

var (
	exactToolNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	mcpToolNameRE   = regexp.MustCompile(`^mcp__.+__.+$`)
)

// ValidToolRule is ValidToolEffect for a whole rule: the effect is one of the four, and
// approve_each is written only on one tool's exact MCP name (mcp__<server>__<tool>), never on a
// pattern, a built-in tool or the "*" default. Every door that reads a rule calls it.
func ValidToolRule(r ToolRule) error {
	if !ValidToolEffect(r.Effect) {
		return fmt.Errorf("tool %q has unknown effect %q", r.Tool, r.Effect)
	}
	if r.Effect == ToolApproveEach && !(exactToolNameRE.MatchString(r.Tool) && mcpToolNameRE.MatchString(r.Tool)) {
		return fmt.Errorf("tool %q cannot be approve_each: it applies to one MCP tool's exact name, mcp__<server>__<tool>", r.Tool)
	}
	return nil
}

// HasApproveEach reports whether any rule in the run-wide list or in any harness's set is
// approve_each. The sealed proxy config carries its mcp_approve_each key exactly then.
func HasApproveEach(rules []ToolRule, sets []HarnessToolRules) bool {
	if slices.ContainsFunc(rules, func(r ToolRule) bool { return r.Effect == ToolApproveEach }) {
		return true
	}
	return slices.ContainsFunc(sets, func(s HarnessToolRules) bool {
		return s.Default == ToolApproveEach || slices.ContainsFunc(s.Rules, func(r ToolRule) bool { return r.Effect == ToolApproveEach })
	})
}

// ToolRule is one entry in ToolRules: a tool NAME and what to do with it. Tool is matched exactly
// and case-sensitively against the name the harness reports (e.g. "Read", "Bash", "WebFetch") —
// deliberately not a pattern, since a glob invites a rule that reads narrower than it matches, and
// the set of tools a harness exposes is small and enumerable. The one wildcard is the literal "*",
// which sets the default for unmatched tools.
type ToolRule struct {
	Tool   string     `json:"tool"`
	Effect ToolEffect `json:"effect"`
}

// Digest is the lowercase hex SHA-256 of the spec's JSON. It names a run's effective policy as the
// run.policy.resolve row records it, in canonical JSON under JSONB's rules (CanonicalJSONB): reading that row's data back into a RunPolicySpec drops the keys
// that are not policy, so the digest can be recomputed from the stored row. It is evidence, not
// enforcement, and comparable within one Wardyn version: a release that adds a field without omitempty
// changes the digest of the same policy.
func (s RunPolicySpec) Digest() string {
	// A RunPolicySpec holds no channel, func or non-finite float, so Marshal cannot fail.
	b, _ := json.Marshal(s)
	// Canonical, because a grant scope is a json.RawMessage that keeps its writer's member order and
	// spelling, while the audit table's JSONB rewrites both: the digest of the stored row must be the
	// digest of the spec.
	c, err := CanonicalJSONB(b)
	if err != nil {
		c = b // only nesting over 10000 levels gets here; the Marshal bytes are hashed as they are
	}
	b = c
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Clone returns a deep copy: every slice/pointer field is reallocated, so the copy shares no
// backing array with the receiver. A plain `spec := other` is a SHALLOW copy — slice headers still
// point at the original's backing array, making the process-global default policy aliasable: a
// per-run `append` to AllowedDomains wrote into the shared spare capacity, so two concurrent
// create-runs raced on the same element (one run's egress domain silently replacing another's), and
// any in-place mutation leaked into every later run. Callers deriving a per-run/per-request spec
// from a shared one must Clone first.
func (s RunPolicySpec) Clone() RunPolicySpec {
	out := s // shallow: copies the scalars; slice/pointer fields fixed up below.
	out.AllowedDomains = append([]string(nil), s.AllowedDomains...)
	out.DeniedDomains = append([]string(nil), s.DeniedDomains...)
	out.AllowedMethods = append([]string(nil), s.AllowedMethods...)
	out.HostRules = CloneHostRuleSets(s.HostRules)
	out.EligibleGrants = append([]GrantSpec(nil), s.EligibleGrants...)
	out.WorkspaceMounts = append([]WorkspaceMount(nil), s.WorkspaceMounts...)
	out.WorkspaceRepos = append([]WorkspaceRepo(nil), s.WorkspaceRepos...)
	out.UIApps = append([]UIApp(nil), s.UIApps...)
	for i := range out.UIApps {
		out.UIApps[i].Callers = append([]string(nil), s.UIApps[i].Callers...)
	}
	out.ToolRules = append([]ToolRule(nil), s.ToolRules...)
	out.ToolArgRules = CloneToolArgRules(s.ToolArgRules)
	out.AzureDevOpsCapabilities = append([]adoscope.Capability(nil), s.AzureDevOpsCapabilities...)
	out.GitHubCapabilities = append([]ghscope.Capability(nil), s.GitHubCapabilities...)
	if s.LLMInspection != nil {
		li := *s.LLMInspection
		// Deep-copy the nested slice fields too, or this "clone" still aliases
		// the receiver's backing arrays through the copied pointer.
		li.WorkspaceSecretNames = append([]string(nil), s.LLMInspection.WorkspaceSecretNames...)
		li.WorkspaceSecretValues = append([]string(nil), s.LLMInspection.WorkspaceSecretValues...)
		li.ClassifiedMarkers = append([]string(nil), s.LLMInspection.ClassifiedMarkers...)
		out.LLMInspection = &li
	}
	if s.Resources != nil {
		r := *s.Resources
		out.Resources = &r
	}
	if s.HarnessInnerWalls != nil {
		w := *s.HarnessInnerWalls
		out.HarnessInnerWalls = &w
	}
	if s.Desktop != nil {
		d := *s.Desktop
		out.Desktop = &d
	}
	if s.Outage != nil {
		o := *s.Outage
		out.Outage = &o
	}
	if s.PushRules != nil {
		pr := *s.PushRules
		pr.DenyPaths = append([]string(nil), s.PushRules.DenyPaths...)
		pr.RequireReviewPaths = append([]string(nil), s.PushRules.RequireReviewPaths...)
		out.PushRules = &pr
	}
	out.LocalFolders = s.LocalFolders.Clone()
	if s.Kernel != nil {
		k := *s.Kernel
		out.Kernel = &k
	}
	return out
}

// DetectorSidecarFormatPresidio is the one detector_sidecar_format other than Wardyn's own.
const DetectorSidecarFormatPresidio = "presidio"

// AuthoredSecretValuesProblem refuses raw workspace_secret_values on a write: only dispatch fills them, in memory,
// on the copy handed to the proxy, and a writer names the secrets in workspace_secret_names instead. nil when
// li is nil or carries none.
func (li *LLMInspectionSpec) AuthoredSecretValuesProblem() error {
	if li == nil || len(li.WorkspaceSecretValues) == 0 {
		return nil
	}
	return errors.New("llm_inspection.workspace_secret_values may not be set on a policy write " +
		"(it is resolved internally, store->proxy, at dispatch — see workspace_secret_names)")
}

// LLMInspectionSpec configures optional outbound LLM prompt inspection for a
// run. The zero value (or a nil *LLMInspectionSpec on the policy) means OFF.
type LLMInspectionSpec struct {
	// Mode is "off" (default), "alert" (scan + audit, forward unchanged), or
	// "block" (a qualifying finding refuses the request). "" == "off".
	Mode string `json:"mode"`
	// WorkspaceSecretNames are operator-declared secret NAMES, resolved against the at-rest secret
	// store — the field an operator/admin actually AUTHORS. A name is not sensitive the way a value
	// is, so it may freely appear in a stored policy row. Resolved to WorkspaceSecretValues ONLY at
	// dispatch, in memory, on the per-dispatch policy copy handed to the proxy.
	WorkspaceSecretNames []string `json:"workspace_secret_names,omitempty"`
	// WorkspaceSecretValues are the RESOLVED secret VALUES the run must not leak into a prompt — the
	// v1 detection corpus the proxy actually matches against. NOT an authoring field:
	// validatePolicySpec refuses a non-empty value here on every policy write. Populated ONLY by
	// dispatch, in memory; every other copy carries names only, values redacted to a count. NEVER
	// logged. Values shorter than the masking floor are ignored.
	WorkspaceSecretValues []string `json:"workspace_secret_values,omitempty"`
	// DetectSecrets enables the known-secret detector (exact match against WorkspaceSecretValues).
	// At least one Detect* must be true when Mode != off.
	DetectSecrets bool `json:"detect_secrets,omitempty"`
	// DetectSecretPatterns enables the regex catalog of well-known secret formats (AWS/GitHub/Slack/
	// Google keys, PEM keys, JWTs, Stripe) — higher precision than entropy but can false-positive on
	// example/test keys in code.
	DetectSecretPatterns bool `json:"detect_secret_patterns,omitempty"`
	// DetectEntropy enables the Shannon-entropy detector (high FP in code; medium
	// severity so a strict block_min_severity can exclude it). Off by default.
	DetectEntropy bool `json:"detect_entropy,omitempty"`
	// DetectPII enables the regex/Luhn PII detector (best-effort, many misses and false hits; low and
	// medium severity, which the default block_min_severity blocks). Off by default.
	DetectPII bool `json:"detect_pii,omitempty"`
	// DetectorSidecarURL, when set, adds an out-of-process detection sidecar the proxy POSTs each
	// span to. Trusted operator config. A sidecar error/timeout/non-200 respects on_scanner_error
	// like any other scanner error: fail-OPEN by default, fail-CLOSED when on_scanner_error=block —
	// so block mode with the sidecar as the SOLE detector DOES guarantee a block on sidecar failure.
	DetectorSidecarURL string `json:"detector_sidecar_url,omitempty"`
	// DetectorSidecarFormat names the request and reply format the sidecar speaks. Unset (the
	// default, so an existing policy keeps working unchanged) is Wardyn's own format; the only
	// other value is "presidio" (DetectorSidecarFormatPresidio), the analyzer's /analyze API, so
	// an operator can point detector_sidecar_url at an unmodified Presidio. It needs
	// detector_sidecar_url. In block mode it also needs block_min_severity of at least medium,
	// because Presidio reports ordinary code text (dates, names, URLs, ids) as entities and the
	// default threshold would refuse such prompts.
	DetectorSidecarFormat string `json:"detector_sidecar_format,omitempty"`
	// ClassifiedMarkers are operator-defined literal markers (e.g. "INTERNAL ONLY",
	// "CONFIDENTIAL//NOFORN") whose presence in outbound content flags a
	// classified-content leak. Case-insensitive substring match; category "classified".
	ClassifiedMarkers []string `json:"classified_markers,omitempty"`
	// ScanAttachments opts into decoding+scanning base64 image/document attachment
	// bytes in a prompt (off by default — binary, large, high-FP).
	ScanAttachments bool `json:"scan_attachments,omitempty"`
	// InspectForwardEgress extends inspection from the LLM routes to the GENERIC plaintext-HTTP
	// forward path, so a custom (non-LLM) HTTP connector's POST/PUT body is scanned too. Off by
	// default. (HTTPS connectors tunnel via opaque CONNECT and remain uninspected unless MITM'd.)
	InspectForwardEgress bool `json:"inspect_forward_egress,omitempty"`
	// MaxScanBytes caps the size of a single extracted span scanned; 0 => a
	// built-in default. A larger span is skipped (fail-open) and recorded.
	MaxScanBytes int `json:"max_scan_bytes,omitempty"`
	// OnScannerError selects behavior when the scanner ERRORS (e.g. an
	// unparseable body): "pass" (default, fail-open) or "block".
	OnScannerError string `json:"on_scanner_error,omitempty"`
	// RequireInspectableLLM, when true, refuses to schedule a run whose resolved LLM transport is
	// opaque (subscription-OAuth/Bedrock CONNECT) and therefore cannot be inspected — fail-closed,
	// like MinConfinementClass. Default false only WARNS (the common subscription user isn't punished).
	RequireInspectableLLM bool `json:"require_inspectable_llm,omitempty"`
	// InterceptTLS opts the run into TLS-MITM of opaque CONNECT tunnels to known LLM hosts
	// (Anthropic/OpenAI), making the subscription-OAuth path inspectable. TRUST BOUNDARY: the
	// control plane provisions a per-run CA — the PRIVATE key goes only to the proxy sidecar; the
	// sandbox trusts only the CA's PUBLIC cert. Adds a CA trust dependency inside the sandbox. Off by default.
	InterceptTLS bool `json:"intercept_tls,omitempty"`
	// BlockMinSeverity is the minimum finding severity that triggers a block in
	// "block" mode ("info"|"low"|"medium"|"high"|"critical"; "" => low). "info" also blocks the
	// report-only findings of the generic secret rules, which no lower setting reaches.
	BlockMinSeverity string `json:"block_min_severity,omitempty"`
}

// WorkspaceMount is one operator/policy-controlled host bind mount. Source is a host path (must be
// an absolute, cleaned path not under a denied location); Target is the in-container path (must be
// under an allowed prefix, e.g. /home/agent, /work, or /workspace). ReadOnly is a *bool so the safe
// default is read-only: omitted (nil) means read-only, and read-write requires the policy author to
// explicitly set "read_only": false (a plain bool would default to the unsafe direction). Use
// ReadOnlyOrDefault to resolve it.
type WorkspaceMount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly *bool  `json:"read_only,omitempty"`
}

// ReadOnlyOrDefault resolves the mount's effective read-only flag: an OMITTED
// (nil) read_only defaults to true (read-only), the safe default. Read-write is
// returned only when the policy explicitly set read_only=false.
func (m WorkspaceMount) ReadOnlyOrDefault() bool {
	if m.ReadOnly == nil {
		return true
	}
	return *m.ReadOnly
}

// WorkspaceRepo is one operator/policy-controlled git repo attached to a run, paralleling
// WorkspaceMount for git-cloned (rather than bind-mounted) sources. Repo is a slug/URL validated
// the same way the legacy single-repo AgentRun.Repo field is. Target is an optional in-container
// clone destination; empty defers to the ~/work/<name> convention (not resolved here). Ref is an
// optional git ref (branch/tag/sha); empty clones the remote's default branch. Carried as a 4th
// tab-separated field in WARDYN_REPOS for agent-run-lib.sh's clone_one.
type WorkspaceRepo struct {
	Repo   string `json:"repo"`
	Target string `json:"target,omitempty"`
	Ref    string `json:"ref,omitempty"`
}

// UIApp is one declared in-sandbox HTTP app the UI gateway may relay to (RunPolicySpec.UIApps).
// Name, Port and Path, plus the optional inbound declaration below; no command string: Name identifies the app to the operator and the launcher
// convention (/usr/local/bin/wardyn-ui-<name>), constrained to a short lower-case slug since it
// reaches a filesystem path and a URL query (never a slash, space, or ".."); Port is the port the
// app listens on INSIDE the sandbox, on 127.0.0.1 (the sandbox has no other reachable address);
// Path is where the app's UI lives, the landing path after the gateway's ticket handoff — empty means "/".
//
// Inbound marks the port as callable from outside the run through the gateway, with or without a terminal;
// Callers names who besides the run's owner may call it (user:<sub or email>, group:<name> or
// service:<name>) and is meaningful only with Inbound. Both are part of the effective policy, so they are
// fixed at create.
type UIApp struct {
	Name    string   `json:"name"`
	Port    int      `json:"port"`
	Path    string   `json:"path,omitempty"`
	Inbound bool     `json:"inbound,omitempty"`
	Callers []string `json:"callers,omitempty"`
	// Kind is UIAppKindDesktop for an app that serves a desktop, "" for any other (IsDesktop).
	Kind string `json:"kind,omitempty"`
}

// PathOrRoot is Path with the empty default applied.
func (a UIApp) PathOrRoot() string {
	if a.Path == "" {
		return "/"
	}
	return a.Path
}

// UIAppKindDesktop is the one UIApp.Kind. The app serves a desktop, so the UI gateway relays it as it relays the
// noVNC app, whatever its name: its WebSockets are RFB under the run's desktop rules or they close, it is recorded
// as a desktop, and deny_interactive closes it (docs/UI-SANDBOXES.md). The kind only adds those rules to an app.
const UIAppKindDesktop = "desktop"

// UIAppDesktopName is the noVNC image's app (deploy/images/novnc): a desktop with or without the kind.
const UIAppDesktopName = "novnc"

// IsDesktop is whether a serves a desktop: declared with the desktop kind, or the noVNC image's app.
func (a UIApp) IsDesktop() bool { return a.Kind == UIAppKindDesktop || a.Name == UIAppDesktopName }

// ResourceLimits caps a sandbox's resource consumption. A ZERO field means "use
// the platform default": the dispatch path fills conservative defaults (e.g.
// 2000m CPU, 4096 MiB, 512 PIDs) so even a policy that sets no limits still runs
// capped. DiskMiB is best-effort and depends on the storage driver supporting a
// per-container quota (fail-closed/warn when a cap is demanded but unsupported).
type ResourceLimits struct {
	CPUMillis int `json:"cpu_millis,omitempty"` // milli-CPU; 2000 = 2 vCPU
	MemoryMiB int `json:"memory_mib,omitempty"` // hard memory cap in MiB
	PidsLimit int `json:"pids_limit,omitempty"` // max processes/threads (fork-bomb guard)
	DiskMiB   int `json:"disk_mib,omitempty"`   // writable storage cap in MiB (best-effort)
}
