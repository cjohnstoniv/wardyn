// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"
)

func sinkWire(t *testing.T, payload string) *bytes.Reader {
	t.Helper()
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(payload)))
	return bytes.NewReader(append(n[:], payload...))
}

// A runner from before the organisation's version rode the accept names none: read as unknown, so a proxy of this
// build writes no version-3 field to it, however high its own record_version.
func TestSinkAccept_OlderRunnerNamesNoOrgVersion(t *testing.T) {
	acc, err := ReadSinkFrame(sinkWire(t, `{"t":"accept","gen":1,"seq":0,"usage":true,"dns":true,"record_version":2,"trace":true}`))
	if err != nil || acc.OrgRecordVersion != 0 || acc.RecordVersion != 2 {
		t.Fatalf("accept = %+v (%v), want no org_record_version", acc, err)
	}
	s := &decisionSink{remote: &remoteSink{}}
	s.remote.readerV.Store(int32(min(max(acc.RecordVersion, 1), 3)))
	s.remote.orgV.Store(int32(acc.OrgRecordVersion))
	if s.takesV3() {
		t.Fatal("a sink behind a runner naming no organisation version takes version 3")
	}
}

// A proxy from before the field decodes the sink's frames with the same plain json.Unmarshal (no DisallowUnknownFields),
// so an accept that names org_record_version reads there as it did: its other fields intact, the new one ignored.
func TestSinkAccept_OlderProxyIgnoresOrgVersion(t *testing.T) {
	b, err := json.Marshal(SinkFrame{T: FrameAccept, Gen: 4, RecordVersion: 3, OrgRecordVersion: 3, Trace: true})
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		T             string `json:"t"`
		Gen           uint64 `json:"gen"`
		RecordVersion int    `json:"record_version"`
		Trace         bool   `json:"trace"`
	}
	if err := json.Unmarshal(b, &old); err != nil || old.T != FrameAccept || old.Gen != 4 || old.RecordVersion != 3 || !old.Trace {
		t.Fatalf("older proxy's decode of %s = %+v (%v)", b, old, err)
	}
	// And this build's own decoder keeps tolerating a key it does not know, which is what lets the next field ride the same way.
	if f, err := ReadSinkFrame(sinkWire(t, `{"t":"accept","gen":4,"record_version":3,"org_record_version":3,"future":1}`)); err != nil || f.OrgRecordVersion != 3 {
		t.Fatalf("decode with an unknown key = %+v (%v)", f, err)
	}
}
