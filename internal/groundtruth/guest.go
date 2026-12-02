// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package groundtruth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// guestProbeMessage is the HMAC message that binds the start probe to a run's guest-sensor token.
const guestProbeMessage = "wardyn-guest-sensor-probe"

// GuestProbe is the start probe's value: a prefix and the first 32 hex characters of an HMAC keyed by the
// run's guest-sensor token. The guest agent, the ingest and the run's proxy each compute it; wardynd never
// does. A process that cannot read the token cannot compute it.
func GuestProbe(token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(guestProbeMessage))
	return "wardyn-sensor-probe-" + hex.EncodeToString(mac.Sum(nil))[:32]
}

// IsGuestProbe reports whether an event is the start probe: a kernel.process.exec whose raw Arguments hold
// probe. The probe in any other field, or under any other action, does not count; ingest and proxy share
// this one rule so they cannot disagree about what Wardyn accepted.
func IsGuestProbe(action string, data json.RawMessage, probe string) bool {
	if action != ActionProcessExec || probe == "" {
		return false
	}
	var ed EventData
	return json.Unmarshal(data, &ed) == nil && strings.Contains(ed.Arguments, probe)
}

// guestActions maps the four host kernel actions an in-guest sensor may send to the names its rows get.
var guestActions = map[string]string{
	ActionProcessExec:     ActionGuestProcessExec,
	ActionNetworkConnect:  ActionGuestNetworkConnect,
	ActionFileWrite:       ActionGuestFileWrite,
	ActionSensorHeartbeat: ActionGuestSensorPing,
}

// GuestActionFor maps exactly the four host actions an in-guest sensor posts to their kernel.guest_* names.
// It reports false for anything else, a guest name itself and kernel.sensor.bypass included.
func GuestActionFor(action string) (string, bool) {
	g, ok := guestActions[action]
	return g, ok
}

// guestFallbackData is the data of a row whose guest-sent data did not decode.
const guestFallbackData = `{"stream":"ebpf-guest","correlation":"mapped"}`

// GuestData builds a guest row's data from an allowlist of what the guest sent, so a field the sensor or an
// agent adds reaches nothing. Arguments survives so MaskData masks it before splitting. Placement fields
// (cgroup_id, container_id, node, pod) are dropped: node would otherwise feed the host sensor's window.
func GuestData(raw json.RawMessage) json.RawMessage {
	var in EventData
	if json.Unmarshal(raw, &in) != nil {
		return json.RawMessage(guestFallbackData)
	}
	out := EventData{
		Stream:       StreamGuest,
		Subtype:      in.Subtype,
		Argv:         in.Argv,
		Arguments:    in.Arguments,
		Dst:          in.Dst,
		Path:         in.Path,
		Loader:       in.Loader,
		Pid:          in.Pid,
		ExecID:       in.ExecID,
		ParentExecID: in.ParentExecID,
		Correlation:  CorrelationMapped,
	}
	b, err := json.Marshal(out)
	if err != nil {
		return json.RawMessage(guestFallbackData)
	}
	return b
}

// guestPingData is a guest ping's data: counters and fixed labels, never a string the guest chose.
type guestPingData struct {
	Stream          string            `json:"stream"`
	Correlation     Correlation       `json:"correlation"`
	DroppedTotal    uint64            `json:"dropped_total"`
	ObservedTotal   uint64            `json:"observed_total"`
	DroppedUnmapped uint64            `json:"dropped_unmapped,omitempty"`
	ObservedByKind  map[string]uint64 `json:"observed_by_kind,omitempty"`
}

// GuestPingData builds a ping row's data from numbers and fixed labels only: the three counters, and the
// observed-by-kind counts of the three event kinds under their guest names.
func GuestPingData(raw json.RawMessage) json.RawMessage {
	var in heartbeatData
	_ = json.Unmarshal(raw, &in) // undecodable data keeps zero counters
	out := guestPingData{
		Stream:          StreamGuest,
		Correlation:     CorrelationMapped,
		DroppedTotal:    in.DroppedTotal,
		ObservedTotal:   in.ObservedTotal,
		DroppedUnmapped: in.DroppedUnmapped,
	}
	for _, host := range []string{ActionProcessExec, ActionNetworkConnect, ActionFileWrite} {
		if n, ok := in.ObservedByKind[host]; ok {
			if out.ObservedByKind == nil {
				out.ObservedByKind = map[string]uint64{}
			}
			out.ObservedByKind[guestActions[host]] = n
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return json.RawMessage(guestFallbackData)
	}
	return b
}
