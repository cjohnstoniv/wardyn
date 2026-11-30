// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons of a drive kept on an organisation runner (drive_runner_places.go).
const (
	reasonDrivePlaceInvalid     = "drive_place_invalid"     // PUT /drives/{id}/place: the body is not a runner id and a namespace name (400)
	reasonDrivePlaceRefused     = "drive_place_refused"     // the drive or the runner cannot hold the place, or a drive write would break one (422)
	reasonDrivePlaceUnavailable = "drive_place_unavailable" // the drive's place could not be read or written (500), or this deployment cannot keep one (501)
	reasonOrgRunnerDrivesOff    = "org_runner_drives_off"   // features.org_runner_drives is off: no place can be set (403)

	reasonDrivePlaceStatementRequired = "drive_place_statement_required" // a place write without old_servers_stopped (422)
	reasonDrivePlaceSampleWarming     = "drive_place_sample_warming"     // this replica has no full sample of the database's sessions yet (409)
	reasonDrivePlaceOldServer         = "drive_place_old_server"         // a wardynd below the first release that enforces places is connected (409)
	reasonDrivePlaceUnknownSessions   = "drive_place_unknown_sessions"   // a session of wardynd's login names no release; confirm its digest (409)
	reasonDrivePlaceSessionsChanged   = "drive_place_sessions_changed"   // the confirmed digest no longer matches the sessions (409)
)
