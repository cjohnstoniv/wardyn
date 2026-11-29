// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/runneridentity"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// A nil writer holds no refusal: every other writer method returns on nil, and reportTo is given whatever writer
// the caller has.
func TestStatusWriter_NilHoldsNoRefusal(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("nil writer panicked: %v", r)
		}
	}()
	var w *statusWriter
	if w.holdsStartRefusal() {
		t.Fatal("a nil writer reports a held start refusal")
	}
	newOfflineLog(t.TempDir(), nil).reportTo(nil)
}

// serveStateDir is a state directory holding a runner identity for https://org.example.
func serveStateDir(t *testing.T) string {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "runner")
	key, err := runneridentity.Generate(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	identity := runneridentity.Identity{RunnerID: uuid.New(), PrivateKey: key, Fingerprint: runnerwire.Fingerprint(key.Public().(ed25519.PublicKey)), OrgURLSHA256: federation.OrgURLSHA256("https://org.example")}
	if err := runneridentity.Save(stateDir, identity); err != nil {
		t.Fatal(err)
	}
	return stateDir
}

// serveRefused runs serve with args over stateDir and a builder that must never be reached, and returns serve's error.
func serveRefused(t *testing.T, stateDir string, args ...string) error {
	t.Helper()
	t.Setenv("WARDYN_ORG_CA_FILE", "")
	t.Setenv("WARDYN_TRUSTED_CA_FILE", "")
	cmd := newServeCommand(func(context.Context, runneridentity.Identity, string, serveOptions) (runnerRuntime, error) {
		t.Error("serve reached the runtime builder")
		return runnerRuntime{}, nil
	})
	cmd.SetArgs(append([]string{"--org", "https://org.example", "--state-dir", stateDir}, args...))
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	return cmd.Execute()
}

// A refusal of serve's start that comes after it holds the runner's lock is on record in status.json, so
// `wardyn-runnerd doctor` shows it: an unreadable organisation CA file is refused before the runtime is built.
func TestServe_ARefusalAfterTheLockIsInStatusJSON(t *testing.T) {
	t.Run("an unreadable organisation CA file", func(t *testing.T) {
		stateDir := serveStateDir(t)
		missing := filepath.Join(t.TempDir(), "missing-ca.pem")
		err := serveRefused(t, stateDir, "--org-ca-file", missing)
		if err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("serve = %v, want a refusal naming %s", err, missing)
		}
		st, lerr := loadStatus(statusPath(stateDir))
		if lerr != nil {
			t.Fatalf("no status.json after the refusal: %v", lerr)
		}
		if st.StartRefusal == nil || !strings.Contains(st.LastError, missing) {
			t.Errorf("status = refusal %+v, last error %q; want the refusal recorded, naming %s", st.StartRefusal, st.LastError, missing)
		}
	})
	t.Run("a second serve that loses the lock leaves no status.json", func(t *testing.T) {
		stateDir := serveStateDir(t)
		unlock, err := lockSingleInstance(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		err = serveRefused(t, stateDir, "--org-ca-file", filepath.Join(t.TempDir(), "missing-ca.pem"))
		if err == nil || !strings.Contains(err.Error(), "already running") {
			t.Fatalf("a second serve = %v, want the lock's refusal", err)
		}
		if _, serr := os.Stat(statusPath(stateDir)); !os.IsNotExist(serr) {
			t.Errorf("the second serve left a status file: %v", serr)
		}
	})
}
