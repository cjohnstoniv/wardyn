// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An older runner's receipt, which names no reason, decodes under the current organisation's strict reader, and the
// current organisation's AUTH_OK says it reads one while an older organisation's AUTH_OK says nothing.
func TestAgentExitReasonCompatibility(t *testing.T) {
	old, err := json.Marshal(map[string]any{"generation": uuid.New(), "exec_id": "e", "ref": "r", "code": 3, "observed_at": time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	var exit AgentExit
	dec := json.NewDecoder(bytes.NewReader(old))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&exit); err != nil || exit.Code != 3 || exit.Reason != "" {
		t.Fatalf("an older runner's receipt decoded as %+v, %v; want code 3 and no reason", exit, err)
	}
	withReason, err := json.Marshal(AgentExit{Code: 137, Reason: types.ExitOOMKilled})
	if err != nil || !bytes.Contains(withReason, []byte(`"reason":"oom_killed"`)) {
		t.Fatalf("a receipt with a reason marshals as %s (%v)", withReason, err)
	}
	if b, _ := json.Marshal(AgentExit{Code: 3}); bytes.Contains(b, []byte("reason")) {
		t.Errorf("a receipt with no reason marshals as %s, want no reason key", b)
	}
	var ok AuthOK
	if err := json.Unmarshal([]byte(`{"session_id":"s","resumed":false}`), &ok); err != nil || ok.ExitReason {
		t.Errorf("an older organisation's AUTH_OK reads exit_reason = %v (%v), want false", ok.ExitReason, err)
	}
	if err := json.Unmarshal([]byte(`{"session_id":"s","exit_reason":true}`), &ok); err != nil || !ok.ExitReason {
		t.Errorf("AUTH_OK with exit_reason reads %v (%v), want true", ok.ExitReason, err)
	}
}

// The receipt hash leaves the reason out and is otherwise the hash of the receipt's JSON as it was before the
// reason existed, so a hash stored earlier still matches.
func TestAgentExitReceiptHashIgnoresTheReason(t *testing.T) {
	exit := AgentExit{Generation: uuid.New(), ExecID: "e", Ref: "r", Code: 137, ObservedAt: time.Now().UTC()}
	b, err := json.Marshal(exit)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	want := hex.EncodeToString(sum[:])
	if got := exit.ReceiptHash(); got != want {
		t.Errorf("hash of an exit with no reason = %s, want %s", got, want)
	}
	exit.Reason = types.ExitOOMKilled
	if got := exit.ReceiptHash(); got != want {
		t.Errorf("hash of the same exit with a reason = %s, want %s", got, want)
	}
	exit.Code = 3
	if got := exit.ReceiptHash(); got == want {
		t.Error("another exit has the same hash")
	}
}
