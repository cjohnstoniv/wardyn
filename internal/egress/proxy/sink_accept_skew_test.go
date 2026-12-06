// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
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

// A stream that ends where a new frame would begin is io.EOF; one that ends inside a frame, in its length or before
// or inside its body, is io.ErrUnexpectedEOF, so runnerd never takes a frame it saw begin for the stream's normal end.
func TestReadSinkFrameTellsACutFromTheEnd(t *testing.T) {
	whole := sinkWire(t, `{"t":"drained","gen":1,"final_seq":1,"consumed":2}`)
	b := make([]byte, whole.Len())
	if _, err := whole.Read(b); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		wire []byte
		want error
	}{
		{"nothing", nil, io.EOF},
		{"part of the length", b[:2], io.ErrUnexpectedEOF},
		{"the length alone", b[:4], io.ErrUnexpectedEOF},
		{"part of the body", b[:9], io.ErrUnexpectedEOF},
	} {
		if f, err := ReadSinkFrame(bytes.NewReader(tc.wire)); err != tc.want {
			t.Errorf("%s: %+v, %v; want %v", tc.name, f, err, tc.want)
		}
	}
	if f, err := ReadSinkFrame(bytes.NewReader(b)); err != nil || f.T != FrameDrained || f.Consumed != 2 {
		t.Fatalf("the whole frame: %+v, %v", f, err)
	}
}
