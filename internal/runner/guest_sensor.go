// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

// The in-guest sensor's start answer has a fixed vocabulary of state and reason pairs, and each pair has one owner.
// A guest agent may answer only the guest-owned pairs. The runner answers the rest from its own gates, so a
// guest, or a runner reply carrying a guest's text, can never put a runner-attributed or unknown string on a row.
const (
	// GuestSensorReasonInvalidGuest is the runner's answer when a guest agent's pair is outside the guest-owned set.
	GuestSensorReasonInvalidGuest = "invalid_guest_response"
	// GuestSensorReasonInvalidRunner is wardynd's answer when a runner's reply carries a pair outside the set.
	GuestSensorReasonInvalidRunner = "invalid_runner_response"
	// GuestSensorReasonAgentTooOld, RunnerUnsupported and ProxyImageUnsupported are the runner's own reasons.
	GuestSensorReasonAgentTooOld           = "guest_agent_too_old"
	GuestSensorReasonRunnerUnsupported     = "runner_unsupported"
	GuestSensorReasonProxyImageUnsupported = "proxy_image_unsupported"
)

var guestOwnedSensorPairs = map[[2]string]bool{
	{GuestSensorReady, ""}:                    true,
	{GuestSensorAbsent, "no_sensor_in_image"}: true,
	{GuestSensorFailed, "no_proxy_url"}:       true,
	{GuestSensorFailed, "bad_proxy_url"}:      true,
	{GuestSensorFailed, "sensor_dir_unsafe"}:  true,
	{GuestSensorFailed, "start_failed"}:       true,
	{GuestSensorFailed, "probe_not_seen"}:     true,
	{GuestSensorFailed, "not_delivered"}:      true,
}

var runnerOwnedSensorPairs = map[[2]string]bool{
	{GuestSensorUnsupported, GuestSensorReasonRunnerUnsupported}:     true,
	{GuestSensorUnsupported, GuestSensorReasonProxyImageUnsupported}: true,
	{GuestSensorAbsent, GuestSensorReasonAgentTooOld}:                true,
	{GuestSensorFailed, GuestSensorReasonInvalidGuest}:               true,
	{GuestSensorFailed, GuestSensorReasonInvalidRunner}:              true,
}

// GuestOwnedSensorPair reports whether a guest agent may answer this state and reason.
func GuestOwnedSensorPair(state, reason string) bool {
	return guestOwnedSensorPairs[[2]string{state, reason}]
}

// RunnerReportedSensorPair reports whether this pair is one only the runner, or wardynd, may state.
func RunnerReportedSensorPair(state, reason string) bool {
	return runnerOwnedSensorPairs[[2]string{state, reason}]
}

// KnownSensorPair reports whether this pair is in the fixed vocabulary, whoever owns it.
func KnownSensorPair(state, reason string) bool {
	return GuestOwnedSensorPair(state, reason) || RunnerReportedSensorPair(state, reason)
}

// VetGuestSensorReply is the state and reason wardynd records for a sandbox the runner reported, whichever driver
// answered. requested says whether a sensor token went with the create. A reply for a run that asked for no sensor
// is dropped. A reply that names no state when one was asked for, or a pair outside the fixed vocabulary, is the fixed
// invalid_runner_response: whatever else the reply carries is never recorded.
func VetGuestSensorReply(requested bool, state, reason string) (string, string) {
	switch {
	case !requested:
		return "", ""
	case !KnownSensorPair(state, reason):
		return GuestSensorFailed, GuestSensorReasonInvalidRunner
	}
	return state, reason
}
