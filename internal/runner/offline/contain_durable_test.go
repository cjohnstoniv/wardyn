// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func inboxPath(m *Manager, id uuid.UUID, suffix string) string {
	return filepath.Join(m.dir, "offline", containInbox, id.String()+suffix)
}

func exists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// A latch whose first save fails still tells the connection once it is saved: the retry finds the run latched
// already, and the notification must not depend on that pass latching it again.
func TestContain_FailedSaveKeepsTheNotification(t *testing.T) {
	m, _, _, org := managerFixture(t)
	id := createLocal(t, m, org)
	notified := 0
	m.SetOnLatch(func() { notified++ })
	// A non-empty state.tmp directory makes every save fail at its first step, whoever runs the test.
	blocker := filepath.Join(m.dir, "offline", "state.tmp")
	if err := os.MkdirAll(filepath.Join(blocker, "keep"), 0700); err != nil {
		t.Fatal(err)
	}
	rid := putContainRequest(t, m, containRequest{Runs: []uuid.UUID{id}, RequestedAt: time.Now().UTC(), UID: 501})
	_ = containTick(t, m)
	if m.state.Runs[id].LocalContain == nil {
		t.Fatal("a failed save dropped the in-memory latch")
	}
	if notified != 0 {
		t.Fatalf("the connection was told %d times of a latch not yet saved", notified)
	}
	if !exists(t, inboxPath(m, rid, containReqSuffix)) || !exists(t, inboxPath(m, rid, containApplied)) || exists(t, inboxPath(m, rid, containDone)) {
		t.Fatal("a request whose latch was not saved left the inbox, lost its record or was answered")
	}
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	_ = containTick(t, m)
	if notified != 1 {
		t.Fatalf("after the save succeeded the connection was told %d times, want 1", notified)
	}
	if rc := readReceipt(t, m, rid); rc.Runs[id] == "" {
		t.Fatalf("receipt = %+v, want the run's outcome", rc)
	}
	if exists(t, inboxPath(m, rid, containReqSuffix)) || exists(t, inboxPath(m, rid, containApplied)) {
		t.Fatal("an answered request left its request or applied record behind")
	}
	_ = containTick(t, m)
	if notified != 1 {
		t.Fatalf("a pass with nothing new told the connection again (%d)", notified)
	}
}

// A restart between applying a request and writing its receipt still answers it, for the runs it targeted when it
// was applied: a run created afterwards is not added to an --all request's receipt.
func TestContain_RestartBetweenApplyAndReceipt(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	id := createLocal(t, m, org)
	rid := putContainRequest(t, m, containRequest{All: true, RequestedAt: time.Now().UTC(), UID: 501})
	m.applyContainRequests(t.Context())
	if exists(t, inboxPath(m, rid, containReqSuffix)) || !exists(t, inboxPath(m, rid, containApplied)) {
		t.Fatal("an applied request was not replaced by its applied record")
	}
	later := createLocal(t, m, org)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(m.dir, m.runnerID, sub, uuid.UUID.String, noOutput, noErase)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if exists(t, inboxPath(reopened, rid, containDone)) {
		t.Fatal("a receipt was written before the restarted manager's first CheckLapses")
	}
	_ = containTick(t, reopened)
	rc := readReceipt(t, reopened, rid)
	if _, ok := rc.Runs[id]; !ok || len(rc.Runs) != 1 {
		t.Fatalf("receipt after a restart = %+v, want only the run targeted when applied (%s, not %s)", rc.Runs, id, later)
	}
	if exists(t, inboxPath(reopened, rid, containApplied)) {
		t.Fatal("an answered request kept its applied record")
	}
	if reopened.state.Runs[later].LocalContain != nil {
		t.Fatal("an --all request applied before a run existed latched it after a restart")
	}
}

