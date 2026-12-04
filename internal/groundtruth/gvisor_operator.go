// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package groundtruth

import (
	"encoding/json"
	"net"
	"net/netip"
	"regexp"
	"strconv"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A gVisor stream's rows are operator-level: no run, so the masking that is specific to a run's own secrets cannot
// apply to them, and the Sentry that wrote the strings in a point is not trusted. They therefore carry no free text
// from the sender, here at the source and again at ingest (the same function): only the event kind, numeric ids, a
// validated container id as claimed_container, and a destination that is a parsed IP and port.

// claimedContainerID is the one shape a claimed container id may take: a full Docker container id.
var claimedContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// IsGvisorOperatorRow reports whether ev is a row of the gVisor stream that must be operator-level: a point row
// (exec, connect, file write) whether or not it names a run, and any other row of the stream with no run. A coverage
// row of a run is not one.
func IsGvisorOperatorRow(ev *types.AuditEvent) bool {
	var s struct {
		Stream string `json:"stream"`
	}
	if json.Unmarshal(ev.Data, &s) != nil || s.Stream != StreamGvisor {
		return false
	}
	switch ev.Action {
	case ActionProcessExec, ActionNetworkConnect, ActionFileWrite:
		return true
	}
	return ev.RunID == nil
}

// ReduceGvisorRow rewrites ev as an operator-level row holding only bounded, validated fields: the run is cleared,
// the target is the destination of a connect (a parsed IP and port) and empty otherwise, and the data keeps the
// stream, the kind, the pid, the loader flag of an exec, claimed_container when it is a full container id, and
// correlation unmapped. Argv, arguments, paths, binary names, the actor's strings and every other field the sender
// set are dropped, whatever they hold. reason, when set, says why the row lost a run the sender named.
func ReduceGvisorRow(ev *types.AuditEvent, reason string) {
	var in EventData
	_ = json.Unmarshal(ev.Data, &in)
	out := EventData{Stream: StreamGvisor, Correlation: CorrelationUnmapped, Pid: in.Pid, Reason: reason}
	switch ev.Action {
	case ActionProcessExec:
		out.Subtype, out.Loader = SubtypeProcessExec, in.Loader
	case ActionNetworkConnect:
		out.Subtype, out.Dst = SubtypeNetworkConnect, validDestination(in.Dst)
	case ActionFileWrite:
		out.Subtype = SubtypeFileWrite
	default:
		if in.Subtype == "coverage" {
			out.Subtype = in.Subtype
		}
	}
	if claimedContainerID.MatchString(in.ClaimedContainer) {
		out.ClaimedContainer = in.ClaimedContainer
	}
	ev.RunID, ev.Target, ev.Data = nil, out.Dst, out.marshal()
	if ev.Outcome != "success" {
		ev.Outcome = "failure"
	}
}

// validDestination returns dst in canonical "ip:port" form, or "" when it is not an IP address and a port number.
func validDestination(dst string) string {
	host, port, err := net.SplitHostPort(dst)
	if err != nil {
		return ""
	}
	ip, err := netip.ParseAddr(host)
	n, perr := strconv.ParseUint(port, 10, 16)
	if err != nil || perr != nil || ip.Zone() != "" {
		return ""
	}
	return net.JoinHostPort(ip.String(), strconv.FormatUint(n, 10))
}
