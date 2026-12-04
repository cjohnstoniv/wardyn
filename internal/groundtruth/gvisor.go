// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package groundtruth

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	pb "gvisor.dev/gvisor/pkg/sentry/seccheck/points/points_go_proto"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gVisor runtime monitoring: runsc's remote sink (pkg/sentry/seccheck/sinks/remote at the pinned runsc) streams
// trace points over a SOCK_SEQPACKET connection, one per sandbox. Each message is an 8-byte header and a protobuf
// payload whose type the header names. The receiver (cmd/wardyn-tetragon-ingest) decodes them here into the existing
// kernel.* rows, and writes its coverage rows from the connection itself and runsc's own dropped count.

// StreamGvisor is data.stream on every row gVisor runtime monitoring writes. It is never Stream ("ebpf"): gVisor's
// threat model does not trust the Sentry that produces these points, so a consumer keyed on the stream cannot
// mistake them for the host sensor's.
const StreamGvisor = "gvisor"

const (
	// GvisorMonitorActionPrefix reserves every action under it for the gVisor stream (IsGvisorStream).
	GvisorMonitorActionPrefix = "kernel.gvisor_monitor."
	// ActionGvisorMonitorConnect is coverage live: the run's sink connection is open and bound to its container.
	ActionGvisorMonitorConnect = "kernel.gvisor_monitor.connect"
	// ActionGvisorMonitorDrop is coverage partial: runsc's dropped count for the run's sink rose.
	ActionGvisorMonitorDrop = "kernel.gvisor_monitor.drop"
	// ActionGvisorMonitorDisconnect is coverage lost: the connection closed while the container was still running.
	ActionGvisorMonitorDisconnect = "kernel.gvisor_monitor.disconnect"
)

// Coverage is data.coverage on the three coverage rows.
const (
	GvisorCoverageLive    = "live"
	GvisorCoveragePartial = "partial"
	GvisorCoverageLost    = "lost"
)

// GvisorHandshakeVersion is the remote sink's wire version this receiver speaks (wire.CurrentVersion).
const GvisorHandshakeVersion = 1

// gvisorHeaderSize is the sink header's size at the pinned runsc (wire.HeaderStructSize): HeaderSize uint16,
// MessageType uint16, DroppedCount uint32, in the host's byte order (little-endian on amd64 and arm64). A later
// header may be longer; HeaderSize says where the payload starts.
const gvisorHeaderSize = 8

// Hard limits on what a point may carry into a row: the Sentry is untrusted, so nothing it sends is unbounded.
const (
	gvisorMaxArgs   = 256
	gvisorMaxString = 4096
)

// Linux open(2) flag bits (amd64 and arm64 share them).
const (
	linuxOAccMode = 0x3
	linuxOTrunc   = 0x200
)

// Socket families in a connect(2) sockaddr.
const (
	linuxAFInet  = 2
	linuxAFInet6 = 10
)

// GvisorHeader is the part of a sink message header the receiver reads.
type GvisorHeader struct {
	MessageType uint16
	// Dropped is runsc's count of points this sink failed to write, the same counter `runsc trace list` prints.
	// It wraps after max(uint32).
	Dropped uint32
}

// ParseGvisorMessage splits one sink message into its header and payload. It refuses a message shorter than the
// header, or one whose HeaderSize is below the known header or past the message's end.
func ParseGvisorMessage(msg []byte) (GvisorHeader, []byte, error) {
	if len(msg) < gvisorHeaderSize {
		return GvisorHeader{}, nil, fmt.Errorf("gvisor: message of %d bytes is shorter than its header", len(msg))
	}
	size := int(binary.LittleEndian.Uint16(msg[0:2]))
	if size < gvisorHeaderSize || size > len(msg) {
		return GvisorHeader{}, nil, fmt.Errorf("gvisor: header size %d outside [%d, %d]", size, gvisorHeaderSize, len(msg))
	}
	return GvisorHeader{
		MessageType: binary.LittleEndian.Uint16(msg[2:4]),
		Dropped:     binary.LittleEndian.Uint32(msg[4:8]),
	}, msg[size:], nil
}

// GvisorHandshake checks runsc's handshake and returns the reply the receiver sends: the sink refuses a reply below
// its own minimum version, and this receiver refuses a sink below the version it speaks.
func GvisorHandshake(in []byte) ([]byte, error) {
	var hs pb.Handshake
	if err := proto.Unmarshal(in, &hs); err != nil {
		return nil, fmt.Errorf("gvisor: handshake: %w", err)
	}
	if hs.GetVersion() < GvisorHandshakeVersion {
		return nil, fmt.Errorf("gvisor: sink version %d is below %d", hs.GetVersion(), GvisorHandshakeVersion)
	}
	return proto.Marshal(&pb.Handshake{Version: GvisorHandshakeVersion})
}

