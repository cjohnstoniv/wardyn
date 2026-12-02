// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerspool

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// RecordVersion is the newest spool record version this build writes, reads and replays. Version 1 (v omitted) is
// every record before call spans; version 2 adds a call record (egress.CallEnded, DecisionLog.Call) or a span id
// (DecisionLog.SpanID). A reader never decodes, hashes or sends a record above the version it may handle.
const RecordVersion = 2

// RecordVersionOf is the version a record holding d needs: 2 for a call record or a span id, else 1.
func RecordVersionOf(d egress.DecisionLog) int {
	if d.Decision == egress.CallEnded || d.Call != nil || d.SpanID != "" {
		return 2
	}
	return 1
}

// RecordVersionOfBytes reads only the version of b, a record or a record body as raw JSON, with every other field
// allowed and ignored. b must be a JSON object. A missing v is version 1, and so is v 0. An explicit null, any value
// that is not a non-negative integer, and a top-level key that is v in another letter case are errors. The caller
// bounds b (MaxRecordBytes). It is read before anything that depends on the version: a typed decode drops fields
// this build does not know, and a digest re-marshals the typed record.
func RecordVersionOfBytes(b []byte) (int, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil || top == nil { // a top-level null leaves top nil
		return 0, errRecordVersion
	}
	for k := range top {
		if k != "v" && strings.EqualFold(k, "v") { // the strict decode would take it as v
			return 0, errRecordVersion
		}
	}
	raw, ok := top["v"]
	if !ok {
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
