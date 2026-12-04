// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package groundtruth

import (
	"encoding/json"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A gVisor stream's rows are operator-level: no run, so the masking that is specific to a run's own secrets cannot
// apply to them, and the Sentry that wrote the strings in a point is not trusted. They therefore carry no free text
// from the sender, here at the source and again at ingest (the same functions): only the event kind, numeric ids, a
// validated container id as claimed_container, and a destination that is a parsed IP and port. The one exception is
// a run's coverage row, which the receiver writes from its own state: it keeps its run only when it has exactly the
// shape the receiver writes (an allow-list, GvisorCoverageKeepsRun).

// claimedContainerID is the one shape a claimed container id may take: a full Docker container id.
var claimedContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// gvisorCoverage is what the receiver writes for one coverage action: the coverage word and the outcome.
type gvisorCoverage struct{ word, outcome string }

// gvisorCoverageActions maps each coverage action to what the receiver writes for it (GvisorCoverageEventUnattributed).
var gvisorCoverageActions = map[string]gvisorCoverage{
	ActionGvisorMonitorConnect:    {GvisorCoverageLive, "success"},
	ActionGvisorMonitorDrop:       {GvisorCoveragePartial, "failure"},
	ActionGvisorMonitorDisconnect: {GvisorCoverageLost, "failure"},
}

// gvisorCoverageKeys are the only keys a coverage row's data may hold to keep its run.
var gvisorCoverageKeys = []string{"stream", "subtype", "container_id", "binding", "correlation", "coverage", "dropped_total", "unattributed_total"}

// gvisorReasons are the reasons a reduced row may keep: the ingest's own downgrade reasons.
var gvisorReasons = []string{"run_id_not_found", "namespace_not_runs", "run_ended", "gvisor_unattributed"}

// IsGvisorStream reports whether ev belongs to the gVisor stream. Any action under the reserved prefix
// (kernel.gvisor_monitor.) does, whatever its data says, or whether it has any: no other sender writes one, so a
// missing or inconsistent stream marker cannot take such a row out of the stream's checks, and an action under the
// prefix that is not one of the three coverage actions is refused (UnknownGvisorAction). Otherwise it is the row's
// data that names the stream. The key `stream` is read exactly (a decode
// that folds case would read {"stream":"gvisor","Stream":"ebpf"} as ebpf while every raw byte is stored), and a
// row carrying any other spelling of that key is taken for the stream: nothing but the stream's own sender writes one.
func IsGvisorStream(ev *types.AuditEvent) bool {
	if strings.HasPrefix(ev.Action, GvisorMonitorActionPrefix) {
		return true
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(ev.Data, &m) != nil {
		return false
	}
	for k, v := range m {
		switch {
		case k == "stream":
			var s string
			if json.Unmarshal(v, &s) == nil && s == StreamGvisor {
				return true
			}
		case strings.EqualFold(k, "stream"):
			return true
		}
	}
	return false
}

// UnknownGvisorAction reports whether ev is a gVisor stream row whose action is none of the six the stream writes
// (exec, connect, file write and the three coverage rows). The ingest refuses it: an action is text too.
func UnknownGvisorAction(ev *types.AuditEvent) bool {
	if !IsGvisorStream(ev) {
		return false
	}
	switch ev.Action {
	case ActionProcessExec, ActionNetworkConnect, ActionFileWrite:
		return false
	}
	_, coverage := gvisorCoverageActions[ev.Action]
	return !coverage
}

// GvisorCoverageKeepsRun is the allow-list under which a gVisor stream row keeps a run: a coverage row, naming a run,
// with the receiver's exact shape. Its action is one of the three coverage actions, and its coverage word and outcome
// are the ones the receiver writes for it (live succeeds; partial and lost fail); its target is the run's id; its data holds only the keys the receiver writes, with subtype coverage, binding claimed or
// docker, correlation mapped, a full container id, and counts that are numbers. Anything else is reduced.
func GvisorCoverageKeepsRun(ev *types.AuditEvent) bool {
	cov, ok := gvisorCoverageActions[ev.Action]
	if !ok || ev.RunID == nil || ev.Target != ev.RunID.String() || ev.Outcome != cov.outcome {
		return false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(ev.Data, &m) != nil {
		return false
	}
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(m[k], &s)
		return s
	}
	for k := range m {
		if !slices.Contains(gvisorCoverageKeys, k) {
			return false
		}
	}
	for _, k := range []string{"dropped_total", "unattributed_total"} {
		if raw, present := m[k]; present {
			if _, err := strconv.ParseUint(string(raw), 10, 64); err != nil {
				return false
			}
		}
	}
	b := str("binding")
	return str("stream") == StreamGvisor && str("subtype") == "coverage" && str("correlation") == string(CorrelationMapped) &&
		str("coverage") == cov.word && (b == GvisorBindingClaimed || b == GvisorBindingDocker) && claimedContainerID.MatchString(str("container_id"))
}

// ReduceGvisorRow reduces a gVisor stream row to an operator-level row unless it keeps its run under
// GvisorCoverageKeepsRun, and says whether it did. A reduced row has no run, and its target is the destination of a
// connect (a parsed IP and port) and empty otherwise. Its data keeps the stream, the kind the action fixes, the pid,
// the loader flag of an exec, claimed_container when it is a full container id, a coverage row's binding when it is
// claimed or docker, correlation unmapped, and a reason from the ingest's own list. Argv, arguments, paths, binary
// names and every other field the sender set are dropped, whatever they hold. reason, when set, says why the row lost
// a run the sender named.
func ReduceGvisorRow(ev *types.AuditEvent, reason string) (reduced bool) {
	if GvisorCoverageKeepsRun(ev) {
		return false
	}
	var in EventData
	_ = json.Unmarshal(ev.Data, &in)
	if reason == "" && slices.Contains(gvisorReasons, in.Reason) {
		reason = in.Reason
	}
	out := EventData{Stream: StreamGvisor, Correlation: CorrelationUnmapped, Pid: in.Pid, Reason: reason}
	switch ev.Action {
	case ActionProcessExec:
		out.Subtype, out.Loader = SubtypeProcessExec, in.Loader
	case ActionNetworkConnect:
		out.Subtype, out.Dst = SubtypeNetworkConnect, validDestination(in.Dst)
	case ActionFileWrite:
		out.Subtype = SubtypeFileWrite
	default:
		out.Subtype = "coverage"
		if in.Binding == GvisorBindingClaimed || in.Binding == GvisorBindingDocker {
			out.Binding = in.Binding
		}
	}
	for _, id := range []string{in.ClaimedContainer, in.ContainerID} {
		if claimedContainerID.MatchString(id) {
			out.ClaimedContainer = id
			break
		}
	}
	ev.RunID, ev.Target, ev.Data = nil, out.Dst, out.marshal()
	if ev.Outcome != "success" {
		ev.Outcome = "failure"
	}
	return true
}

// validDestination returns dst as the source writes it, "ip:port" with an IPv4-mapped address unmapped, or "" when it
// is not exactly that: a literal IP address with no zone and a port that is a canonical number from 0 to 65535 (no
// sign, no leading zero).
func validDestination(dst string) string {
	host, port, err := net.SplitHostPort(dst)
	if err != nil {
		return ""
	}
	ip, err := netip.ParseAddr(host)
	n, perr := strconv.ParseUint(port, 10, 16)
	if err != nil || perr != nil || ip.Zone() != "" || strconv.FormatUint(n, 10) != port {
		return ""
	}
	return net.JoinHostPort(ip.Unmap().String(), port)
}
