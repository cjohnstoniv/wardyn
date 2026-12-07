// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The fake recognises a retried turn end before it checks the cap, as the store does: a replay of the last end at
// capacity returns the stored event, a fresh event at capacity is refused, and neither changes the count.
func TestAssistantFakeRunEventCapAfterRepeat(t *testing.T) {
	f := newAssistantFake(types.SiteConfig{})
	run := f.seedRun(t, "sub-cap-repeat")
	s := assistantLiveSession("sub-cap-repeat", &run, types.AssistantBinding{})
	n := store.AssistantSessionEventsMax
	evs := []types.AssistantEvent{{Seq: 1, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{}`)}}
	for i := 2; i < n; i++ {
		evs = append(evs, types.AssistantEvent{Seq: int64(i), Kind: types.AssistantEventText, Payload: json.RawMessage(`{}`)})
	}
	evs = append(evs, types.AssistantEvent{Seq: int64(n), Kind: types.AssistantEventTurnEnd, Payload: json.RawMessage(`{"turn_seq":1}`)})
	f.seed(s, evs...)
	ctx := context.Background()

	got, err := f.AppendAssistantRunEvent(ctx, s.ID, types.AssistantEventTurnEnd, []byte(`{}`))
	if err != nil {
		t.Fatalf("a replay of the last end at the cap = %v, want the stored event", err)
	}
	if got.Seq != int64(n) {
		t.Errorf("replay returned seq %d, want the stored end %d", got.Seq, n)
	}
	if _, err := f.AppendAssistantRunEvent(ctx, s.ID, types.AssistantEventText, []byte(`{}`)); !errors.Is(err, store.ErrAssistantSessionFull) {
		t.Errorf("a fresh event at the cap = %v, want ErrAssistantSessionFull", err)
	}
	if got := len(f.eventsOf(s.ID)); got != n {
		t.Errorf("%d events after the replay and the refusal, want %d", got, n)
	}
}
