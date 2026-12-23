// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// macRunnerCalls is every call of the four verbs the replica jobs reach a Mac with, as the runner received them.
type macRunnerCalls struct {
	mu        sync.Mutex
	kept      []runnerwire.KeptMachineArgs
	reclaimed []types.DriveMount
	erased    []uuid.UUID
	pushed    int
}

func (c *macRunnerCalls) snapshot() (kept []runnerwire.KeptMachineArgs, reclaimed []types.DriveMount, erased []uuid.UUID, pushed int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append(kept, c.kept...), append(reclaimed, c.reclaimed...), append(erased, c.erased...), c.pushed
}

// macHolder is a peer fixture whose runner answers as a Mac that keeps machines and disk drives: it serves kept_machine,
// reclaim_drive, erase_resident and workload_status, and records each.
type macHolder struct {
	*peerFixture
	calls *macRunnerCalls
}

// newMacHolder is a replica holding a runner that reports a Mac's caps. inventory also gives it an (empty) kept machine
// inventory, which the kept machine sweep needs before this replica trusts it.
func newMacHolder(t *testing.T, inventory bool) *macHolder {
	t.Helper()
	f := newPeerFixture(t)
	calls := &macRunnerCalls{}
	call, replay := f.hooks.Call, f.hooks.Replay
	f.hooks.Call = func(ctx context.Context, peer *runnerwire.Peer, id uint32, method string, args json.RawMessage) (any, error) {
		switch method {
		case runnerwire.MethodKeptMachine:
			var a runnerwire.KeptMachineArgs
			if err := runnerwire.Unmarshal(args, &a); err != nil {
				return nil, err
			}
			calls.mu.Lock()
			calls.kept = append(calls.kept, a)
			calls.mu.Unlock()
			return runnerwire.KeptMachineResult{Outcome: runnerwire.KeptMachineDeleted}, nil
		case runnerwire.MethodReclaimDrive:
			var m types.DriveMount
			if err := runnerwire.Unmarshal(args, &m); err != nil {
				return nil, err
			}
			calls.mu.Lock()
			calls.reclaimed = append(calls.reclaimed, m)
			calls.mu.Unlock()
			return runnerwire.ReclaimDriveResult{Outcome: runner.DriveReclaimDeleted}, nil
		case runnerwire.MethodEraseResident:
			var a runnerwire.EraseResidentArgs
			if err := runnerwire.Unmarshal(args, &a); err != nil {
				return nil, err
			}
			calls.mu.Lock()
			calls.erased = append(calls.erased, a.RunID)
			calls.mu.Unlock()
			return nil, nil
		case runnerwire.MethodWorkloadStatus:
			calls.mu.Lock()
			calls.pushed++
			calls.mu.Unlock()
			return nil, nil
		}
		return call(ctx, peer, id, method, args)
	}
	f.hooks.Replay = func(ctx context.Context, peer *runnerwire.Peer) error {
		if err := replay(ctx, peer); err != nil {
			return err
		}
		support, err := f.fake.Classes(ctx)
		if err != nil {
			return err
		}
		mac := &runnerwire.MacVMCaps{KeptMachines: true, KeptConditionalDelete: true, DiskDrives: true}
		if inventory {
			mac.Kept = &runnerwire.MacVMKept{}
		}
		data, err := runnerwire.Marshal(runnerwire.Caps{Support: support, Version: "test", Retire: true, ProxyFence: true, MacOSVM: mac,
			Capacity: placement.Capacity{CPUMillisMax: types.RunnerPoolCPUMillisMax, MemoryMiBMax: types.RunnerPoolMemoryMiBMax}})
		if err != nil {
			return err
		}
		return peer.EventAck(ctx, runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	}
	f.moveSession(t) // the next session reports the Mac's caps and answers its verbs
	f.waitHolder(t, f.session(t))
	return &macHolder{peerFixture: f, calls: calls}
}

// otherReplica is a second replica that reads the runner online, with its Mac's caps, through the holder.
func (m *macHolder) otherReplica(t *testing.T) *Server {
	t.Helper()
	b := m.nonHolder(t)
	peerWithin(t, 10*time.Second, "the other replica reads the runner online with the Mac's caps", func() bool {
		return b.RunnerOnline(m.rn.ID) && b.keptMachinesReachable(m.rn.ID) && b.macDiskReachable(m.rn.ID)
	})
	if b.runnerHeldHere(m.rn.ID) {
		t.Fatal("the other replica holds the runner's session")
	}
	return b
}

// keptMachine is a kept machine of the runner's owner on the runner.
func (m *macHolder) keptMachine(t *testing.T, name string) types.KeptMachine {
	t.Helper()
	owner := m.rn.Owner
	run := newFinalizeRun()
	run.CreatedBy, run.Placement, run.RunnerID = owner, types.PlacementLocal, &m.rn.ID
	run, err := m.st.CreateRun(m.ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	km, err := m.st.CreateKeptMachine(m.ctx, types.KeptMachine{Name: name, OwnerSubject: owner, RunnerID: m.rn.ID, Base: "base-1",
		BasePreparedAt: time.Now().Add(-time.Hour).UTC(), RunID: &run.ID, ExpiresAt: time.Now().Add(30 * 24 * time.Hour).UTC()}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if km, err = m.st.BeginKeptMachineUse(m.ctx, km.ID, owner, run.ID); err != nil {
		t.Fatal(err)
	}
	km, err = m.st.RecordKeptMachineStop(m.ctx, store.KeptMachineStop{ID: km.ID, RunnerID: m.rn.ID, RunID: run.ID, Scrubbed: true,
		DiskBytes: 1 << 30, ExpiresAt: time.Now().Add(30 * 24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return km
}

// diskDrive is a disk drive of the runner's owner kept on the runner.
func (m *macHolder) diskDrive(t *testing.T, name string) types.UserDrive {
	t.Helper()
	d, err := m.st.CreateMemberDrive(m.ctx, types.UserDrive{Name: name, Backend: types.DriveBackendMacDisk,
		OwnerSubject: types.CanonicalUserSubject(m.rn.Owner), CreatedBy: m.rn.Owner, HomeRunnerID: &m.rn.ID}, 10)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// owedErase is an ended run of the runner's whose runner holds a resident value to erase: the obligation is open and due.
func (m *macHolder) owedErase(t *testing.T, end types.RunState) types.AgentRun {
	t.Helper()
	run := m.localRun(t, 0)
	holder, now := uuid.New(), time.Now()
	if err := m.st.BeginResidentDelivery(m.ctx, run.ID, m.rn.ID, holder, now, now.Add(time.Minute), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := m.st.EndResidentDelivery(m.ctx, run.ID, holder); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.st.UpdateRunStateIf(m.ctx, run.ID, types.RunStarting, end); err != nil || !ok {
		t.Fatalf("end the run: %v %v", ok, err)
	}
	run.State = end
	return run
}

func (m *macHolder) deleteMachineOn(b *Server, id uuid.UUID) *httptest.ResponseRecorder {
	return memberCall(personCtx(m.rn.Owner), b.handleDeleteMyMachine, http.MethodDelete, "/api/v1/me/machines/"+id.String(), "",
		map[string]string{"id": id.String()})
}

func (m *macHolder) deleteDriveOn(b *Server, id uuid.UUID) *httptest.ResponseRecorder {
	return memberCall(personCtx(m.rn.Owner), b.handleDeleteMyDrive, http.MethodDelete, "/api/v1/me/drives/"+id.String(), "",
		map[string]string{"id": id.String()})
}

// A person's delete of a kept machine, asked of a replica that does not hold its Mac's session, reaches the Mac through
// the holder, and the audit row names the Mac's outcome, not a deferral.
func TestKeptMachineDeleteFromNonHolderReachesMac_PG(t *testing.T) {
	f := newMacHolder(t, false)
	b := f.otherReplica(t)
	km := f.keptMachine(t, "dev")
	if w := f.deleteMachineOn(b, km.ID); w.Code != http.StatusNoContent {
		t.Fatalf("delete on the other replica: %d %s, want 204", w.Code, w.Body.String())
	}
	kept, _, _, _ := f.calls.snapshot()
	if len(kept) != 1 || kept[0].ID != km.ID.String() || kept[0].Op != runnerwire.KeptMachineOpDelete {
		t.Fatalf("the Mac saw %+v, want one delete of %s", kept, km.ID)
	}
	if _, err := f.st.GetKeptMachine(f.ctx, km.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the machine is still recorded: %v", err)
	}
	var last map[string]any
	for _, ev := range b.cfg.Audit.(*syncAudit).snapshot() {
		if ev.Action != "machine.delete" || ev.Target != km.ID.String() {
			continue
		}
		last = map[string]any{}
		if err := json.Unmarshal(ev.Data, &last); err != nil {
			t.Fatal(err)
		}
		last["_outcome"] = ev.Outcome
	}
	if last == nil || last["outcome"] != runnerwire.KeptMachineDeleted || last["_outcome"] != "success" {
		t.Fatalf("machine.delete = %v, want the Mac's outcome %s", last, runnerwire.KeptMachineDeleted)
	}
}

// A person's delete of a Mac disk drive on a replica that does not hold the Mac's session reaches the Mac, rather than
// answering 202 member_drive_delete_deferred.
func TestMacDiskDeleteFromNonHolderReachesMac_PG(t *testing.T) {
	f := newMacHolder(t, false)
	b := f.otherReplica(t)
	d := f.diskDrive(t, "Notes")
	if w := f.deleteDriveOn(b, d.ID); w.Code != http.StatusNoContent {
		t.Fatalf("delete on the other replica: %d %s, want 204", w.Code, w.Body.String())
	}
	_, reclaimed, _, _ := f.calls.snapshot()
	if len(reclaimed) != 1 || reclaimed[0].DriveID != d.ID {
		t.Fatalf("the Mac saw %+v, want one reclaim of %s", reclaimed, d.ID)
	}
	if _, err := f.st.GetMemberDriveOf(f.ctx, d.OwnerSubject, d.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the drive is still recorded: %v", err)
	}
}

// With the runner offline on every replica and no fresh holder row, both deletes still answer that they wait for the Mac,
// and the Mac is asked nothing.
func TestMacDeletesDeferredWhenRunnerOfflineEverywhere_PG(t *testing.T) {
	f := newMacHolder(t, false)
	b := f.otherReplica(t)
	km, d := f.keptMachine(t, "dev"), f.diskDrive(t, "Notes")
	f.disconnect()
	peerWithin(t, endedOfflineWithin, "the other replica reads the runner offline after its session ended", func() bool { return !b.RunnerOnline(f.rn.ID) })

	if w := f.deleteMachineOn(b, km.ID); w.Code != http.StatusAccepted {
		t.Fatalf("kept machine delete with the Mac offline: %d %s, want 202", w.Code, w.Body.String())
	}
	w := f.deleteDriveOn(b, d.ID)
	var res client.MyDriveDeleteResult
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Reason != reasonMemberDriveDeleteDeferred {
		t.Fatalf("disk drive delete with the Mac offline: %d %s, want 202 %s", w.Code, w.Body.String(), reasonMemberDriveDeleteDeferred)
	}
	kept, reclaimed, erased, pushed := f.calls.snapshot()
	if len(kept)+len(reclaimed)+len(erased)+pushed != 0 {
		t.Fatalf("the Mac was asked %+v %+v %+v %d times while offline", kept, reclaimed, erased, pushed)
	}
}

// A run that ends on a replica that does not hold its runner's session has the runner erase its resident values at once:
// no watcher pass runs on either replica.
func TestRunEndOnNonHolderErasesResidentAtOnce_PG(t *testing.T) {
	f := newMacHolder(t, false)
	b := f.otherReplica(t)
	run := f.owedErase(t, types.RunKilled)
	b.killTeardownTail(f.ctx, run, types.ActorHuman, run.CreatedBy, nil, false)
	peerWithin(t, 5*time.Second, "the runner is asked to erase the killed run's resident values", func() bool {
		_, _, erased, _ := f.calls.snapshot()
		return len(erased) == 1 && erased[0] == run.ID
	})
	b.WaitBackground()
	var erasedAt *time.Time
	if err := f.st.Pool.QueryRow(f.ctx, `SELECT erased_at FROM runner_resident_runs WHERE run_id = $1`, run.ID).Scan(&erasedAt); err != nil || erasedAt == nil {
		t.Fatalf("the obligation is not closed: erased_at %v, %v", erasedAt, err)
	}
}

// Every sweep stays on the replica that holds the runner's session: on another replica each adds no call to the runner and
// leaves its work, and the same work done on the holder does reach the runner, so the check cannot pass for want of work.
// A due retirement is seeded last: the other replica's producer queues nothing for it, and the holder's queues its kill.
func TestNonHolderSweepsSendNothingForRunnerHeldElsewhere_PG(t *testing.T) {
	f := newMacHolder(t, true)
	b := f.otherReplica(t)
	run := f.owedErase(t, types.RunCompleted)
	km := f.keptMachine(t, "dev")
	if _, err := f.st.BeginKeptMachineDelete(f.ctx, "", km.ID, keptMachineByOwner); err != nil {
		t.Fatal(err)
	}
	d := f.diskDrive(t, "Notes")
	if _, _, err := f.st.BeginMemberDriveDelete(f.ctx, types.CanonicalUserSubject(f.rn.Owner), d.ID); err != nil {
		t.Fatal(err)
	}
	// Both tombstones are old enough for a sweep to take them over.
	if _, err := f.st.Pool.Exec(f.ctx, `UPDATE kept_machines SET delete_started_at = delete_started_at - interval '5 minutes' WHERE id = $1`, km.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool.Exec(f.ctx, `UPDATE user_drives SET delete_started_at = delete_started_at - interval '5 minutes' WHERE id = $1`, d.ID); err != nil {
		t.Fatal(err)
	}

	for name, sweep := range map[string]func(context.Context) error{
		"sweepResidentErase":       b.sweepResidentErase,
		"finishMacDiskDeletes":     b.finishMacDiskDeletes,
		"sweepKeptMachines":        b.sweepKeptMachines,
		"sweepWorkloadStatuses":    b.sweepWorkloadStatuses,
		"produceRunnerRetirements": b.produceRunnerRetirements,
	} {
		if err := sweep(f.ctx); err != nil {
			t.Errorf("%s on the other replica: %v", name, err)
		}
	}
	kept, reclaimed, erased, pushed := f.calls.snapshot()
	if len(kept)+len(reclaimed)+len(erased)+pushed != 0 {
		t.Fatalf("the other replica's sweeps reached the runner: %+v %+v %+v %d", kept, reclaimed, erased, pushed)
	}

	if err := f.srv.sweepResidentErase(f.ctx); err != nil { // it also runs the disk drive and kept machine sweeps
		t.Fatalf("sweepResidentErase on the holder: %v", err)
	}
	kept, reclaimed, erased, _ = f.calls.snapshot()
	if len(erased) != 1 || erased[0] != run.ID || len(kept) != 1 || kept[0].ID != km.ID.String() || len(reclaimed) != 1 || reclaimed[0].DriveID != d.ID {
		t.Fatalf("the holder's sweep reached the runner with erase %v, kept machine %+v, drive %+v; want one of each", erased, kept, reclaimed)
	}

	// A completed run on the runner with its watermark and spool cursor: its retirement owes a kill.
	f.sub.goneIsStopped.Store(true)
	ret := f.localRun(t, 0)
	f.srv.recordRunnerOutputWatermark(f.ctx, ret, false)
	f.placed(t, &ret)
	f.running(t, &ret, nil)
	if _, err := f.st.Pool.Exec(f.ctx, `INSERT INTO runner_spool_cursors (run_id, runner_id, spool_id, last_seq, recent_hashes)
		VALUES ($1, $2, $3, 0, '{}')`, ret.ID, f.rn.ID, uuid.New()); err != nil {
		t.Fatal(err)
	}
	f.complete(t, ret)
	const queuedKill = `SELECT count(*) FROM runner_pending_actions WHERE run_id = $1 AND kind = 'kill' AND applied_at IS NULL`
	if err := b.produceRunnerRetirements(f.ctx); err != nil {
		t.Fatalf("produceRunnerRetirements on the other replica: %v", err)
	}
	var n int
	if err := f.st.Pool.QueryRow(f.ctx, queuedKill, ret.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the other replica queued %d kills for the due retirement (%v), want none", n, err)
	}
	f.produce(t)
	f.waitRow(t, "the holder's queued kill", queuedKill, ret.ID, 1)
}
