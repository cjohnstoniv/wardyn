// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func keptDrivePlan(backend types.DriveBackend, ns string, owner types.RunnerOwnerKind, verified bool) LocalPlan {
	p := LocalPlan{
		Spec:      runner.SandboxSpec{Drives: []types.DriveMount{{Backend: backend, Namespace: ns, ObjectName: "wardyn-drive-x"}}},
		OwnerKind: owner,
	}
	if verified {
		p.VerifiedLocalPaths = map[string]bool{"SandboxSpec.Drives[0]": true}
	}
	return p
}

// A static claim kept on an organisation runner is admitted only there, on a verified path.
func TestLocalEligibility_KeptStaticDriveOnOrgRunner(t *testing.T) {
	plan := keptDrivePlan(types.DriveBackendK8sPVCStatic, "team-a", types.RunnerOwnerOrg, true)
	if _, ref := LocalEligibility(plan); ref != nil && ref.Field == "SandboxSpec.Drives[0]" {
		t.Fatalf("a kept drive on its organisation runner was refused: %+v", ref)
	}
}

// Every other shape of a drive with a Namespace is refused as a capability.
func TestLocalEligibility_KeptDriveRefusedOffItsRunner(t *testing.T) {
	for name, plan := range map[string]LocalPlan{
		"person runner":   keptDrivePlan(types.DriveBackendK8sPVCStatic, "team-a", types.RunnerOwnerPerson, true),
		"no owner kind":   keptDrivePlan(types.DriveBackendK8sPVCStatic, "team-a", "", true),
		"unverified path": keptDrivePlan(types.DriveBackendK8sPVCStatic, "team-a", types.RunnerOwnerOrg, false),
		"managed backend": keptDrivePlan(types.DriveBackendK8sPVC, "team-a", types.RunnerOwnerOrg, true),
		"docker volume":   keptDrivePlan(types.DriveBackendDockerVolume, "team-a", types.RunnerOwnerOrg, true),
	} {
		_, ref := LocalEligibility(plan)
		if ref == nil || ref.Field != "SandboxSpec.Drives[0]" || ref.Reason != ReasonPlacementCapability {
			t.Fatalf("%s = %+v, want a placement_capability refusal on Drives[0]", name, ref)
		}
	}
}

// Without a Namespace a static claim takes the base path and is refused as organisation storage.
func TestLocalEligibility_UnkeptStaticDriveRefused(t *testing.T) {
	plan := keptDrivePlan(types.DriveBackendK8sPVCStatic, "", types.RunnerOwnerOrg, true)
	if _, ref := LocalEligibility(plan); ref == nil || ref.Field != "SandboxSpec.Drives[0]" || ref.Reason != ReasonPlacementCapability {
		t.Fatalf("an unkept static claim = %+v, want a placement_capability refusal", ref)
	}
}
