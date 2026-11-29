// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// syncHoldStore is an SSH run's store with the local-folder seed surface: the run's folder (nil for none), the outcome
// of its first sync, and readErr failing the read. A failed read still returns the folder, so a check that ignores the
// error sees a held run.
type syncHoldStore struct {
	*sshMemStore
	mu      sync.Mutex
	folder  *types.RunLocalFolder
	seed    store.LocalFolderSeed
	readErr error
	sets    int
}

func (s *syncHoldStore) RunLocalFolderSeed(context.Context, uuid.UUID) (*types.RunLocalFolder, store.LocalFolderSeed, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.folder, s.seed, s.readErr
}

func (s *syncHoldStore) SetRunLocalFolderSeed(_ context.Context, _ uuid.UUID, errText string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.folder == nil || s.seed.SeededAt != nil || s.seed.Error != "" {
		return false, nil
	}
	s.sets++
	if errText == "" {
		now := time.Now()
		s.seed.SeededAt = &now
	} else {
		s.seed.Error = errText
	}
	return true, nil
}

// newSyncHoldStore is a running run owned by its principal, held for the folder "my-app" at the default sync folder.
func newSyncHoldStore(t *testing.T) (*syncHoldStore, types.AgentRun, string) {
	t.Helper()
	st, run, principal := sshOwnedRunningRun(t)
	return &syncHoldStore{sshMemStore: st, folder: &types.RunLocalFolder{Name: "my-app", RemoteDir: sshSyncDefaultDir}}, run, principal
}

// syncNotMountedReason is execSFTPServer's reason for runner.ErrAgentDirNotMounted.
const syncNotMountedReason = "sftp unavailable: the folder is on no volume the agent's container will mount (on Kubernetes, the work folder of a run with a disk size, or a drive), so it would not reach the agent"

// A person's sync names its folder to the substrate (runner.ExecSpec.AgentDir) only while the run holds its agent for
// its local folder's first sync, so a Kubernetes sandbox can refuse a folder the agent's container will not mount.
// Before or after that, on a store that keeps no local folder, and on the sftp channel's "%d", the exec names no folder
// and goes where it always went. The argv never changes.
func TestExecSFTPServer_ASyncNamesItsFolderOnlyWhileTheRunHoldsItsAgent(t *testing.T) {
	landed := time.Now()
	for _, tc := range []struct {
		name    string
		plain   bool
		noneSet bool
		seed    store.LocalFolderSeed
		readErr error
		args    []string
		want    string
	}{
		{name: "held, its folder", args: []string{"-d", "/home/agent/work"}, want: "/home/agent/work"},
		{name: "held, another folder, read-closed", args: []string{"-d", "/home/agent/other", "-P", sftpServerDeny}, want: "/home/agent/other"},
		{name: "held, the sftp channel", args: []string{"-d", "%d"}},
		{name: "held, no start folder", args: []string{"-P", "/home/agent/work"}},
		{name: "the first sync landed", seed: store.LocalFolderSeed{SeededAt: &landed}, args: []string{"-d", "/home/agent/work"}},
		{name: "the first sync failed", seed: store.LocalFolderSeed{Error: "the pass failed"}, args: []string{"-d", "/home/agent/work"}},
		{name: "no local folder", noneSet: true, args: []string{"-d", "/home/agent/work"}},
		{name: "the folder cannot be read", readErr: errors.New("store down"), args: []string{"-d", "/home/agent/work"}},
		{name: "a store that keeps no local folder", plain: true, args: []string{"-d", "/home/agent/work"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs, run, _ := newSyncHoldStore(t)
			hs.seed, hs.readErr = tc.seed, tc.readErr
			if tc.noneSet {
				hs.folder = nil
			}
			var st store.Store = hs
			if tc.plain {
				st = hs.sshMemStore
			}
			var got []runner.ExecSpec
			fr := &sshFakeRunner{execFn: func(spec runner.ExecSpec) (*runner.ExecSession, error) {
				got = append(got, spec)
				return fakeEchoExecSession(), nil
			}}
			srv := New(Config{BaseCtx: testBaseCtx(t), Store: st, Runner: fr})
			if _, reason, err := srv.execSFTPServer(t.Context(), run, &sshLiveRunWords, tc.args...); err != nil {
				t.Fatalf("execSFTPServer = %q %v, want one started", reason, err)
			}
			if len(got) != 1 || got[0].AgentDir != tc.want || !slices.Equal(got[0].Argv, append([]string{sftpServerPath, "-e"}, tc.args...)) {
				t.Fatalf("the exec = %+v, want AgentDir %q and argv %s -e %v", got, tc.want, sftpServerPath, tc.args)
			}
		})
	}
}

// Kubernetes refusing a sync's copy (runner.ErrAgentDirNotMounted) into the folder the run holds its agent for fails
// that folder's first sync at once, with the reason the client is sent, so dispatch fails the run without waiting out
// the seed wait. The same refusal of another folder, or a refusal the folder does not explain, leaves it awaited.
func TestBridgeSSHSync_AFolderTheAgentWillNotMountFailsTheHeldFirstSync(t *testing.T) {
	for _, tc := range []struct {
		name string
		dir  string
		err  error
		fail bool
	}{
		{"the held folder", "", runner.ErrAgentDirNotMounted, true},
		{"another folder", "/home/agent/other", runner.ErrAgentDirNotMounted, false},
		{"an offline runner", "", runner.ErrRunnerOffline, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs, run, principal := newSyncHoldStore(t)
			var dirs []string
			fr := &sshFakeRunner{execFn: func(spec runner.ExecSpec) (*runner.ExecSession, error) {
				dirs = append(dirs, spec.AgentDir)
				return nil, fmt.Errorf("k8s: exec stream: %w", tc.err)
			}}
			h := newSSHTestHarness(t, hs, fr)
			env, want := map[string]string{}, sshSyncDefaultDir
			if tc.dir != "" {
				env[sshSyncDirEnv], want = tc.dir, tc.dir
			}
			ch := &stubChannel{}
			h.srv.bridgeSSHSync(context.Background(), run.ID, principal, ch, env, &sshSyncPass{}, types.TransferAllowed)
			if !slices.Equal(dirs, []string{want}) {
				t.Fatalf("the sync's exec named %q, want [%s]", dirs, want)
			}
			hs.mu.Lock()
			seed, sets := hs.seed, hs.sets
			hs.mu.Unlock()
			if !tc.fail {
				if sets != 0 {
					t.Fatalf("the first sync was recorded (%+v), want it still awaited", seed)
				}
				return
			}
			if sets != 1 || seed.Error != syncNotMountedReason {
				t.Fatalf("the first sync = %+v after %d writes, want it failed with %q", seed, sets, syncNotMountedReason)
			}
			if !strings.Contains(ch.stderr.String(), syncNotMountedReason) {
				t.Errorf("the client was sent %q, want the reason", ch.stderr.String())
			}
			if waitForAudit(t, h.audit, run.ID, "run.seed", "failure") == nil {
				t.Errorf("no run.seed failure row; events=%s", auditDump(h.audit.snapshot(), run.ID))
			}
		})
	}
}
