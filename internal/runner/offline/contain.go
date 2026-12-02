// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// The local containment latch (wardyn-runnerd contain). The command writes a request into the inbox, a directory in
// the private offline state directory; the running manager latches each named run (or every run) on its next tick, or
// in New when serve was down, saves the latch durably, records the request's receipt work as <id>.applied (the fixed
// set of runs it targets) and only then removes the request; the receipt is written after the next CheckLapses, and
// the applied record is removed once it is. A latched run's proxy is stopped
// by CheckLapses like any contained run, every later lease for it is dropped, and the organisation learns of it from
// the next fresh session's STATE page. Nothing clears a latch but the run's retirement.
const (
	containInbox     = "contain"
	containReqSuffix = ".req"
	containDone      = ".done"
	// containApplied ends a request's durable receipt work: what it targeted, kept until its receipt is written, so a
	// restart between the latch and the receipt still answers the request.
	containApplied = ".applied"
	// containReceiptKeep is how long an unread receipt stays: a contain that found no serve never reads its own.
	containReceiptKeep = time.Hour
	containReqLimit    = 1 << 20
	// appliedLimit bounds an applied record: its runs come from one request or the runner's own state.
	appliedLimit = stateLimit
	// containTmp ends a request or receipt still being written; containTmpKeep is how long one may sit unrenamed.
	containTmp     = ".tmp"
	containTmpKeep = time.Minute
)

// The receipt outcomes besides an error's text.
const (
	containStopped = "stopped"
	containPending = "pending"
	containUnknown = "unknown"
	containNoProxy = "no_proxy"
	containRetired = "retired"
)

// containRequest is one request file, as wardyn-runnerd contain writes it.
type containRequest struct {
	Runs        []uuid.UUID `json:"runs,omitempty"`
	All         bool        `json:"all,omitempty"`
	RequestedAt time.Time   `json:"requested_at"`
	UID         int         `json:"uid"`
}

// appliedRequest is one <id>.applied record: the runs a request targets, those this runner did not hold, or why it
// was refused.
type appliedRequest struct {
	Runs    []uuid.UUID `json:"runs,omitempty"`
	Unknown []uuid.UUID `json:"unknown,omitempty"`
	Error   string      `json:"error,omitempty"`
}

// containReceipt is one request's answer: each targeted run's outcome, or why the request could not be read.
type containReceipt struct {
	Runs  map[uuid.UUID]string `json:"runs,omitempty"`
	Error string               `json:"error,omitempty"`
}

// latchState is the manager's latch bookkeeping, guarded by m.mu.
type latchState struct {
	// onLatch is told, outside m.mu, each time a pass latched a run, online or not: serve passes the connection's
	// RequireFresh, which only marks the next session fresh, so its STATE page carries the latch before READY (a
	// resume after a link blip would send none).
	onLatch func()
	// notify is a latch the connection has not yet been told of. It is cleared only once the latch is saved and
	// onLatch is called, so a failed save or a pass with no onLatch yet keeps it for the next pass.
	notify bool
	// waits are this pass's applied requests, read back from their .applied records: their receipts are written after
	// this pass's CheckLapses.
	waits []containWait
	// leaseLogged is each latched run whose dropped lease was logged.
	leaseLogged map[uuid.UUID]bool
}

type containWait struct {
	id      uuid.UUID
	runs    []uuid.UUID
	unknown map[uuid.UUID]bool
	err     string
}

// SetOnLatch sets the callback a pass that latched a run calls (once per pass, outside m.mu).
func (m *Manager) SetOnLatch(f func()) {
	m.mu.Lock()
	m.latch.onLatch = f
	m.mu.Unlock()
}

// lockWindow bounds how long flockExclusive waits on a lock another process holds.
const lockWindow = 2 * time.Second

