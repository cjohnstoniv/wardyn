// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package groundtruth

import (
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	pb "gvisor.dev/gvisor/pkg/sentry/seccheck/points/points_go_proto"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

const testContainer = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// gvisorMessage is a sink message as runsc's remote sink writes it: the 8-byte header, then the payload.
func gvisorMessage(t *testing.T, msgType pb.MessageType, dropped uint32, m proto.Message) []byte {
	t.Helper()
	payload, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	hdr := make([]byte, gvisorHeaderSize)
	binary.LittleEndian.PutUint16(hdr[0:2], gvisorHeaderSize)
	binary.LittleEndian.PutUint16(hdr[2:4], uint16(msgType))
	binary.LittleEndian.PutUint32(hdr[4:8], dropped)
	return append(hdr, payload...)
}

func ctxData() *pb.ContextData { return &pb.ContextData{ContainerId: testContainer, ThreadGroupId: 42} }

func decodeMessage(t *testing.T, msg []byte) (GvisorHeader, GvisorPoint) {
	t.Helper()
	hdr, payload, err := ParseGvisorMessage(msg)
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodeGvisorPoint(hdr.MessageType, payload)
	if err != nil {
		t.Fatal(err)
	}
	return hdr, p
}

func eventData(t *testing.T, raw json.RawMessage) EventData {
	t.Helper()
	var d EventData
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// The header's DroppedCount is read as runsc writes it, and a longer header (a later wire version) is skipped by
// its own HeaderSize; a header that lies about its size is refused.
func TestParseGvisorMessage_Header(t *testing.T) {
	msg := gvisorMessage(t, pb.MessageType_MESSAGE_SENTRY_EXEC, 7, &pb.ExecveInfo{ContextData: ctxData()})
	hdr, _ := decodeMessage(t, msg)
	if hdr.Dropped != 7 || hdr.MessageType != uint16(pb.MessageType_MESSAGE_SENTRY_EXEC) {
		t.Errorf("header %+v", hdr)
	}
	longer := append([]byte{}, msg[:gvisorHeaderSize]...)
	binary.LittleEndian.PutUint16(longer[0:2], gvisorHeaderSize+4)
	longer = append(append(longer, 0xff, 0xff, 0xff, 0xff), msg[gvisorHeaderSize:]...)
	if _, p := decodeMessage(t, longer); p.ContainerID != testContainer {
		t.Errorf("longer header: container %q", p.ContainerID)
	}
	for name, bad := range map[string][]byte{
		"short":           msg[:4],
		"size below 8":    append([]byte{4, 0}, msg[2:]...),
		"size past bytes": append([]byte{0xff, 0x0f}, msg[2:]...),
	} {
		if _, _, err := ParseGvisorMessage(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The handshake answers version 1 to a sink at version 1 or above, and refuses garbage or version 0.
func TestGvisorHandshake(t *testing.T) {
	in, _ := proto.Marshal(&pb.Handshake{Version: 1})
	out, err := GvisorHandshake(in)
	var reply pb.Handshake
	if err != nil || proto.Unmarshal(out, &reply) != nil || reply.GetVersion() != 1 {
		t.Fatalf("reply %v, %v", &reply, err)
	}
	zero, _ := proto.Marshal(&pb.Handshake{Version: 0})
	for name, bad := range map[string][]byte{"version 0": zero, "not protobuf": {0xff, 0xff, 0xff}} {
		if _, err := GvisorHandshake(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// sentry/execve maps to the existing kernel.process.exec row on the gVisor stream, with the arguments whole for the
// control plane's masking to split, and the opt-in container_id attributing it.
func TestDecodeGvisorPoint_Exec(t *testing.T) {
	_, p := decodeMessage(t, gvisorMessage(t, pb.MessageType_MESSAGE_SENTRY_EXEC, 0,
		&pb.ExecveInfo{ContextData: ctxData(), BinaryPath: "/usr/bin/curl", Argv: []string{"curl", "-H", "Authorization: Bearer x", "https://example.com"}}))
	if p.ContainerID != testContainer || !p.Maps() {
		t.Fatalf("point %+v", p)
	}
	ev := p.Event()
	d := eventData(t, ev.Data)
	if ev.Action != ActionProcessExec || ev.Target != "" || ev.RunID != nil || ev.Actor != SensorActor {
		t.Errorf("event %+v: want an operator-level row with no run and no target", ev)
	}
	// The point decodes whole; the row keeps none of its strings.
	if p.target != "/usr/bin/curl" || p.data.Arguments != "-H Authorization: Bearer x https://example.com" {
		t.Errorf("decoded point %+v", p)
	}
	// The container id is the sink's claim: claimed_container, never container_id, and never mapped.
	if d.Stream != StreamGvisor || d.Correlation != CorrelationUnmapped || d.Pid != 42 || d.ContainerID != "" ||
		d.ClaimedContainer != testContainer || len(d.Argv) != 0 || d.Arguments != "" || d.Subtype != SubtypeProcessExec {
		t.Errorf("data %+v", d)
	}
}

// connect(2) entry to an inet address maps to kernel.network.connect; its exit, a unix socket and a short sockaddr
// do not, and the metadata address is flagged as on the host stream.
func TestDecodeGvisorPoint_Connect(t *testing.T) {
	inet4 := func(a, b, c, d byte, port uint16) []byte {
		sa := make([]byte, 16)
		binary.LittleEndian.PutUint16(sa[0:2], linuxAFInet)
		binary.BigEndian.PutUint16(sa[2:4], port)
		copy(sa[4:8], []byte{a, b, c, d})
		return sa
	}
	inet6 := make([]byte, 28)
	binary.LittleEndian.PutUint16(inet6[0:2], linuxAFInet6)
	binary.BigEndian.PutUint16(inet6[2:4], 443)
	inet6[23] = 1 // ::1
	unix := append([]byte{1, 0}, []byte("/tmp/sock")...)
	for name, tc := range map[string]struct {
		m       *pb.Connect
		dst     string
		outcome string
	}{
		"ipv4":     {&pb.Connect{ContextData: ctxData(), Address: inet4(10, 0, 0, 2, 3128)}, "10.0.0.2:3128", "success"},
		"ipv6":     {&pb.Connect{ContextData: ctxData(), Address: inet6}, "[::1]:443", "success"},
		"metadata": {&pb.Connect{ContextData: ctxData(), Address: inet4(169, 254, 169, 254, 80)}, "169.254.169.254:80", "failure"},
		"exit":     {&pb.Connect{ContextData: ctxData(), Address: inet4(10, 0, 0, 2, 3128), Exit: &pb.Exit{}}, "", ""},
		"unix":     {&pb.Connect{ContextData: ctxData(), Address: unix}, "", ""},
		"short":    {&pb.Connect{ContextData: ctxData(), Address: []byte{2, 0, 0}}, "", ""},
	} {
		_, p := decodeMessage(t, gvisorMessage(t, pb.MessageType_MESSAGE_SYSCALL_CONNECT, 0, tc.m))
		if tc.dst == "" {
			if p.Maps() {
				t.Errorf("%s: mapped", name)
			}
			continue
		}
		ev := p.Event()
		if ev.Action != ActionNetworkConnect || ev.Target != tc.dst || ev.Outcome != tc.outcome || eventData(t, ev.Data).Dst != tc.dst || ev.RunID != nil {
			t.Errorf("%s: event %+v", name, ev)
		}
	}
}

// A successful open(2) for writing a sensitive path maps to kernel.file.write; a read-only, failed, entry-only or
// non-sensitive open does not. A path relative to its directory fd is resolved by fd_path when present.
func TestDecodeGvisorPoint_Open(t *testing.T) {
	ok := &pb.Exit{Result: 3}
	for name, tc := range map[string]struct {
		m    *pb.Open
		path string
	}{
		"write sensitive":  {&pb.Open{ContextData: ctxData(), Exit: ok, Pathname: "/root/.ssh/authorized_keys", Flags: 1}, "/root/.ssh/authorized_keys"},
		"truncate":         {&pb.Open{ContextData: ctxData(), Exit: ok, Pathname: "/etc/passwd", Flags: linuxOTrunc}, "/etc/passwd"},
		"relative + fd":    {&pb.Open{ContextData: ctxData(), Exit: ok, FdPath: "/home/agent", Pathname: ".aws/credentials", Flags: 2}, "/home/agent/.aws/credentials"},
		"read only":        {&pb.Open{ContextData: ctxData(), Exit: ok, Pathname: "/etc/passwd"}, ""},
		"failed":           {&pb.Open{ContextData: ctxData(), Exit: &pb.Exit{Result: -13}, Pathname: "/etc/passwd", Flags: 1}, ""},
		"entry":            {&pb.Open{ContextData: ctxData(), Pathname: "/etc/passwd", Flags: 1}, ""},
		"not sensitive":    {&pb.Open{ContextData: ctxData(), Exit: ok, Pathname: "/tmp/out.txt", Flags: 1}, ""},
		"relative, no fd ": {&pb.Open{ContextData: ctxData(), Exit: ok, Pathname: "passwd", Flags: 1}, ""},
	} {
		_, p := decodeMessage(t, gvisorMessage(t, pb.MessageType_MESSAGE_SYSCALL_OPEN, 0, tc.m))
		if tc.path == "" {
			if p.Maps() {
				t.Errorf("%s: mapped", name)
			}
			continue
		}
		// The decoded point holds the path; the operator-level row holds none of it.
		if ev := p.Event(); p.target != tc.path || ev.Action != ActionFileWrite || ev.Target != "" || eventData(t, ev.Data).Path != "" ||
			strings.Contains(string(ev.Data), "authorized_keys") || strings.Contains(string(ev.Data), "credentials") {
			t.Errorf("%s: point %q event %+v", name, p.target, ev)
		}
	}
}

// container/start names its container and is no row; a type this receiver does not read is ignored, per upstream's
// compatibility rule; a payload that does not decode is an error.
func TestDecodeGvisorPoint_StartUnknownAndBad(t *testing.T) {
	_, p := decodeMessage(t, gvisorMessage(t, pb.MessageType_MESSAGE_CONTAINER_START, 0, &pb.Start{ContextData: ctxData(), Id: testContainer}))
	if p.ContainerID != testContainer || p.Maps() {
		t.Errorf("start: %+v", p)
	}
	if _, err := DecodeGvisorPoint(uint16(pb.MessageType_MESSAGE_SYSCALL_READ), nil); !IsGvisorUnknown(err) {
		t.Errorf("read: %v, want unknown", err)
	}
	if _, err := DecodeGvisorPoint(uint16(pb.MessageType_MESSAGE_SENTRY_EXEC), []byte{0xff, 0xff}); err == nil || IsGvisorUnknown(err) {
		t.Errorf("bad payload: %v", err)
	}
}

// Every field the Sentry sends is capped before it reaches a row.
func TestDecodeGvisorPoint_Caps(t *testing.T) {
	long := strings.Repeat("a", gvisorMaxString+10)
	args := make([]string, gvisorMaxArgs+50)
	for i := range args {
		args[i] = "x"
	}
	_, p := decodeMessage(t, gvisorMessage(t, pb.MessageType_MESSAGE_SENTRY_EXEC, 0,
		&pb.ExecveInfo{ContextData: &pb.ContextData{ContainerId: long}, BinaryPath: long, Argv: append([]string{"x"}, args...)}))
	if len(p.data.Argv[0]) != gvisorMaxString || len(p.data.ContainerID) != gvisorMaxString || len(strings.Fields(p.data.Arguments)) != gvisorMaxArgs {
		t.Errorf("argv0 %d, container %d, args %d", len(p.data.Argv[0]), len(p.data.ContainerID), len(strings.Fields(p.data.Arguments)))
	}
	// A container id that is not a full Docker id never reaches the row.
	if d := eventData(t, p.Event().Data); d.ClaimedContainer != "" {
		t.Errorf("claimed_container %q kept an id that is not a container id", d.ClaimedContainer)
	}
}

// The coverage rows: live on connect, partial with runsc's dropped count, lost on a disconnect while running.
func TestGvisorCoverageEvent(t *testing.T) {
	run := uuid.New()
	for coverage, action := range map[string]string{
		GvisorCoverageLive: ActionGvisorMonitorConnect, GvisorCoveragePartial: ActionGvisorMonitorDrop, GvisorCoverageLost: ActionGvisorMonitorDisconnect,
	} {
		ev := GvisorCoverageEvent(run, testContainer, coverage, 5)
		var d struct {
			Stream, Coverage, Correlation string
			ContainerID                   string `json:"container_id"`
			Dropped                       uint64 `json:"dropped_total"`
			Binding                       string `json:"binding"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		if ev.Action != action || *ev.RunID != run || d.Stream != StreamGvisor || d.Coverage != coverage || d.ContainerID != testContainer || d.Dropped != 5 || d.Binding != GvisorBindingClaimed {
			t.Errorf("%s: %+v %+v", coverage, ev, d)
		}
		if wantFail := coverage != GvisorCoverageLive; (ev.Outcome == "failure") != wantFail {
			t.Errorf("%s: outcome %s", coverage, ev.Outcome)
		}
	}
}

// A partial row carries the unattributed count beside runsc's dropped count; a zero count is left out.
func TestGvisorCoverageEventUnattributed(t *testing.T) {
	run := uuid.New()
	var d map[string]any
	if err := json.Unmarshal(GvisorCoverageEventUnattributed(run, testContainer, GvisorCoveragePartial, 0, 4, GvisorBindingDocker).Data, &d); err != nil {
		t.Fatal(err)
	}
	if d["unattributed_total"] != float64(4) || d["coverage"] != GvisorCoveragePartial || d["binding"] != GvisorBindingDocker {
		t.Errorf("data %v", d)
	}
	d = nil
	if err := json.Unmarshal(GvisorCoverageEvent(run, testContainer, GvisorCoveragePartial, 5).Data, &d); err != nil {
		t.Fatal(err)
	}
	if _, ok := d["unattributed_total"]; ok {
		t.Errorf("a zero unattributed count was written: %v", d)
	}
}

// ReduceGvisorRow keeps a bounded set whatever the sender put in a row, and a connect's destination only as a
// parsed IP and port.
func TestReduceGvisorRow(t *testing.T) {
	const secret = "run-only-value"
	run := uuid.New()
	hostile := func(action, dst string) types.AuditEvent {
		d, _ := json.Marshal(map[string]any{"stream": StreamGvisor, "subtype": secret, "pid": 7, "loader": true, "container_id": secret,
			"claimed_container": testContainer, "argv": []string{secret}, "arguments": secret, "path": secret, "dst": dst, "reason": secret,
			"binding": secret, "exec_id": secret})
		return types.AuditEvent{Action: action, RunID: &run, Target: secret, Outcome: secret, Data: d}
	}
	for name, tc := range map[string]struct {
		action, dst, wantDst, wantSubtype string
		loader                            bool
	}{
		"exec":           {ActionProcessExec, "", "", "process_exec", true},
		"file":           {ActionFileWrite, "", "", "file_write", false},
		"coverage":       {ActionGvisorMonitorDrop, "", "", "coverage", false}, // a free-text subtype is replaced by the one the action fixes
		"connect":        {ActionNetworkConnect, "10.0.0.1:443", "10.0.0.1:443", "network_connect", false},
		"connect v6":     {ActionNetworkConnect, "[::1]:8080", "[::1]:8080", "network_connect", false},
		"connect upper":  {ActionNetworkConnect, "[2001:DB8::A]:80", "[2001:db8::a]:80", "network_connect", false},
		"connect mapped": {ActionNetworkConnect, "[::FFFF:A9FE:A9FE]:80", "169.254.169.254:80", "network_connect", false},
		"connect max":    {ActionNetworkConnect, "10.0.0.1:65535", "10.0.0.1:65535", "network_connect", false},
		"connect zero":   {ActionNetworkConnect, "10.0.0.1:0", "10.0.0.1:0", "network_connect", false},
		"port 65536":     {ActionNetworkConnect, "10.0.0.1:65536", "", "network_connect", false},
		"port 080":       {ActionNetworkConnect, "10.0.0.1:080", "", "network_connect", false},
		"port sign":      {ActionNetworkConnect, "10.0.0.1:+80", "", "network_connect", false},
		"port text":      {ActionNetworkConnect, "10.0.0.1:" + secret, "", "network_connect", false},
		"host text":      {ActionNetworkConnect, secret + ":443", "", "network_connect", false},
		"ip leading 0":   {ActionNetworkConnect, "010.0.0.1:443", "", "network_connect", false},
		"zone":           {ActionNetworkConnect, "[fe80::1%eth0]:80", "", "network_connect", false},
		"no port":        {ActionNetworkConnect, "10.0.0.1", "", "network_connect", false},
	} {
		ev := hostile(tc.action, tc.dst)
		if !ReduceGvisorRow(&ev, "gvisor_unattributed") {
			t.Errorf("%s: not reduced", name)
		}
		d := eventData(t, ev.Data)
		if ev.RunID != nil || ev.Target != tc.wantDst || d.Dst != tc.wantDst || d.Loader != tc.loader || d.Pid != 7 || string(d.Subtype) != tc.wantSubtype ||
			d.ClaimedContainer != testContainer || d.Reason != "gvisor_unattributed" || d.Correlation != CorrelationUnmapped || d.Binding != "" ||
			ev.Outcome != "failure" || strings.Contains(string(ev.Data)+ev.Target, secret) {
			t.Errorf("%s: %+v data %s", name, ev, ev.Data)
		}
	}
	// A reason of the ingest's own list is kept on a row it left run-less; any other is dropped.
	for reason, want := range map[string]string{"run_id_not_found": "run_id_not_found", "run_ended": "run_ended", secret: ""} {
		d, _ := json.Marshal(map[string]any{"stream": StreamGvisor, "reason": reason, "container_id": testContainer, "binding": "docker"})
		ev := types.AuditEvent{Action: ActionGvisorMonitorConnect, Outcome: "success", Data: d}
		ReduceGvisorRow(&ev, "")
		if got := eventData(t, ev.Data); got.Reason != want || got.ClaimedContainer != testContainer || got.Binding != "docker" {
			t.Errorf("reason %q: %s", reason, ev.Data)
		}
	}
}

// IsGvisorStream reads `stream` by its exact key, and takes any other spelling of that key for the stream.
func TestIsGvisorStream(t *testing.T) {
	for data, want := range map[string]bool{
		`{"stream":"gvisor"}`:                 true,
		`{"stream":"gvisor","Stream":"ebpf"}`: true,
		`{"stream":"ebpf","Stream":"gvisor"}`: true,
		`{"STREAM":"gvisor"}`:                 true,
		`{"stream":"ebpf"}`:                   false,
		`{"stream":"Gvisor"}`:                 false,
		`{"stream":"gvisor "}`:                false,
		`{"stream":7}`:                        false,
		`{"subtype":"process_exec"}`:          false,
		`not json`:                            false,
		``:                                    false,
	} {
		if got := IsGvisorStream(&types.AuditEvent{Data: json.RawMessage(data)}); got != want {
			t.Errorf("%s: %v, want %v", data, got, want)
		}
	}
	// A reserved coverage action is the stream's whatever its data says; a point action shares the host sensor's name
	// and goes by its data.
	for _, data := range []string{``, `{"stream":"ebpf"}`, `{}`, `x`, `{"stream":"gvisor"}`} {
		for _, action := range []string{ActionGvisorMonitorConnect, ActionGvisorMonitorDrop, ActionGvisorMonitorDisconnect} {
			if !IsGvisorStream(&types.AuditEvent{Action: action, Data: json.RawMessage(data)}) {
				t.Errorf("%s with data %q is not the stream", action, data)
			}
		}
	}
	// So is any other action under the reserved prefix, which UnknownGvisorAction then refuses.
	for _, data := range []string{``, `{"stream":"ebpf"}`, `{}`} {
		ev := types.AuditEvent{Action: GvisorMonitorActionPrefix + "extra", Data: json.RawMessage(data)}
		if !IsGvisorStream(&ev) || !UnknownGvisorAction(&ev) {
			t.Errorf("%s with data %q: stream %v, unknown %v; want both", ev.Action, data, IsGvisorStream(&ev), UnknownGvisorAction(&ev))
		}
	}
	if IsGvisorStream(&types.AuditEvent{Action: ActionProcessExec, Data: json.RawMessage(`{"stream":"ebpf"}`)}) {
		t.Error("a host exec was taken for the stream")
	}
}

// A run keeps a gVisor row only as a coverage row of the receiver's exact shape; every row the receiver writes passes,
// and each deviation is reduced. An action outside the six is unknown.
func TestGvisorCoverageKeepsRun(t *testing.T) {
	run := uuid.New()
	for _, coverage := range []string{GvisorCoverageLive, GvisorCoveragePartial, GvisorCoverageLost} {
		for _, binding := range []string{GvisorBindingClaimed, GvisorBindingDocker} {
			ev := GvisorCoverageEventUnattributed(run, testContainer, coverage, 5, 3, binding)
			if !GvisorCoverageKeepsRun(&ev) || ReduceGvisorRow(&ev, "x") || ev.RunID == nil {
				t.Errorf("%s/%s: the receiver's own row was reduced: %s", coverage, binding, ev.Data)
			}
		}
	}
	ok := func() types.AuditEvent { return GvisorCoverageEvent(run, testContainer, GvisorCoveragePartial, 5) }
	mut := func(f func(*types.AuditEvent), key string, val any) types.AuditEvent {
		ev := ok()
		var m map[string]any
		_ = json.Unmarshal(ev.Data, &m)
		if key != "" {
			m[key] = val
		}
		ev.Data, _ = json.Marshal(m)
		f(&ev)
		return ev
	}
	none := func(*types.AuditEvent) {}
	// The outcome is bound to the action: live succeeds, partial and lost fail.
	words := map[string]string{ActionGvisorMonitorConnect: GvisorCoverageLive, ActionGvisorMonitorDrop: GvisorCoveragePartial, ActionGvisorMonitorDisconnect: GvisorCoverageLost}
	for action, want := range map[string]string{ActionGvisorMonitorConnect: "success", ActionGvisorMonitorDrop: "failure", ActionGvisorMonitorDisconnect: "failure"} {
		for _, outcome := range []string{"success", "failure", "denied", ""} {
			ev := types.AuditEvent{Action: action, RunID: &run, Target: run.String(), Outcome: outcome}
			ev.Data, _ = json.Marshal(map[string]any{"stream": "gvisor", "subtype": "coverage", "container_id": testContainer,
				"binding": "claimed", "correlation": "mapped", "coverage": words[action]})
			if got := GvisorCoverageKeepsRun(&ev); got != (outcome == want) {
				t.Errorf("%s with outcome %q: keeps run %v, want %v", action, outcome, got, outcome == want)
			}
		}
	}
	for name, ev := range map[string]types.AuditEvent{
		"extra key":        mut(none, "path", "/x"),
		"case-variant key": mut(none, "Argv", "x"),
		"subtype":          mut(none, "subtype", "process_exec"),
		"binding":          mut(none, "binding", "other"),
		"correlation":      mut(none, "correlation", "unmapped"),
		"coverage word":    mut(none, "coverage", "live"), // the action is drop
		"container id":     mut(none, "container_id", "short"),
		"count text":       mut(none, "dropped_total", "5"),
		"count negative":   mut(none, "unattributed_total", -1),
		"stream":           mut(none, "stream", "ebpf"),
		"target":           mut(func(e *types.AuditEvent) { e.Target = "other" }, "", nil),
		"outcome":          mut(func(e *types.AuditEvent) { e.Outcome = "denied" }, "", nil),
		"outcome flipped":  mut(func(e *types.AuditEvent) { e.Outcome = "success" }, "", nil), // drop is a failure row
		"no run":           mut(func(e *types.AuditEvent) { e.RunID = nil }, "", nil),
		"action":           mut(func(e *types.AuditEvent) { e.Action = ActionProcessExec }, "", nil),
		"action case":      mut(func(e *types.AuditEvent) { e.Action = "kernel.Gvisor_monitor.drop" }, "", nil),
		"not json":         mut(func(e *types.AuditEvent) { e.Data = json.RawMessage("x") }, "", nil),
	} {
		if GvisorCoverageKeepsRun(&ev) {
			t.Errorf("%s: kept a run", name)
		}
	}
	for action, want := range map[string]bool{ActionProcessExec: false, ActionNetworkConnect: false, ActionFileWrite: false,
		ActionGvisorMonitorConnect: false, ActionGvisorMonitorDrop: false, ActionGvisorMonitorDisconnect: false,
		"kernel.Process.Exec": true, "kernel.process.exec ": true, "kernel.gvisor_monitor.x": true, "kernel.anything": true} {
		ev := types.AuditEvent{Action: action, Data: json.RawMessage(`{"stream":"gvisor"}`)}
		if got := UnknownGvisorAction(&ev); got != want {
			t.Errorf("%s: unknown %v, want %v", action, got, want)
		}
		// With a host stream marker only an action under the reserved prefix is the stream's, and so unknown here.
		ev.Data = json.RawMessage(`{"stream":"ebpf"}`)
		if got := UnknownGvisorAction(&ev); got != (action == "kernel.gvisor_monitor.x") {
			t.Errorf("%s with a host marker: unknown %v", action, got)
		}
	}
}