// A request left beside its applied record (the remove after the record was lost) is not applied twice.
func TestContain_RequestBesideItsAppliedRecordIsDropped(t *testing.T) {
	m, _, _, org := managerFixture(t)
	id := createLocal(t, m, org)
	rid := putContainRequest(t, m, containRequest{Runs: []uuid.UUID{id}, RequestedAt: time.Now().UTC(), UID: 501})
	m.applyContainRequests(t.Context())
	b, err := os.ReadFile(inboxPath(m, rid, containApplied))
	if err != nil {
		t.Fatal(err)
	}
	other := createLocal(t, m, org)
	if err := os.WriteFile(inboxPath(m, rid, containReqSuffix), []byte(`{"runs":["`+other.String()+`"],"requested_at":"2026-01-01T00:00:00Z"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_ = containTick(t, m)
	if m.state.Runs[other].LocalContain != nil {
		t.Fatal("a request whose applied record existed was applied again")
	}
	if exists(t, inboxPath(m, rid, containReqSuffix)) {
		t.Fatal("the duplicate request stayed")
	}
	if rc := readReceipt(t, m, rid); len(rc.Runs) != 1 || rc.Runs[id] == "" {
		t.Fatalf("receipt = %+v from record %s, want the applied run only", rc, b)
	}
}

// A request whose record cannot be written latches nothing yet, and keeps the targets it resolved: once the record
// is written, an --all request latches and answers for the runs that existed when it was first read, not a run
// created while the write failed, through a pass whose inbox scan failed too.
func TestContain_FailedRecordKeepsItsTargets(t *testing.T) {
	m, _, _, org := managerFixture(t)
	id := createLocal(t, m, org)
	rid := putContainRequest(t, m, containRequest{All: true, RequestedAt: time.Now().UTC(), UID: 501})
	// A non-empty directory where the record's temporary file goes makes every write of it fail.
	blocker := inboxPath(m, rid, containApplied+containTmp)
	if err := os.MkdirAll(filepath.Join(blocker, "keep"), 0700); err != nil {
		t.Fatal(err)
	}
	_ = containTick(t, m)
	if m.state.Runs[id].LocalContain != nil {
		t.Fatal("a request whose targets were not recorded latched a run")
	}
	if !exists(t, inboxPath(m, rid, containReqSuffix)) || exists(t, inboxPath(m, rid, containApplied)) || exists(t, inboxPath(m, rid, containDone)) {
		t.Fatal("a request whose record failed left the inbox, or was recorded or answered")
	}
	later := createLocal(t, m, org)
	// An inbox open to others is refused: that pass lists nothing.
	inbox := filepath.Dir(blocker)
	if err := os.Chmod(inbox, 0750); err != nil {
		t.Fatal(err)
	}
	_ = containTick(t, m)
	if err := os.Chmod(inbox, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	_ = containTick(t, m)
	if m.state.Runs[id].LocalContain == nil || m.state.Runs[later].LocalContain != nil {
		t.Fatalf("latches: first %v, later %v; want only the run that existed when the request was read",
			m.state.Runs[id].LocalContain, m.state.Runs[later].LocalContain)
	}
	if rc := readReceipt(t, m, rid); len(rc.Runs) != 1 || rc.Runs[id] == "" {
		t.Fatalf("receipt = %+v, want the first run only", rc.Runs)
	}
}

// putApplied writes rid's record as a manager that stopped right after recording it would have left it.
func putApplied(t *testing.T, m *Manager, rid uuid.UUID, rec appliedRequest) {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inboxPath(m, rid, containApplied), b, 0600); err != nil {
		t.Fatal(err)
	}
}

// A manager that stopped after recording an --all request's targets but before saving its latch latches those runs
// when it starts again, not a run created since, removes the request, and answers for them.
func TestContain_RestartBetweenRecordAndLatch(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	id := createLocal(t, m, org)
	at := time.Now().UTC().Truncate(time.Second)
	rid := putContainRequest(t, m, containRequest{All: true, RequestedAt: at, UID: 501})
	putApplied(t, m, rid, appliedRequest{Runs: []uuid.UUID{id}, Scope: "all", At: at, UID: 501})
	later := createLocal(t, m, org)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(m.dir, m.runnerID, sub, uuid.UUID.String, noOutput, noErase)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got := reopened.state.Runs[id].LocalContain
	if got == nil || !got.At.Equal(at) || got.Scope != "all" || got.UID != 501 || reopened.state.Runs[later].LocalContain != nil {
		t.Fatalf("after the restart: first %+v, later %+v; want only the recorded run latched as recorded", got, reopened.state.Runs[later].LocalContain)
	}
	if exists(t, inboxPath(reopened, rid, containReqSuffix)) {
		t.Fatal("the request stayed after its recorded latch was saved")
	}
	_ = containTick(t, reopened)
	if rc := readReceipt(t, reopened, rid); len(rc.Runs) != 1 || rc.Runs[id] == "" {
		t.Fatalf("receipt = %+v, want the recorded run only", rc.Runs)
	}
	if exists(t, inboxPath(reopened, rid, containApplied)) {
		t.Fatal("an answered request kept its record")
	}
}

// A request file that cannot be removed keeps its record, even after its receipt is written, so it is never read
// as a new request; once it is gone the record goes too.
func TestContain_RecordStaysWhileTheRequestDoes(t *testing.T) {
	m, _, _, org := managerFixture(t)
	id := createLocal(t, m, org)
	other := createLocal(t, m, org)
	rid := putContainRequest(t, m, containRequest{Runs: []uuid.UUID{id}, RequestedAt: time.Now().UTC(), UID: 501})
	putApplied(t, m, rid, appliedRequest{Runs: []uuid.UUID{id}, Scope: "run", At: time.Now().UTC(), UID: 501})
	// A non-empty directory in the request's place cannot be removed.
	req := inboxPath(m, rid, containReqSuffix)
	if err := os.Remove(req); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(req, "keep"), 0700); err != nil {
		t.Fatal(err)
	}
	_ = containTick(t, m)
	if m.state.Runs[id].LocalContain == nil || m.state.Runs[other].LocalContain != nil {
		t.Fatal("the recorded latch was not applied, or another run was latched")
	}
	if !exists(t, inboxPath(m, rid, containDone)) || !exists(t, inboxPath(m, rid, containApplied)) {
		t.Fatal("want the receipt written and the record kept while the request stays")
	}
	if err := os.RemoveAll(req); err != nil {
		t.Fatal(err)
	}
	_ = containTick(t, m)
	if exists(t, inboxPath(m, rid, containApplied)) {
		t.Fatal("the record outlived its request and its receipt")
	}
}
