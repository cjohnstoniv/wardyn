// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Reasons of POST /api/v1/approval-notify/channels/{id}/test. They sit here, beside no other surface, so
// reasons.go stays under the file-size gate.
const (
	reasonApprovalNotifyChannelNotFound = "approval_notify_channel_not_found" // 404: notifications are off or no channel has that id
	reasonApprovalNotifyTestRateLimited = "approval_notify_test_rate_limited" // 429: the channel was tested too recently
	reasonApprovalNotifyTestBusy        = "approval_notify_test_busy"         // 503: audit writes are backed up; nothing was sent
)

const (
	approvalNotifyChannelNotFoundMsg = "No approval notification channel has that id."
	approvalNotifyTestRateLimitedMsg = "This channel was tested a moment ago. Try again in a few minutes."
	approvalNotifyTestBusyMsg        = "Audit writes are backed up, so no test was sent. Try again in a moment."
)
