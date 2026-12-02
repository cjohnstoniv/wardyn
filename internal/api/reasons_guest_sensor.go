// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons of the in-guest kernel sensor's doors (guest_sensor.go).
const (
	reasonGuestSensorBatchInvalid         = "guest_sensor_batch_invalid"         // the body is not the proxy's four-field batch or silence notice (400)
	reasonGuestSensorBatchTooLarge        = "guest_sensor_batch_too_large"       // more events than one batch may hold (413)
	reasonGuestSensorActionRefused        = "guest_sensor_action_refused"        // an event's action is not one of the four the sensor may send (400)
	reasonGuestSensorWriteFailed          = "guest_sensor_write_failed"          // a row could not be written: the sender retries (502)
	reasonGuestSensorNotEnabled           = "guest_sensor_not_enabled"           // the run was not assigned a sensor, or the caller is not its proxy (403)
	reasonGuestSensorAssignmentUnreadable = "guest_sensor_assignment_unreadable" // the run's assignment could not be read (503)
)