// flockExclusive takes the lifecycle lock without blocking, retrying for lockWindow. Contain's probe holds a shared lock
// for two system calls, so a start that finds the lock held must wait it out however many probes land in a row; a
// running serve holds it for its life, so a second serve is still refused, once the window ends.
func flockExclusive(f *os.File) error {
	deadline := time.Now().Add(lockWindow)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil || !errors.Is(err, unix.EWOULDBLOCK) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// dropLatchedLease reports whether l is for a latched run, logging its first dropped lease. The caller holds m.mu.
func (m *Manager) dropLatchedLease(ctx context.Context, l runnerwire.Lease) bool {
	if m.state.Runs[l.RunID].LocalContain == nil {
		return false
	}
	if !m.latch.leaseLogged[l.RunID] {
		if m.latch.leaseLogged == nil {
			m.latch.leaseLogged = map[uuid.UUID]bool{}
		}
		m.latch.leaseLogged[l.RunID] = true
		slog.WarnContext(ctx, "runner drops leases for a run a local operator contained", "run_id", l.RunID)
	}
	return true
}

// applyContainRequests latches the runs each inbox request names, saves the latch, records the request's receipt
// work durably, then deletes the request; its receipt waits for the next CheckLapses. A request that cannot be read
// is refused, logged and answered with why. A pass also tells the connection of any latch not yet told.
func (m *Manager) applyContainRequests(ctx context.Context) {
	reqs, applied := m.readContainInbox(ctx)
	m.mu.Lock()
	var fresh []containWait
	for _, q := range reqs {
		w := containWait{id: q.id, err: q.err, unknown: map[uuid.UUID]bool{}}
		if q.err == "" {
			var got bool
			w.runs, got = m.latchRuns(q.req, w.unknown)
			m.latch.notify = m.latch.notify || got
		}
		fresh = append(fresh, w)
	}
	var err error
	if len(fresh) > 0 || m.latch.notify {
		err = m.ensureDurable()
	}
	var cb func()
	if err == nil && m.latch.notify && m.latch.onLatch != nil {
		cb, m.latch.notify = m.latch.onLatch, false
	}
	m.latch.waits = applied
	m.mu.Unlock()
	if err != nil {
		// The latch stays in memory, so CheckLapses still stops the proxies; the requests and the notification stay
		// for the next pass.
		slog.ErrorContext(ctx, "runner could not save a local containment; it retries next tick", "err", err)
		return
	}
	for _, w := range fresh {
		if err := m.writeApplied(w); err != nil {
			// The request stays and is applied again next pass; its latch is already saved.
			slog.WarnContext(ctx, "runner could not record an applied containment request; it retries next tick", "request", w.id, "err", err)
			continue
		}
		if err := m.root.Remove(containInbox + "/" + w.id.String() + containReqSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.WarnContext(ctx, "runner could not remove an applied containment request", "request", w.id, "err", err)
		}
		m.mu.Lock()
		m.latch.waits = append(m.latch.waits, w)
		m.mu.Unlock()
	}
	if cb != nil {
		cb()
	}
}

// writeApplied writes w's receipt work as <id>.applied: under a temporary name, synced, renamed into place, and the
// inbox synced, so the request it replaces is removed only once the record is durable.
func (m *Manager) writeApplied(w containWait) error {
	rec := appliedRequest{Runs: w.runs, Error: w.err}
	for _, id := range w.runs {
		if w.unknown[id] {
			rec.Unknown = append(rec.Unknown, id)
		}
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	name := containInbox + "/" + w.id.String() + containApplied
	if err := m.writeInboxFile(name, b); err != nil {
		return err
	}
	dir, err := m.root.Open(containInbox)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// latchRuns sets the latch on each run req names (every non-retired run for all) that has none, and answers the runs
// it targets and whether it latched one; a named run this runner does not hold goes into unknown. The caller holds
// m.mu.
func (m *Manager) latchRuns(req containRequest, unknown map[uuid.UUID]bool) (ids []uuid.UUID, latched bool) {
	scope := "run"
	ids = req.Runs
	if req.All {
		scope, ids = "all", nil
		for _, id := range m.runIDs() {
			if !m.state.Runs[id].Retired {
				ids = append(ids, id)
			}
		}
	}
	for _, id := range ids {
		r, ok := m.state.Runs[id]
		if !ok {
			unknown[id] = true
			continue
		}
		if r.LocalContain != nil || r.Retired {
			continue
		}
		r.LocalContain = &runnerwire.LocalContain{At: req.RequestedAt.UTC(), Scope: scope, UID: req.UID}
		m.state.Runs[id] = r
		m.dirty = true
		latched = true
	}
	return ids, latched
}

type inboxRequest struct {
	id  uuid.UUID
	req containRequest
	err string
}

// readContainInbox reads every request and every applied record in the inbox through the offline root. The inbox must
// be a private directory, and each file a regular 0600 file named <uuid>.req or <uuid>.applied, never a symlink;
// anything else is refused and logged, and a refused request named <uuid>.req is answered with why and removed. A
// request whose applied record exists was applied already: it is removed, not applied again.
func (m *Manager) readContainInbox(ctx context.Context) ([]inboxRequest, []containWait) {
	st, err := m.root.Lstat(containInbox)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err == nil && (!st.IsDir() || st.Mode()&os.ModeSymlink != 0 || st.Mode().Perm()&0077 != 0) {
		err = errors.New("it is not a private directory")
	}
	if err != nil {
		m.logRetry(ctx, slog.LevelError, "runner refuses its containment inbox", err)
		return nil, nil
	}
	dir, err := m.root.Open(containInbox)
	if err != nil {
		m.logRetry(ctx, slog.LevelError, "runner could not read its containment inbox", err)
		return nil, nil
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		m.logRetry(ctx, slog.LevelError, "runner could not read its containment inbox", err)
		return nil, nil
	}
	var out []inboxRequest
	var applied []containWait
	done := map[uuid.UUID]bool{}
	for _, name := range names {
		if base, ok := strings.CutSuffix(name, containApplied); ok {
			if id, perr := uuid.Parse(base); perr == nil && id.String() == base {
				applied = append(applied, m.readApplied(ctx, id, name))
				done[id] = true
			}
			continue
		}
	}
	for _, name := range names {
		if base, ok := strings.CutSuffix(name, containDone); ok {
			m.pruneReceipt(base, name)
			continue
		}
		if strings.HasSuffix(name, containTmp) {
			m.pruneTmp(name)
			continue
		}
		base, ok := strings.CutSuffix(name, containReqSuffix)
		id, perr := uuid.Parse(base)
		if !ok || perr != nil || id.String() != base {
			continue // a request still being written (contain renames it into place), or not one of ours
		}
		if done[id] {
			// Its receipt work was recorded before a restart or a failed remove ended the last pass.
			_ = m.root.Remove(containInbox + "/" + name)
			continue
		}
		q := inboxRequest{id: id}
		if q.req, err = m.readContainRequest(name); err != nil {
			slog.ErrorContext(ctx, "runner refuses a containment request", "request", id, "err", err)
			q.err = "refused: " + err.Error()
		}
		out = append(out, q)
	}
	return out, applied
}

// readApplied reads one applied record back as the receipt work it holds; one that cannot be read is answered with
// why.
func (m *Manager) readApplied(ctx context.Context, id uuid.UUID, name string) containWait {
	w := containWait{id: id, unknown: map[uuid.UUID]bool{}}
	var rec appliedRequest
	f, err := m.openInboxFile(name)
	if err == nil {
		err = json.NewDecoder(io.LimitReader(f, appliedLimit)).Decode(&rec)
		f.Close()
	}
	if err != nil {
		slog.ErrorContext(ctx, "runner could not read an applied containment request", "request", id, "err", err)
		w.err = "the applied request could not be read: " + err.Error()
		return w
	}
	w.runs, w.err = rec.Runs, rec.Error
	for _, u := range rec.Unknown {
		w.unknown[u] = true
	}
	return w
}

func (m *Manager) readContainRequest(name string) (containRequest, error) {
	var req containRequest
	f, err := m.openInboxFile(name)
	if err != nil {
		return req, err
	}
	defer f.Close()
	if err := json.NewDecoder(io.LimitReader(f, containReqLimit)).Decode(&req); err != nil {
		return req, errors.New("the request is not valid JSON")
	}
	if req.All == (len(req.Runs) > 0) {
		return req, errors.New("the request names neither runs nor all, or both")
	}
	return req, nil
}

// openInboxFile opens an inbox file that must be a regular 0600 file, never a symlink.
func (m *Manager) openInboxFile(name string) (*os.File, error) {
	path := containInbox + "/" + name
	link, err := m.root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if link.Mode()&os.ModeSymlink != 0 || !link.Mode().IsRegular() || link.Mode().Perm() != 0600 {
		return nil, errors.New("the request is not a regular 0600 file")
	}
	f, err := m.root.Open(path)
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err != nil || !os.SameFile(st, link) {
		f.Close()
		return nil, errors.New("the request changed while it was read")
	}
	return f, nil
}

// pruneTmp removes a request or receipt left half-written (its writer died before the rename) once it is
// containTmpKeep old.
func (m *Manager) pruneTmp(name string) {
	if st, err := m.root.Lstat(containInbox + "/" + name); err == nil && !st.IsDir() && m.since(st.ModTime()) > containTmpKeep {
		_ = m.root.Remove(containInbox + "/" + name)
	}
}

// pruneReceipt removes a receipt nobody read within containReceiptKeep.
func (m *Manager) pruneReceipt(base, name string) {
	if _, err := uuid.Parse(base); err != nil {
		return
	}
	if st, err := m.root.Lstat(containInbox + "/" + name); err == nil && m.since(st.ModTime()) > containReceiptKeep {
		_ = m.root.Remove(containInbox + "/" + name)
	}
}

// writeContainReceipts answers each applied request with each run's outcome after lapses, the CheckLapses result of
// this tick: stopped once the proxy's stop is confirmed, pending while the run is held containment-pending, or the
// containment error. A written receipt removes its applied record; one that cannot be written keeps it, so the
// receipt is retried next tick, across a restart too.
func (m *Manager) writeContainReceipts(lapses error) {
	m.mu.Lock()
	waits := m.latch.waits
	m.latch.waits = nil
	receipts := make([]containReceipt, len(waits))
	for i, w := range waits {
		receipts[i] = containReceipt{Error: w.err}
		if w.err != "" {
			continue
		}
		receipts[i].Runs = map[uuid.UUID]string{}
		for _, id := range w.runs {
			receipts[i].Runs[id] = m.containOutcome(id, w.unknown[id], lapses)
		}
	}
	m.mu.Unlock()
	for i, w := range waits {
		if err := m.writeReceipt(w.id, receipts[i]); err != nil {
			slog.Warn("runner could not write a containment receipt; it retries next tick", "request", w.id, "err", err)
			continue
		}
		if err := m.root.Remove(containInbox + "/" + w.id.String() + containApplied); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("runner could not remove an answered containment request", "request", w.id, "err", err)
		}
	}
}

// containOutcome is one run's receipt outcome. The caller holds m.mu.
func (m *Manager) containOutcome(id uuid.UUID, unknown bool, lapses error) string {
	r := m.state.Runs[id]
	switch {
	case unknown:
		return containUnknown
	case r.ProxyStoppedAt != nil:
		return containStopped
	case r.ContainmentPending != nil:
		return containPending
	case r.Retired:
		return containRetired
	case r.Ref == "":
		return containNoProxy
	}
	var failed errContain
	for _, e := range joinedErrors(lapses) {
		if errors.As(e, &failed) && failed.run == id {
			return failed.err.Error()
		}
	}
	return "the proxy is not yet confirmed stopped"
}

func (m *Manager) writeReceipt(id uuid.UUID, rc containReceipt) error {
	b, err := json.Marshal(rc)
	if err != nil {
		return err
	}
	return m.writeInboxFile(containInbox+"/"+id.String()+containDone, b)
}

// writeInboxFile writes b to name as a private file: under name.tmp, synced, then renamed into place.
func (m *Manager) writeInboxFile(name string, b []byte) error {
	tmp := name + containTmp
	_ = m.root.Remove(tmp)
	f, err := m.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return err
	}
	return m.root.Rename(tmp, name)
}
