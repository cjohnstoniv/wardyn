// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerspool

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// RecordVersion is the newest spool record version this build writes, reads and replays. Version 1 (v omitted) is
// every record before call spans; version 2 adds a call record (egress.CallEnded, DecisionLog.Call) or a span id
// (DecisionLog.SpanID); version 3 adds the policy version (DecisionLog.PolicyVersion) and the TLS groups of a request's two legs
// (DecisionLog.AgentTLSGroup, DecisionLog.OriginTLSGroup); version 4 adds a git transfer's byte counts
// (DecisionLog.GitTransfer). A reader never decodes,
// hashes or sends a record above the version it may handle.
const RecordVersion = 4

// TraceRecordVersion is the version a call record or a span id needs: the least an organisation must store for a
// runner's proxy to write call spans.
const TraceRecordVersion = 2

// RecordVersionOf is the version a record holding d needs: 4 for a git transfer's byte counts, 3 for a policy version
// or a TLS group, 2 for a call record or a span id, else 1.
func RecordVersionOf(d egress.DecisionLog) int {
	if d.GitTransfer != nil {
		return 4
	}
	if d.PolicyVersion != "" || d.AgentTLSGroup != "" || d.OriginTLSGroup != "" {
		return 3
	}
	if d.Decision == egress.CallEnded || d.Call != nil || d.SpanID != "" {
		return 2
	}
	return 1
}

// RecordVersionOfBytes reads only the version of b, a record or a record body as raw JSON, with every other field
// allowed and ignored. b must be a JSON object. A missing v is version 1, and so is v 0. An explicit null, any value
// that is not a non-negative integer, a top-level key that is v in another letter case, and a second top-level v are
// errors. The caller bounds b (MaxRecordBytes). It is read before anything that depends on the version: a typed
// decode drops fields this build does not know, and a digest re-marshals the typed record.
func RecordVersionOfBytes(b []byte) (int, error) {
	// The keys are walked one by one, never through a map: a map keeps only the last of two v keys, so a record
	// naming two versions would be judged by one of them.
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return 0, errRecordVersion
	}
	var raw json.RawMessage
	for dec.More() {
		t, err := dec.Token()
		k, ok := t.(string)
		var val json.RawMessage
		if err != nil || !ok || dec.Decode(&val) != nil {
			return 0, errRecordVersion
		}
		if !strings.EqualFold(k, "v") {
			continue
		}
		if k != "v" || raw != nil { // the strict decode would take either as v
			return 0, errRecordVersion
		}
		raw = val
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return 0, errRecordVersion
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return 0, errRecordVersion
	}
	if raw == nil {
		return 1, nil
	}
	// A JSON null into an int has no effect and no error, so it is refused on the raw bytes first.
	var v int
	if string(bytes.TrimSpace(raw)) == "null" || json.Unmarshal(raw, &v) != nil || v < 0 {
		return 0, errRecordVersion
	}
	return max(v, 1), nil
}

// errRecordVersion says a record's version could not be read: it is malformed, whatever its other fields hold.
var errRecordVersion = errors.New("runnerspool: the record's version is not readable")
