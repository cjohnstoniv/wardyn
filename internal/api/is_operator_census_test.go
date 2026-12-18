// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

// isOperatorCensus is the FROZEN list of production functions that ask
// isOperator, with how many times each asks. isOperator is the route tier, the
// credential namespace and the run-reach predicate; the run seams ask
// runUngoverned instead (govern_admin.go), and the two answer differently once
// WARDYN_GOVERN_ADMIN_RUNS is on. A new isOperator call therefore has to be
// classified before it merges: a run seam belongs on runUngoverned, anything
// else belongs here with its reason.
//
// Keyed by (file, enclosing function), never by line number, so a sibling lane
// editing the same file does not red this test. See
// docs/design/0.8/0.8.6-cadm.md (D9, "Seam census").
var isOperatorCensus = map[string]int{
	// Route tier: the mode changes no route's class.
	"http.go:requireOperator": 1,
	// Reach: who may write or read what they do not own.
	"helpers.go:ownsWorkspaceOrAdmin":     1,
	"helpers.go:ownsRunOrSuperAdmin":      1,
	"helpers.go:workspaceReadTierFor":     1,
	"workloads.go:workloadReadTier":       1, // an operator reads another owner's workload in full, as workspaceReadTierFor reads a workspace
	"workloads.go:restartRequester":       1, // an operator's restart reaches the workload on its own standing, so it carries no sponsorship condition (mayReachWorkloadsOf)
	"workloads.go:mayReachWorkloadsOf":    1, // reach: an operator restarts another owner's workload (workloadOwnerOf, launches), and canRestartWorkload's display flag reads the same rule and grants nothing; the launch is the owner's own run create
	"attach_ticket.go:handleAttachTicket": 1, // the ticket's reach stamp; its reach is admitRunEntry's
	"desktop_files.go:desktopRun":         1, // the entry rule (mayEnterRun) and the skip of deny_ui_apps and deny_interactive, as the ticket's
	// A desktop sign-in's begin and share: the skip of deny_ui_apps and deny_interactive, as the ticket's.
	"run_desktop_signin.go:handleBeginDesktopSignin": 1,
	"run_desktop_signin.go:handleShareDesktopSignin": 1,
	"attach.go:refuseAttachEntry":                    1,
	"run_entry.go:getRunForEntry":                    1,
	"sshkeys.go:handleAddSSHKey":                     1,
	// The assistant's checks: reviewFor's super flag, asked on the capped person context (false under the cap).
	"assistant_tools_checks.go:assistantReviewCaller": 1,
	// A VM desktop's agent pause and resume: the entry rule (mayEnterRun) and the super admin's
	// 403 on a run that is not theirs. The pause then holds deny_ui_apps and deny_interactive for every caller.
	"run_desktop_vm_signin.go:mayPauseDesktopAgent": 1,
	// The interactive entry rule an attach ticket and a takeover share: the owner rule's
	// super-admin arm, and the super admin's 403 on a run that is not theirs.
	"run_entry.go:admitRunEntry": 2,
	// A takeover's entry: who may learn the request exists, and the deny_interactive door
	// keyed on the role the ticket it leads to is stamped with (refuseAttachEntry's ticket
	// lane); the governed-admin answer is adminDoorExempt's, as there.
	"approvals_takeover.go:loadTakeover": 1,
	// POST /runs/{id}/exec: the skip of deny_interactive, as SSH authentication's (sshAuth); the
	// governed-admin answer is adminDoorExempt's, as there.
	"run_exec.go:handleRunExec": 1,
	// Base images (design final §3): the security tier writes prewrapped rows only, and a delete
	// authorizes the stored kind (and force) before naming any workspace.
	"base_images.go:mayWriteBaseImageKind": 1,
	"base_images.go:handleDeleteBaseImage": 1,
	// Reach: organisation templates are written with the effective role, so the
	// User view publishes to the organisation as the member it is.
	"template_list.go:templateCallerOf": 1,
	// Reach: a launch's carrier follows mayLaunchWorkspace, so an operator, who
	// reaches every workspace, owes no person's own mount gate.
	"workspace_refs.go:launchCarrierRule": 1,
	// Display only, it grants nothing: a member refused a folder scan by a stale workspace is not told that
	// workspace's name or owner (another member's workspace is a 404 to them everywhere else); an operator,
	// who reaches every workspace, reads the named sentence the audit row keeps.
	"workspace_refs.go:scanRefusalFor": 1,
	// Credential namespace.
	"runs_policy.go:secretOwnerFromRequest":         1,
	"inline_policy_bounds.go:boundEnvSecretPosture": 1,
	"secrets.go:handlePutSecret":                    1,
	"secrets.go:secretOwnerParam":                   1,
	"secrets.go:handleListSecrets":                  1,
	// An operator reads every secret name, so removing one from a run is not an
	// ownership question for it.
	// The second bounds a removal on stored policy content to the member's own grants.
	"run_overrides_apply.go:applySecretOverrides": 2,
	// An operator reading another person's terminal text through a run's output is audited, as a replay is.
	"run_output.go:auditRunOutputRead": 1,
	// Reading a recording is a privacy surface, not a launch.
	"recording.go:recordingAuthorizer": 1,
	"recording.go:recordingReader":     1,
	// The deployer funnel, admin read projections and display tiers.
	"setup.go:handleSetupStatus":                   3, // the third gates the substrate_health row: operator-only, so a member poll never probes the substrate
	"setup_integrations.go:handleListIntegrations": 1,
	// A member's Checks are redacted, so a member poll never probes the image store.
	"setup_claude_signin_image.go:claudeSignInImageRows": 1,
	// Key custody and the KEK row: handleSetupStatus redacts every check for a non-operator, so
	// their inputs are not read for one.
	"setup_checks_kek.go:kekLocalRows":    1,
	"setup_checks_kek.go:kekWrapQuantum":  1, // the wrap-posture row (which wraps are quantum-vulnerable): an operator-only read, a member poll never reads the posture
	"setup_checks_keys.go:keyCustodyRows": 1,
	"me.go:handleMe":                      3,
	// A member's backend row names neither the probe error nor the substrate.
	"compose_setup.go:setupBackendItem": 1,
	// Compares stamped tiers: the switch must not change whether a demotion
	// revokes tokens.
	"apitokens.go:roleSnapshotDrops": 2,
	// List and read only; the launch check is presetLaunchOpenTo.
	"presets.go:presetOpenTo": 1,
	// Drive storage layout on the security-tier drive routes: the directory
	// name, writability past the drive's posture, and the host path stay the
	// super admin's.
	"user_drives.go:handleGetUserDrives":            1, // a security admin reads the allow-listed projection
	"user_drives_preview.go:handlePreviewUserDrive": 1,
	"user_drives_tier.go:upsertUserDriveGrantAs":    1,
	// A drive's allocation to an issuer portal is the super admin's write; a security admin is refused.
	"user_drives_portal.go:upsertPortalDriveGrant": 1,
	// A suspend that sets a purge deadline schedules the permanent act, so it is the super admin's, as the
	// purge route is; a security admin is refused before anything is written.
	"person_suspend.go:handleSuspendPortalPerson": 1,
	// Which runner a drive's second place is bound to is named to an operator and that runner's owner only.
	"user_drives_second_place.go:boundRunnerName": 1,
	// Audit rows: host detail stays the super admin's on the feed reads and the partition export.
	"audit.go:auditRowsFor":                          1,
	"audit_partition_export.go:exportAuditPartition": 1,
	"audit_receipt.go:handleAuditReceipt":            1, // a receipt is projected like the partition export
	// A mount's host path is the super admin's: the spec read tier withholds it below
	// that tier, and a profile write or its approval sets one only as a super admin.
	"policies.go:specReadTierFor":                  1,
	"governance_unit_write.go:writeGovernanceUnit": 1,
	"governance_change_kinds.go:applyUnitChange":   1,
	"governance_change_pool.go:tierOf":             1,
	"governance_dry_run.go:applyUnitWriteQ":        1,
	// The measured reason can carry a substrate's own error text, so only an operator reads it.
	"runner_usage.go:remoteUsage": 1,
	// Operators host their own runner without the self_host_runner grant (capabilities.md).
	"runner_registration.go:handleRunnerTokenSelf": 1,
	// The predicate itself.
	"govern_admin.go:runUngoverned": 1,
	// An owner who is not an operator reads the requirement rows a workspace inherits from a source as a member does.
	"workspace_inherited_rows.go:withholdInheritedRows": 1,
	// Help sessions, authz only, as ungovernedCallerCensus classifies them: who may ask to help in a run (a super
	// admin signed in as a person; every door re-checks the grant, supportMayEnter), and which refusal a super
	// admin gets (support_not_allowed rather than the run_not_found shape). Neither admits a run policy.
	"support_entry.go:supportCaller":         1,
	"support_grant.go:refuseNotSupportParty": 1,
	// The Walls view, display only, it grants nothing: a gate's addr (an upstream proxy's host:port) and an inner
	// node's suffix are host detail, the super admin's as on the audit reads (auditRowsFor). Every caller who
	// reaches the route gets the same gates and inner nodes without them; neither call admits or refuses a run.
	"walls_run.go:handleRunWalls":          1,
	"walls_topology_org.go:wallsTopoGates": 1,
}

