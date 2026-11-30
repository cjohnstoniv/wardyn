// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func drGoodDrive() UserDrive {
	return UserDrive{ID: uuid.New(), Name: "shared", Backend: DriveBackendK8sPVCStatic}
}

func drGoodRunner() Runner {
	return Runner{ID: uuid.New(), State: RunnerClaimed, OwnerKind: RunnerOwnerOrg, TrustClass: RunnerTrustOrgCluster}
}

// One row per value of the drive and runner predicates: only the one pair passes, and every other value is refused.
func TestValidateDriveRunnerPlace(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name    string
		drive   func(*UserDrive)
		runner  func(*Runner)
		refused string
	}{
		{name: "the valid pair"},
		{name: "owner empty passes", drive: func(d *UserDrive) { d.OwnerSubject = "" }},
		{name: "owner set", drive: func(d *UserDrive) { d.OwnerSubject = "alice" }, refused: "person's own drive"},
		{name: "docker_volume", drive: func(d *UserDrive) { d.Backend = DriveBackendDockerVolume }, refused: "k8s_pvc_static"},
		{name: "host_path", drive: func(d *UserDrive) { d.Backend = DriveBackendHostPath }, refused: "k8s_pvc_static"},
		{name: "k8s_pvc", drive: func(d *UserDrive) { d.Backend = DriveBackendK8sPVC }, refused: "k8s_pvc_static"},
		{name: "mac_disk", drive: func(d *UserDrive) { d.Backend = DriveBackendMacDisk }, refused: "k8s_pvc_static"},
		{name: "a second place", drive: func(d *UserDrive) { d.AltBackend = DriveBackendHostPath }, refused: "second place"},
		{name: "owner kind person", runner: func(r *Runner) { r.OwnerKind = RunnerOwnerPerson }, refused: "not an organisation cluster runner"},
		{name: "owner kind empty", runner: func(r *Runner) { r.OwnerKind = "" }, refused: "not an organisation cluster runner"},
		{name: "trust personal", runner: func(r *Runner) { r.TrustClass = RunnerTrustPersonal }, refused: "not an organisation cluster runner"},
		{name: "trust managed device", runner: func(r *Runner) { r.TrustClass = RunnerTrustManagedDevice }, refused: "not an organisation cluster runner"},
		{name: "trust empty", runner: func(r *Runner) { r.TrustClass = "" }, refused: "not an organisation cluster runner"},
		{name: "unclaimed", runner: func(r *Runner) { r.State = RunnerUnclaimed }, refused: "not claimed"},
		{name: "revoked state", runner: func(r *Runner) { r.State = RunnerRevoked }, refused: "not claimed"},
		{name: "state empty", runner: func(r *Runner) { r.State = "" }, refused: "not claimed"},
		{name: "claimed with a revoke time", runner: func(r *Runner) { r.RevokedAt = &now }, refused: "not claimed"},
	}
	for _, c := range cases {
		d, r := drGoodDrive(), drGoodRunner()
		if c.drive != nil {
			c.drive(&d)
		}
		if c.runner != nil {
			c.runner(&r)
		}
		err := ValidateDriveRunnerPlace(d, r)
		switch {
		case c.refused == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.refused != "" && err == nil:
			t.Errorf("%s: passed, want a refusal naming %q", c.name, c.refused)
		case c.refused != "" && !strings.Contains(err.Error(), c.refused):
			t.Errorf("%s: %q does not name %q", c.name, err, c.refused)
		}
	}
}

func TestDrivePlaceNamespaceValid(t *testing.T) {
	for ns, want := range map[string]bool{
		"":                      false,
		"Team":                  false,
		strings.Repeat("a", 64): false,
		"-a":                    false,
		"team-a":                true,
		strings.Repeat("a", 63): true,
	} {
		if got := DrivePlaceNamespaceValid(ns); got != want {
			t.Errorf("DrivePlaceNamespaceValid(%q) = %v, want %v", ns, got, want)
		}
	}
}
