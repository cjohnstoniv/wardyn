// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/livebus"
)

// A change with no session publishes no live-bus notice; one with a session does.
func TestAssistantChangedWithNoSessionPublishesNothing(t *testing.T) {
	srv, _ := miscCovBusServer(t, "replica-a")
	logs := miscCovCaptureLogs(t)

	srv.assistantChanged(uuid.Nil, nil)
	srv.WaitBackground()
	if _, ok := logs.find("a notice to the other replicas was not sent"); ok {
		t.Fatal("a change with no session published a notice")
	}

	srv.assistantChanged(uuid.New(), nil)
	srv.WaitBackground()
	rec, ok := logs.find("a notice to the other replicas was not sent")
	if !ok {
		t.Fatal("a change with a session published no notice")
	}
	if v, _ := logs.attr(rec, "kind"); v.String() != livebus.KindAssistantEvent {
		t.Errorf("kind = %v, want %s", v, livebus.KindAssistantEvent)
	}
}