// TestIsOperatorCensus scans every production file in internal/api for calls to
// isOperator and compares them with isOperatorCensus. It fails on a function not
// in the list, on a count that differs, and on a listed entry nothing calls.
func TestIsOperatorCensus(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	found := map[string]int{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && callsIsOperator(call) {
					found[name+":"+fn.Name.Name]++
				}
				return true
			})
		}
	}

	var problems []string
	for key, n := range found {
		want, listed := isOperatorCensus[key]
		switch {
		case !listed:
			problems = append(problems, fmt.Sprintf("%s calls isOperator %d time(s) and is not in isOperatorCensus: a run seam asks runUngoverned; anything else is classified in the census with its reason", key, n))
		case want != n:
			problems = append(problems, fmt.Sprintf("%s calls isOperator %d time(s), census says %d", key, n, want))
		}
	}
	for key := range isOperatorCensus {
		if _, ok := found[key]; !ok {
			problems = append(problems, fmt.Sprintf("%s is in isOperatorCensus but calls isOperator nowhere: remove the entry", key))
		}
	}
	slices.Sort(problems)
	for _, p := range problems {
		t.Error(p)
	}
}

func callsIsOperator(call *ast.CallExpr) bool {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fun.Sel.Name == "isOperator"
	case *ast.Ident:
		return fun.Name == "isOperator"
	}
	return false
}
