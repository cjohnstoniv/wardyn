// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// A CLI session is live only until its idle end: cliSessionLive is the redemption's check, and it must
// agree with the refresh's cliSessionEnded on the idle term, not only on the absolute end.
func TestCLISessionLive_IdleEndIsTheEnd(t *testing.T) {
	s := &Server{cfg: Config{CLISignIn: CLISignInConfig{SessionIdle: time.Hour}}}
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	key := []byte("0123456789abcdef0123456789abcdef")
	row := store.CLISessionRow{Identity: store.CLIIdentity{Principal: "ada"}, PublicKey: key,
		CreatedAt: t0, LastRefreshAt: t0, ExpiresAt: t0.Add(30 * 24 * time.Hour)}
	if !s.cliSessionLive(row, "ada", key, t0.Add(59*time.Minute)) {
		t.Fatal("a session 59 minutes into a 1 hour idle lifetime is not live, want live")
	}
	if s.cliSessionLive(row, "ada", key, t0.Add(60*time.Minute)) {
		t.Fatal("a session at its idle end is live, want ended")
	}
}