// errGvisorUnknown is a point type this receiver does not read; upstream's compatibility rule is to ignore it.
var errGvisorUnknown = errors.New("gvisor: point type not read")

// IsGvisorUnknown reports whether err is DecodeGvisorPoint's answer for a point type it does not read.
func IsGvisorUnknown(err error) bool { return errors.Is(err, errGvisorUnknown) }

// GvisorPoint is one decoded trace point: the container its context names, and the kernel.* row it maps to, if any.
type GvisorPoint struct {
	// ContainerID is the point's context_data.container_id, "" when the session did not ask for that field.
	ContainerID string
	action      string
	target      string
	outcome     string
	data        EventData
}

// Maps reports whether the point becomes a row; container/start, for one, only names its container.
func (p GvisorPoint) Maps() bool { return p.action != "" }

// Event is the point's kernel.* row. It is operator-level: no run, correlation unmapped, and the container id the
// sink named is in claimed_container, never container_id. It holds the point's kind, pid and, for a connect, its
// destination, and none of the point's strings (ReduceGvisorRow). Nothing independent binds a sink stream to a sandbox, so
// a point is never written as a row of a run, whatever Docker says about the id it names.
func (p GvisorPoint) Event() types.AuditEvent {
	d := p.data
	d.Stream, d.Correlation = StreamGvisor, CorrelationUnmapped
	d.ContainerID, d.ClaimedContainer = "", capString(p.ContainerID)
	ev := auditFor(nil, p.action, p.target, p.outcome, d)
	ReduceGvisorRow(&ev, "") // no sender text reaches a row with no run to mask it for
	return ev
}

// DecodeGvisorPoint decodes a payload of the given message type. It reads container/start (to bind a connection),
// sentry/execve (kernel.process.exec), connect(2) entry (kernel.network.connect) and a successful open(2) for
// writing a sensitive path (kernel.file.write); any other type answers IsGvisorUnknown.
func DecodeGvisorPoint(msgType uint16, payload []byte) (GvisorPoint, error) {
	var (
		msg  proto.Message
		read func() GvisorPoint
	)
	switch pb.MessageType(msgType) {
	case pb.MessageType_MESSAGE_CONTAINER_START:
		m := &pb.Start{}
		msg, read = m, func() GvisorPoint { return GvisorPoint{} }
	case pb.MessageType_MESSAGE_SENTRY_EXEC:
		m := &pb.ExecveInfo{}
		msg, read = m, func() GvisorPoint { return execPoint(m) }
	case pb.MessageType_MESSAGE_SYSCALL_CONNECT:
		m := &pb.Connect{}
		msg, read = m, func() GvisorPoint { return connectPoint(m) }
	case pb.MessageType_MESSAGE_SYSCALL_OPEN:
		m := &pb.Open{}
		msg, read = m, func() GvisorPoint { return openPoint(m) }
	default:
		return GvisorPoint{}, errGvisorUnknown
	}
	if err := proto.Unmarshal(payload, msg); err != nil {
		return GvisorPoint{}, fmt.Errorf("gvisor: point type %d: %w", msgType, err)
	}
	p := read()
	p.ContainerID = gvisorContext(msg).GetContainerId()
	if p.Maps() {
		p.data.ContainerID = capString(p.ContainerID)
		p.data.Pid = uint32(max(gvisorContext(msg).GetThreadGroupId(), 0))
	}
	return p, nil
}

// gvisorContext is a decoded point's context_data, nil when absent.
func gvisorContext(msg proto.Message) *pb.ContextData {
	if c, ok := msg.(interface{ GetContextData() *pb.ContextData }); ok {
		return c.GetContextData()
	}
	return nil
}

func execPoint(m *pb.ExecveInfo) GvisorPoint {
	bin := capString(m.GetBinaryPath())
	var argv []string
	if bin != "" {
		argv = []string{bin}
	}
	args := m.GetArgv()
	if len(args) > 0 {
		args = args[1:] // argv[0] is the program's own name; the binary path stands for it, as on the host stream
	}
	return GvisorPoint{action: ActionProcessExec, target: bin, outcome: "success", data: EventData{
		Subtype:   SubtypeProcessExec,
		Argv:      argv,
		Arguments: capString(strings.Join(capArgs(args), " ")),
		Loader:    IsDynamicLinker(bin),
	}}
}

// connectPoint maps a connect(2) entry to an inet destination; an exit, or any other family, is no row.
func connectPoint(m *pb.Connect) GvisorPoint {
	if m.GetExit() != nil {
		return GvisorPoint{}
	}
	ip, port, ok := sockaddrInet(m.GetAddress())
	if !ok {
		return GvisorPoint{}
	}
	dst := net.JoinHostPort(ip.String(), strconv.Itoa(int(port)))
	outcome := "success"
	if isMetadataIP(ip.String()) {
		outcome = "failure" // the cloud metadata address, flagged as on the host stream
	}
	return GvisorPoint{action: ActionNetworkConnect, target: dst, outcome: outcome, data: EventData{Subtype: SubtypeNetworkConnect, Dst: dst}}
}

