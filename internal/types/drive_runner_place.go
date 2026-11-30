// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// DriveRunnerPlace keeps a drive on an organisation runner (drive_runner_places): an administrator's pre-provisioned
// claim (k8s_pvc_static) in one runs namespace of one organisation Kubernetes runner. A run that attaches the drive
// goes to that runner, in that namespace, or is refused; the drive mounts nowhere else.
type DriveRunnerPlace struct {
	DriveID       uuid.UUID `json:"drive_id"`
	RunnerID      uuid.UUID `json:"runner_id"`
	RunsNamespace string    `json:"runs_namespace"`
	PlacedAt      time.Time `json:"placed_at"`
}

// ValidateDriveRunnerPlace checks what a place joins: an organisation drive on k8s_pvc_static with no second place,
// and a claimed, unrevoked organisation cluster runner.
func ValidateDriveRunnerPlace(d UserDrive, rn Runner) error {
	switch {
	case d.OwnerSubject != "":
		return errors.New("a person's own drive cannot be kept on an organisation runner")
	case d.Backend != DriveBackendK8sPVCStatic:
		return fmt.Errorf("only an administrator's pre-provisioned claim (k8s_pvc_static) can be kept on an organisation runner; drive %q is %s", d.Name, d.Backend)
	case d.AltBackend != "":
		return fmt.Errorf("drive %q has a second place on a person's own runner; remove it before keeping the drive on an organisation runner", d.Name)
	case rn.OwnerKind != RunnerOwnerOrg || rn.TrustClass != RunnerTrustOrgCluster:
		return fmt.Errorf("runner %s is not an organisation cluster runner; a drive is kept only on one", rn.ID)
	case rn.State != RunnerClaimed || rn.RevokedAt != nil:
		return fmt.Errorf("runner %s is not claimed, or is revoked; a drive is kept only on a claimed runner", rn.ID)
	}
	return nil
}

// DrivePlaceNamespaceValid reports whether ns can be a place's runs namespace: a Kubernetes namespace name, never empty.
func DrivePlaceNamespaceValid(ns string) bool { return ns != "" && ValidRunsNamespace(ns) }
