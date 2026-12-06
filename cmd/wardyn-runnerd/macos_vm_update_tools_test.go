// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
)

// `macos-vm update-tools` starts the same helper update drift starts, but passes --force: an update someone
// asks for updates a base that looks current. Without a ready base it starts nothing.
func TestMacOSVMUpdateToolsAsksTheHelperForcedUpdate(t *testing.T) {
	r := newMacLedgerRig(t)
	r.host.setProcs(admission.Proc{PID: os.Getpid(), UID: 501, Start: 3, Name: "wardyn-runnerd"})
	m := r.open(t)
	prev := prepareClaimWait
	prepareClaimWait = 2 * time.Second
	t.Cleanup(func() { prepareClaimWait = prev })
	var args string
	m.helper, args = fakeHelper(t, 0)
	_ = m.updateTools(context.Background()) // the fake helper claims nothing, so the start ends at once
	got := calls(t, args)
	if len(got) != 1 {
		t.Fatalf("helper calls %q, want one update-tools", got)
	}
	sub, set := helperFlags(t, strings.Fields(got[0]))
	if _, forced := set[macvm.FlagForce]; sub != macvm.UpdateToolsCommand || !forced || set[macvm.FlagLedgerEntry] == "" {
		t.Fatalf("update-tools argv %s %v, want %s with --%s and a ledger entry", sub, set, macvm.UpdateToolsCommand, macvm.FlagForce)
	}

	if err := os.Remove(m.layout.BaseDir(0) + "/" + macvm.ManifestFile); err != nil {
		t.Fatal(err)
	}
	if err := m.updateTools(context.Background()); err != errUpdateToolsNoBase {
		t.Fatalf("update-tools without a ready base: %v, want %v", err, errUpdateToolsNoBase)
	}
	if n := len(calls(t, args)); n != 1 {
		t.Fatalf("a base-less update-tools started the helper (%d calls)", n)
	}
}

// update-tools refuses, and starts nothing, while a prepare, tools update or edit-base of this runner lives:
// the helper's lock would only refuse it later, in tools-update.log.
func TestMacOSVMUpdateToolsRefusesWhileAJobRuns(t *testing.T) {
	r := newMacLedgerRig(t)
	r.host.setProcs(admission.Proc{PID: os.Getpid(), UID: 501, Start: 3, Name: "wardyn-runnerd"})
	m := r.open(t)
	var args string
	m.helper, args = fakeHelper(t, 0)
	for _, k := range []admission.Kind{admission.KindPrepare, admission.KindToolsUpdate, kindEditBase} {
		e, err := m.ledger.Admit(admission.Request{Kind: k, GuestMemory: 4 << 30, DiskReserve: 1 << 30, OwnerPID: os.Getpid(), OwnerStart: 3})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.updateTools(context.Background()); err != errUpdateToolsBusy {
			t.Fatalf("update-tools during %s: %v, want %v", k, err, errUpdateToolsBusy)
		}
		if err := m.ledger.Release(e.ID, admission.Destroyed{Stopped: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(args); !os.IsNotExist(err) {
		t.Fatalf("a refused update-tools ran the helper: %q", calls(t, args))
	}
}

// Only the Command Line Tools retry's start sets macvm.EnvCLTRetry on the helper. A manual update, and an
// automatic one (agent drift and the install list start this way), leave it unset; runnerd's own value never
// reaches the helper; and no start adds an argument an older helper would refuse.
func TestMacOSVMHelperEnvMarksOnlyTheCLTRetry(t *testing.T) {
	t.Setenv(macvm.EnvCLTRetry, "1") // runnerd's own: never passed on
	r := newMacLedgerRig(t)
	r.host.setProcs(admission.Proc{PID: os.Getpid(), UID: 501, Start: 3, Name: "wardyn-runnerd"})
	m := r.open(t)
	prev := prepareClaimWait
	prepareClaimWait = 2 * time.Second
	t.Cleanup(func() { prepareClaimWait = prev })
	var args string
	m.helper, args = fakeHelper(t, 0)
	man, err := macvm.ReadManifest(m.layout.BaseDir(0))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_ = m.updateTools(ctx)                            // manual: the fake helper claims nothing, so each start ends at once
	_ = m.startToolsUpdate(ctx, man)                  // automatic
	_ = m.startToolsUpdateWith(ctx, man, false, true) // the Command Line Tools retry (checkCLT)
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(args), "env"))
	got := slices.DeleteFunc(strings.Split(strings.TrimSpace(string(b)), "\n"), func(l string) bool {
		return !strings.HasPrefix(l, macvm.UpdateToolsCommand+" ")
	})
	if want := []string{"update-tools clt=unset", "update-tools clt=unset", "update-tools clt=1"}; !slices.Equal(got, want) {
		t.Fatalf("the helper's %s values %q, want %q", macvm.EnvCLTRetry, got, want)
	}
	for _, call := range calls(t, args) {
		if strings.Contains(call, "clt") {
			t.Fatalf("a start passed the retry as an argument: %q", call)
		}
	}
}

func TestHelperEnv(t *testing.T) {
	base := []string{"PATH=/usr/bin", macvm.EnvCLTRetry + "=1", "HOME=/var/root"}
	if got := helperEnv(base, false); slices.ContainsFunc(got, func(kv string) bool { return strings.HasPrefix(kv, macvm.EnvCLTRetry+"=") }) ||
		len(got) != 2 {
		t.Fatalf("helperEnv(false) = %q, want runnerd's value dropped", got)
	}
	if got := helperEnv(base, true); !slices.Equal(got, []string{"PATH=/usr/bin", "HOME=/var/root", macvm.EnvCLTRetry + "=1"}) {
		t.Fatalf("helperEnv(true) = %q", got)
	}
	if base[1] != macvm.EnvCLTRetry+"=1" {
		t.Fatal("helperEnv changed its input")
	}
}