// openPoint maps an open(2) that succeeded for writing, of a sensitive path, as the host stream maps a permitted
// write; a pathname alone, a read-only open or a failed one is no row.
func openPoint(m *pb.Open) GvisorPoint {
	exit := m.GetExit()
	if exit == nil || exit.GetResult() < 0 {
		return GvisorPoint{}
	}
	if m.GetFlags()&linuxOAccMode == 0 && m.GetFlags()&linuxOTrunc == 0 {
		return GvisorPoint{}
	}
	p := m.GetPathname()
	if !path.IsAbs(p) && m.GetFdPath() != "" {
		p = path.Join(m.GetFdPath(), p) // relative to the directory fd, when the session asked for fd_path
	}
	p = capString(p)
	if !IsSensitivePath(p) {
		return GvisorPoint{}
	}
	return GvisorPoint{action: ActionFileWrite, target: p, outcome: "success", data: EventData{Subtype: SubtypeFileWrite, Path: p}}
}

// sockaddrInet reads an AF_INET or AF_INET6 sockaddr as the application passed it: family in host byte order,
// port in network byte order.
func sockaddrInet(sa []byte) (netip.Addr, uint16, bool) {
	if len(sa) < 4 {
		return netip.Addr{}, 0, false
	}
	port := binary.BigEndian.Uint16(sa[2:4])
	switch binary.LittleEndian.Uint16(sa[0:2]) {
	case linuxAFInet:
		if len(sa) >= 8 {
			return netip.AddrFrom4([4]byte(sa[4:8])), port, true
		}
	case linuxAFInet6:
		if len(sa) >= 24 {
			return netip.AddrFrom16([16]byte(sa[8:24])).Unmap(), port, true
		}
	}
	return netip.Addr{}, 0, false
}

// Coverage bindings (data.binding): how a coverage row's run was found.
const (
	// GvisorBindingClaimed: a sink stream named the container and Docker maps it to the run. A claim, not proof.
	GvisorBindingClaimed = "claimed"
	// GvisorBindingDocker: Docker alone, with no stream (a container whose sink never reached the receiver).
	GvisorBindingDocker = "docker"
)

// GvisorCoverageEvent is a coverage row for the run whose container the connection claims. dropped is runsc's
// dropped count, carried on the partial row.
func GvisorCoverageEvent(runID uuid.UUID, containerID, coverage string, dropped uint64) types.AuditEvent {
	return GvisorCoverageEventUnattributed(runID, containerID, coverage, dropped, 0, GvisorBindingClaimed)
}

// GvisorCoverageEventUnattributed is GvisorCoverageEvent plus the count of points the receiver could not attribute
// to the run's container (oversize, undecodable, naming another container, refused, or held past the bound): events
// that were sent and are not in the log, so coverage is incomplete by at least that many.
func GvisorCoverageEventUnattributed(runID uuid.UUID, containerID, coverage string, dropped, unattributed uint64, binding string) types.AuditEvent {
	action, outcome := ActionGvisorMonitorConnect, "success"
	switch coverage {
	case GvisorCoveragePartial:
		action, outcome = ActionGvisorMonitorDrop, "failure"
	case GvisorCoverageLost:
		action, outcome = ActionGvisorMonitorDisconnect, "failure"
	}
	rid := runID
	data := gvisorCoverageData{
		EventData: EventData{Stream: StreamGvisor, Subtype: "coverage", ContainerID: capString(containerID), Binding: binding, Correlation: CorrelationMapped},
		Coverage:  coverage,
		Dropped:   dropped, Unattributed: unattributed,
	}
	raw, err := json.Marshal(data)
	if err != nil {
		raw = data.EventData.marshal()
	}
	return types.AuditEvent{RunID: &rid, ActorType: types.ActorSystem, Actor: SensorActor, Action: action, Target: runID.String(),
		Outcome: outcome, Data: raw}
}

// gvisorCoverageData is EventData plus the coverage word and, on a partial row, runsc's dropped count.
type gvisorCoverageData struct {
	EventData
	Coverage string `json:"coverage"`
	Dropped  uint64 `json:"dropped_total,omitempty"`
	// Unattributed is the receiver's count of points it could not write on the run; see GvisorCoverageEventUnattributed.
	Unattributed uint64 `json:"unattributed_total,omitempty"`
}

func capString(s string) string {
	if len(s) > gvisorMaxString {
		return s[:gvisorMaxString]
	}
	return s
}

func capArgs(args []string) []string {
	if len(args) > gvisorMaxArgs {
		args = args[:gvisorMaxArgs]
	}
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = capString(a)
	}
	return out
}
