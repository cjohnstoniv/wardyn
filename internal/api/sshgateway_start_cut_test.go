// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// cutsAtTheStartLock is a Locker whose wait for one run's start lock first runs cut, which ends the waiting
// context, and then answers as a wait that context ended does, or with err when it is set (a wait that ended on
// its own bound as the context ended). Every other key is the wrapped Locker's.
type cutsAtTheStartLock struct {
	db.Locker
	key db.LockKey
	cut func()
	err error
}

func (l *cutsAtTheStartLock) Lock(ctx context.Context, k db.LockKey, wait time.Duration) (context.Context, func(), error) {
	if k != l.key {
		return l.Locker.Lock(ctx, k, wait)
	}
	l.cut()
	if l.err != nil {
		return nil, nil, l.err
	}
	<-ctx.Done()
	return nil, nil, ctx.Err()
}

// sshStartCutRig is a server whose SSH doors' start lock for run ends the door's context while it waits (cut), and
// whose audit refuses a row written on an ended context, as a store does.
func sshStartCutRig(t *testing.T, cut func()) (*Server, *sshTestRecorder, types.AgentRun, string) {
	t.Helper()
	st, run, principal := sshOwnedRunningRun(t)
	rec := &sshTestRecorder{}
	srv := New(Config{BaseCtx: testBaseCtx(t), Store: st, Runner: &sshFakeRunner{}, Audit: rec})
	srv.locks.override = &cutsAtTheStartLock{Locker: db.NewLocalLocker(), key: runStartKey(run.ID), cut: cut}
	return srv, rec, run, principal
}

// A start cut because the door's context ended (the client gone, the daemon stopping) still records its failure
// row on each of the three SSH doors, with the cut in it: the row is written on the context's values, not its end,
// under one audit row's bound. Catches: the row written on the ended channel context, which a store refuses.
func TestSSHGateway_AStartFailureRowLandsWhenTheClientIsGone(t *testing.T) {
	for _, c := range []struct {
		action string
		door   func(srv *Server, ctx context.Context, runID uuid.UUID, principal string)
	}{
		{"ssh.sftp.transfer", func(srv *Server, ctx context.Context, runID uuid.UUID, principal string) {
			srv.bridgeSSHSFTP(ctx, runID, principal, &stubChannel{})
		}},
		{"ssh.exec", func(srv *Server, ctx context.Context, runID uuid.UUID, principal string) {
			srv.bridgeSSHExec(ctx, runID, principal, &stubChannel{}, "true", nil)
		}},
		{"ssh.forward", func(srv *Server, ctx context.Context, runID uuid.UUID, principal string) {
			srv.handleSSHDirectTCPIP(ctx, runID, principal, &forwardOpen{extra: ssh.Marshal(sshDirectTCPIPMsg{DestHost: "127.0.0.1", DestPort: 9999})})
		}},
	} {
		t.Run(c.action, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			srv, rec, run, principal := sshStartCutRig(t, cancel)
			c.door(srv, ctx, run.ID, principal)
			ev := findAudit(rec.snapshot(), run.ID, c.action, "failure")
			if ev == nil {
				t.Fatalf("no %s failure row; events=%s", c.action, auditDump(rec.snapshot(), run.ID))
			}
			if d := sshAuditData(t, ev); d["error"] != lockUnavailableMsg {
				t.Errorf("row data = %v, want the cut start's error", d)
			}
		})
	}
}

// An sftp start its client's own channel close cuts is the client's end, as a close under the running sftp-server
// is (bridgeOutcome): a success that names no error. One the daemon's stop cuts (the connection's context ends
// first, and with it the channel's, under that context's cause) is a failure with the cut in it, and so is one the
// fence's own wait bound refuses as the client closes. Catches: the outcome read from the start's error alone,
// which is the same cut in the first two, and a fence refusal read as the close because the close came too.
func TestSSHGateway_AnSFTPStartItsClientsCloseCutIsNotAFailedTransfer(t *testing.T) {
	for _, c := range []struct {
		name     string
		shutdown bool
		timedOut bool
		outcome  string
	}{
		{"the client closed the channel", false, false, "success"},
		{"the daemon stopped", true, false, "failure"},
		{"the lock wait timed out as the client closed", false, true, "failure"},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn, stop := context.WithCancel(t.Context())
			defer stop()
			ch, closeCh := context.WithCancelCause(conn)
			defer closeCh(nil)
			srv, rec, run, principal := sshStartCutRig(t, func() {
				if c.shutdown {
					stop()
				}
				closeCh(errSSHChannelClosed) // the request stream ends either way, as handleSSHSessionChannel's does
			})
			if c.timedOut {
				srv.locks.override.(*cutsAtTheStartLock).err = db.ErrLockBusy
			}
			srv.bridgeSSHSFTP(ch, run.ID, principal, &stubChannel{})
			ev := findAudit(rec.snapshot(), run.ID, "ssh.sftp.transfer", c.outcome)
			if ev == nil {
				t.Fatalf("no ssh.sftp.transfer %s row; events=%s", c.outcome, auditDump(rec.snapshot(), run.ID))
			}
			want := any(nil)
			if c.outcome == "failure" {
				want = lockUnavailableMsg
			}
			if d := sshAuditData(t, ev); d["error"] != want {
				t.Errorf("row data = %v, want error %v", d, want)
			}
			n := 0
			for _, e := range rec.snapshot() {
				if e.Action == "ssh.sftp.transfer" {
					n++
				}
			}
			if n != 1 {
				t.Errorf("%d ssh.sftp.transfer rows, want one: %s", n, auditDump(rec.snapshot(), run.ID))
			}
		})
	}
}

// On Kubernetes an SSH exec into a task run whose agent has not started is refused with the sentence the command door
// uses, and the runner is not called; a started agent, an interactive run and another substrate take the command.
func TestSSHGateway_ExecWaitsForTheAgentToStartOnKubernetes(t *testing.T) {
	for _, c := range []struct {
		name    string
		target  string
		set     func(*types.AgentRun)
		refused bool
	}{
		{"kubernetes, its agent not started", "k8s", func(*types.AgentRun) {}, true},
		{"kubernetes, its agent started", "k8s", func(r *types.AgentRun) { r.AgentExecID = "wardyn-agent" }, false},
		{"kubernetes, an interactive run", "k8s", func(r *types.AgentRun) { r.Interactive = true }, false},
		{"docker, its agent not started", "docker", func(*types.AgentRun) {}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, run, principal := sshOwnedRunningRun(t)
			run.Task, run.Interactive, run.AgentExecID = "fix the failing test", false, ""
			c.set(&run)
			st.putRun(run)
			var execs int
			fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) {
				execs++
				return nil, errors.New("exec refused by the stub") // ends the command before any channel traffic
			}}
			srv := New(Config{BaseCtx: testBaseCtx(t), Store: st, Runner: fr, Audit: &sshTestRecorder{}, RunnerTarget: c.target})
			ch := &stubChannel{}
			srv.bridgeSSHExec(t.Context(), run.ID, principal, ch, "true", nil)
			got := strings.Contains(ch.stderr.String(), runExecAgentNotStartedMsg)
			if got != c.refused {
				t.Fatalf("stderr = %q, want the not-started sentence = %v", ch.stderr.String(), c.refused)
			}
			if want := map[bool]int{true: 0, false: 1}[c.refused]; execs != want {
				t.Errorf("the runner was called %d times, want %d", execs, want)
			}
		})
	}
}
