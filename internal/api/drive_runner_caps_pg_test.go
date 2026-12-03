// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// What a runner reports about the drives kept on it is read on every replica, not only on the one that holds the
// runner's session. Two servers share one Postgres. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A replica that does not hold the runner's session reads the runner's drive caps from the replica that does, under the
// request's context, so a create there judges the same runner the same way. When the holder stops answering, the caps are
// unknown and a create there is refused: it never mounts a drive on the strength of a report it can no longer reach.
func TestRunnerPlacedDriveCaps_NonHolderReplica(t *testing.T) {
	f := newPeerFixture(t)
	id := f.rn.ID
	f.waitHolder(t, f.session(t))

	caps := laptopCaps(types.CC1, types.CC2, types.CC3)
	caps.Drives, caps.RunsNamespaces = true, []string{keNS}
	f.srv.runnerEndpoint(id).sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: mustJSON(caps)})
	if drives, ns, known := f.srv.runnerPlacedDriveCaps(context.Background(), id); !known || !drives || !slices.Equal(ns, []string{keNS}) {
		t.Fatalf("the holder reads drives %v namespaces %v known %v; want the reported caps", drives, ns, known)
	}

	b := f.nonHolder(t)
	peerWithin(t, 10*time.Second, "the other replica holds the runner's route", func() bool {
		_, held := b.runnerPeering().view.Holder(id)
		return held && hasEndpoint(b, id)
	})

	// A context that has already ended reads nothing through the holder: the read honours the request's context.
	ended, end := context.WithCancel(f.ctx)
	end()
	if drives, ns, known := b.runnerPlacedDriveCaps(ended, id); known || drives || len(ns) != 0 {
		t.Errorf("a read under an ended context = drives %v namespaces %v known %v, want nothing known", drives, ns, known)
	}

	ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
	defer cancel()
	drives, ns, known := b.runnerPlacedDriveCaps(ctx, id)
	if !known || !drives || !slices.Equal(ns, []string{keNS}) {
		t.Fatalf("the other replica reads drives %v namespaces %v known %v; want the holder's report", drives, ns, known)
	}
	if !b.runnerMountsPlacedDrives(ctx, id, keNS) || b.runnerMountsPlacedDrives(ctx, id, "another-team") {
		t.Error("the other replica must read the runner as mounting drives in its namespace and in no other")
	}

	mounts := []types.DriveMount{{DriveName: "Cluster share", Backend: types.DriveBackendK8sPVCStatic, RunnerID: &id, Namespace: keNS}}
	if verified := b.drivePathsOn(id, mounts); !verified["SandboxSpec.Drives[0]"] {
		t.Errorf("with the holder up the other replica verifies the kept drive on the runner: %v", verified)
	}

	// The holder stops answering and its session ends: after the other replica's kept answer expires, nothing is known.
	f.ts.Close()
	f.disconnect()
	peerWithin(t, 40*time.Second, "the other replica no longer knows the runner's drive caps", func() bool {
		c, stop := context.WithTimeout(f.ctx, 3*time.Second)
		defer stop()
		d, _, k := b.runnerPlacedDriveCaps(c, id)
		return !k && !d
	})
	if b.runnerMountsPlacedDrives(f.ctx, id, keNS) {
		t.Error("with the holder gone the other replica still reads the runner as mounting the namespace")
	}
	verified := b.drivePathsOn(id, mounts)
	if verified["SandboxSpec.Drives[0]"] {
		t.Fatalf("with the holder gone the other replica verifies the kept drive: %v", verified)
	}
	_, refusal := placement.LocalEligibility(placement.LocalPlan{
		Spec:               runner.SandboxSpec{RunID: uuid.New(), Namespace: keNS, Drives: mounts},
		VerifiedLocalPaths: verified,
		OwnerKind:          types.RunnerOwnerOrg,
	})
	if refusal == nil || refusal.Reason != placement.ReasonPlacementCapability {
		t.Errorf("a create judged on the other replica with the holder gone = %+v, want %s", refusal, placement.ReasonPlacementCapability)
	}
}
