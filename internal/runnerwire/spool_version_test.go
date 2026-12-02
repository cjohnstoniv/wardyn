// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The organisation's spool version reaches the runner's hook on every connect, before the replay that precedes
// READY: 2 from an organisation that says 2, and 1 from one whose AUTH_OK does not say (an older organisation).
func TestClient_SpoolVersionHook(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	const orgURL = "https://org.example"
	row := types.Runner{ID: uuid.New(), PublicKey: pub, OrgURLSHA256: federation.OrgURLSHA256(orgURL), State: types.RunnerClaimed}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	versions := []int{2, 0}
	dials := 0
	dial := func(context.Context) (Conn, error) {
		ok := AuthOK{SessionID: uuid.NewString(), PingInterval: PingInterval, SpoolVersion: versions[dials]}
		dials++
		org, run := Loopback()
		go func() {
			defer org.Close()
			if _, err := AuthenticateRunner(ctx, org, row, orgURL); err != nil {
				return
			}
			if WriteControl(ctx, org, TypeAuthOK, ok) != nil {
				return
			}
			peer := NewPeer(org, PeerConfig{Org: true})
			if peer.Start(ctx, 0) != nil {
				return
			}
			defer peer.Close()
			if payload, err := Marshal([]PendingAction{}); err == nil {
				_ = peer.Send(ctx, Frame{Type: TypePending, Payload: payload})
			}
			<-ctx.Done()
		}()
		return run, nil
	}
	var seen []string
	errReplayed := errors.New("replayed")
	hooks := idleHooks()
	hooks.SpoolVersion = func(v int) { seen = append(seen, fmt.Sprint("version ", v)) }
	hooks.StatePages = func(_ context.Context, send func(StatePage) error) error {
		return send(StatePage{InventoryID: uuid.New(), Runs: []RunState{}, Final: true})
	}
	hooks.Replay = func(context.Context, *Peer) error {
		seen = append(seen, "replay")
		return errReplayed // ends the session here: the hook's order is what is under test
	}
	client, err := NewClient(ClientConfig{OrgURL: orgURL, RunnerID: row.ID.String(), PrivateKey: key, Hooks: hooks, Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	for range versions {
		if err := client.Connect(ctx); !errors.Is(err, errReplayed) {
			t.Fatalf("Connect = %v, want the session to reach the replay", err)
		}
	}
	if want := []string{"version 2", "replay", "version 1", "replay"}; !slices.Equal(seen, want) {
		t.Fatalf("saw %q, want %q", seen, want)
	}
}
