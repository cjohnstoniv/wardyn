// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A LEASE that reaches a runner before its session is READY ends the session and is never handed to the runner.
func TestClientEndsTheSessionOnALeaseBeforeReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	const orgURL = "https://org.example"
	row := types.Runner{ID: uuid.New(), PublicKey: pub, OrgURLSHA256: federation.OrgURLSHA256(orgURL), State: types.RunnerClaimed}
	org, run := Loopback()
	go func() {
		if _, err := AuthenticateRunner(ctx, org, row, orgURL); err != nil {
			return
		}
		if err := WriteControl(ctx, org, TypeAuthOK, AuthOK{SessionID: uuid.NewString(), PingInterval: PingInterval}); err != nil {
			return
		}
		peer := NewPeer(org, PeerConfig{Org: true})
		if err := peer.Start(ctx, 0); err == nil {
			payload, _ := Marshal(Lease{RunID: uuid.New()})
			_ = peer.Send(ctx, Frame{Type: TypeLease, Payload: payload}) // no PENDING: the runner is not READY
		}
	}()
	leased := false
	hooks := idleHooks()
	hooks.Lease = func(context.Context, Lease) error { leased = true; return nil }
	client, err := NewClient(ClientConfig{OrgURL: orgURL, RunnerID: row.ID.String(), PrivateKey: key, Hooks: hooks,
		Dial: func(context.Context) (Conn, error) { return run, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(ctx); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("Connect = %v, want ErrBadFrame", err)
	}
	if leased {
		t.Fatal("the runner was handed a lease its session was not ready for")
	}
}
