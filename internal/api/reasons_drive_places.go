// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons of a drive kept on an organisation runner (drive_runner_places.go).
const (
	reasonDrivePlaceInvalid     = "drive_place_invalid"     // PUT /drives/{id}/place: the body is not a runner id and a namespace name (400)
	reasonDrivePlaceRefused     = "drive_place_refused"     // the drive or the runner cannot hold the place, or a drive write would break one (422)
	reasonDrivePlaceUnavailable = "drive_place_unavailable" // the drive's place could not be read or written (500), or this deployment cannot keep one (501)
	reasonOrgRunnerDrivesOff    = "org_runner_drives_off"   // features.org_runner_drives is off: no place can be set (403)
)
