// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestKeptMachineExpiryIsTheDatabasesWhateverTheReplicaClock: a resume's admission and its claim agree on whether a
// machine has expired on the database's clock, whichever way the replica's own clock is off: a fast clock does not
// refuse a machine the database still holds, and a slow one does not admit one it has expired.
func TestKeptMachineExpiryIsTheDatabasesWhateverTheReplicaClock(t *testing.T) {
	dbNow := time.Now().UTC()
	for name, tc := range map[string]struct {
		skew    time.Duration // the replica's clock less the database's
		expires time.Duration // the machine's deadline from the database's now
		expired bool
	}{
		"fast replica, machine still kept":    {skew: 10 * time.Minute, expires: time.Minute},
		"slow replica, machine expired":       {skew: -10 * time.Minute, expires: -time.Minute, expired: true},
		"in step, machine still kept":         {expires: time.Minute},
		"in step, machine expired":            {expires: -time.Minute, expired: true},
		"fast replica, machine expired":       {skew: 10 * time.Minute, expires: -time.Minute, expired: true},
		"slow replica, machine still kept":    {skew: -10 * time.Minute, expires: time.Minute},
		"fast replica, deadline at database":  {skew: 10 * time.Minute, expired: true},
		"slow replica, deadline at database":  {skew: -10 * time.Minute, expired: true},
		"in step, deadline a second from now": {expires: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			r := newKeptRig(t, keepingCaps())
			r.st.dbClock = dbNow
			r.srv.cfg.Now = func() time.Time { return dbNow.Add(tc.skew) }
			r.kept("web", func(m *types.KeptMachine) { m.ExpiresAt = dbNow.Add(tc.expires) })
			plan, rf := r.decide(r.ask(client.RunMachine{Resume: "web"}))
			if tc.expired {
				wantKeptRefusal(t, rf, http.StatusGone, reasonKeptMachineExpired, keptMachineExpiredMsg)
				return
			}
			if rf != nil {
				t.Fatalf("admission refused a machine the database holds: %+v", rf.body)
			}
			if _, ok := r.srv.keptMachineAtDispatch(context.Background(), r.startingRun(), plan); !ok {
				t.Fatal("the claim refused a machine the database holds")
			}
		})
	}
}

// TestKeptMachineClaimRefusesOneThatExpiredAfterAdmission: a machine admitted while it was kept and expired on the
// database's clock before its claim is refused as expired by the claim. The fake store answers this case too, so
// the table in TestKeptMachineExpiryIsTheDatabasesWhateverTheReplicaClock is what pins the database clock.
func TestKeptMachineClaimRefusesOneThatExpiredAfterAdmission(t *testing.T) {
	dbNow := time.Now().UTC()
	r := newKeptRig(t, keepingCaps())
	r.st.dbClock = dbNow
	r.kept("web", func(m *types.KeptMachine) { m.ExpiresAt = dbNow.Add(time.Minute) })
	plan, rf := r.decide(r.ask(client.RunMachine{Resume: "web"}))
	if rf != nil {
		t.Fatalf("admission refused: %+v", rf.body)
	}
	r.st.dbClock = dbNow.Add(2 * time.Minute)
	if _, ok := r.srv.keptMachineAtDispatch(context.Background(), r.startingRun(), plan); ok {
		t.Fatal("the claim took a machine the database had expired")
	}
}
