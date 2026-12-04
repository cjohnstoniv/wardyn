// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package groundtruth

import (
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// In-kernel enforcement (kernel.enforce: on): the Kubernetes runner gives a CC1 run's agent pod its own Tetragon
// TracingPolicyNamespaced, selected to that one pod by podSelector, and the ingest maps what that policy enforced.
// Wardyn writes the policy; Tetragon decides in the kernel.
const (
	// ActionEnforceBlocked is an Override Tetragon applied: the hooked call returned an error to the caller and did
	// not happen. Only an event whose action is Override is recorded under it.
	ActionEnforceBlocked = "kernel.enforce.blocked"
	// ActionEnforceKilledAfter is a kill-only action: Tetragon killed the process during the call, which may still
	// have taken effect. Never recorded as blocked.
	ActionEnforceKilledAfter = "kernel.enforce.killed_after"
)

// SubtypeEnforce is data.subtype on both enforcement rows.
const SubtypeEnforce Subtype = "enforce"

// EnforcePolicyPrefix starts the name of every policy the runner writes; the rest is the run id.
const EnforcePolicyPrefix = "wardyn-enforce-"

// EnforceHook is the one kernel function the policy hooks: the exec permission check, a security_ hook Tetragon
// overrides with fmod_ret (kernel 5.7 and later, BTF) and a non-zero error.
const EnforceHook = "security_bprm_check"

// EnforceLoaderMessage names the loader action. It denies an exec whose file is a dynamic loader at its usual name,
// so a direct `ld-linux… ./program` fails; it does not stop loader use (a loader copied under another name, or a
// program's own interpreter, which the kernel opens without this check).
const EnforceLoaderMessage = "direct loader exec denied"

// EnforceLoaderSuffixes are the loader file names the action matches by path suffix (Tetragon's Postfix operator,
// at most four values per match): x86_64's glibc and musl loaders, the two the hosted qualification proves. The
// arm64 names are not listed, since no qualification runs on an arm64 kernel; on an arm64 node the action denies
// nothing.
var EnforceLoaderSuffixes = []string{"/ld-linux-x86-64.so.2", "/ld-musl-x86_64.so.1"}

// EnforceSentinelName is the file the pod's attach check executes: the policy denies its exec without posting an
// event, so a denied exec proves the policy is enforcing in that container, and a run that cannot prove it is refused.
const EnforceSentinelName = "wardyn-enforce-sentinel"

// Tetragon's KprobeAction names for the two actions the ingest maps.
const (
	tetragonActionOverride = "KPROBE_ACTION_OVERRIDE"
	tetragonActionSigkill  = "KPROBE_ACTION_SIGKILL"
)

// IsEnforcePolicy reports whether a Tetragon policy name is one the runner writes.
func IsEnforcePolicy(name string) bool {
	return strings.HasPrefix(name, EnforcePolicyPrefix)
}

// mapEnforce maps an event from a Wardyn enforcement policy: an applied Override to kernel.enforce.blocked, a kill to
// kernel.enforce.killed_after. Any other action from such a policy is no enforcement and is dropped.
func (m *Mapper) mapEnforce(p *TetragonProcess, e *TetragonProcessKprobe, node string) (types.AuditEvent, bool) {
	var action string
	switch strings.TrimSpace(e.Action) {
	case tetragonActionOverride:
		action = ActionEnforceBlocked
	case tetragonActionSigkill:
		action = ActionEnforceKilledAfter
	default:
		return types.AuditEvent{}, false
	}
	path := kprobePath(e)
	runID, correlation := m.correlate(p)
	if runID != nil && e.PolicyName != EnforcePolicyPrefix+runID.String() {
		return types.AuditEvent{}, false // a run's pod answers only to its own policy; another's is not its enforcement
	}
	data := EventData{
		Stream:      Stream,
		Subtype:     SubtypeEnforce,
		CgroupID:    p.CgroupID,
		ContainerID: containerID(p),
		Node:        node,
		Pod:         podOf(p),
		Path:        path,
		Policy:      e.PolicyName,
		Message:     e.Message,
		Correlation: correlation,
	}
	data.Pid, data.ExecID, data.ParentExecID = lineage(p, e.Parent)
	return auditFor(runID, action, path, "denied", data), true
}
