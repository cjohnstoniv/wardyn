// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// writeBaseList writes an install list of one pkg item pinned at pin and returns its path.
func writeBaseList(t *testing.T, dir, pin string) string {
	t.Helper()
	p := filepath.Join(dir, "base-items.json")
	b := `{"version":1,"items":[{"kind":"pkg","name":"edr","path":"/opt/edr.pkg","sha256":"` + pin + `"}]}`
	if err := os.WriteFile(p, []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeToolsRecord(t *testing.T, base string, rec macvm.ToolsRecord) {
	t.Helper()
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(base, macvm.ToolsRecordFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// macos_vm_base_file has a managed key and a runnerd.json field, and no flag or environment variable, so
// the managed value is the value.
func TestRunnerConfigMacOSVMBaseFile(t *testing.T) {
	c := resolveRunnerConfig(inputs(nil, nil, map[string]string{"MacOSVMBaseFile": "/Library/Org/items.json"}, runnerFile{MacOSVMBaseFile: "/x.json"}))
	if f := c.field("macos_vm_base_file"); f.Value != "/Library/Org/items.json" || !strings.HasPrefix(f.Source, sourceManaged) {
		t.Fatalf("%+v", f)
	}
	if got := resolveRunnerConfig(inputs(nil, nil, nil, runnerFile{MacOSVMBaseFile: "/x.json"})).get("macos_vm_base_file"); got != "/x.json" {
		t.Fatalf("file: %q", got)
	}
	for _, f := range runnerFields {
		if f.name == "macos_vm_base_file" && (f.flag != "" || f.env != nil) {
			t.Fatalf("%+v", f)
		}
	}
}

// A prepare and a tools update pass the helper the install list; a setting that could not be read starts
// neither.
func TestMacOSVMJobsPassTheInstallList(t *testing.T) {
	r := newMacLedgerRig(t)
	r.host.setProcs(admission.Proc{PID: os.Getpid(), UID: 501, Start: 3, Name: "wardyn-runnerd"})
	m := r.open(t)
	prev, prevEx := prepareClaimWait, excludeFromBackups
	prepareClaimWait, excludeFromBackups = 2*time.Second, func(string) error { return nil }
	t.Cleanup(func() { prepareClaimWait, excludeFromBackups = prev, prevEx })
	var args string
	m.helper, args = fakeHelper(t, 0)
	m.items.file = "/Library/Org/items.json"
	man, _ := macvm.ReadManifest(m.layout.BaseDir(0))
	_ = m.startToolsUpdate(context.Background(), man)
	_ = m.startPrepare(context.Background(), prepareArgs{helper: m.helper, runnerID: "runner-a", cpus: 4, memoryMiB: 8192, newImage: true})
	var jobs int
	for _, c := range calls(t, args) {
		f := strings.Fields(c)
		if len(f) == 0 || f[0] == "probe" {
			continue
		}
		jobs++
		if i := slices.Index(f, "--"+macvm.FlagBaseFile); i < 0 || i+1 >= len(f) || f[i+1] != m.items.file {
			t.Errorf("%s has no --%s %s", f[0], macvm.FlagBaseFile, m.items.file)
		}
	}
	if jobs != 2 {
		t.Fatalf("jobs: %q", calls(t, args))
	}
	if a := m.editItems(); !slices.Equal(a, []string{"--" + macvm.FlagBaseFile, m.items.file}) {
		t.Errorf("edit-base's args %q", a)
	}
	m.items.err = errors.New("managed preference unreadable")
	if a := m.editItems(); a != nil {
		t.Errorf("edit-base's args with an unreadable setting: %q", a)
	}
	if err := m.startToolsUpdate(context.Background(), man); err == nil || !strings.Contains(err.Error(), "macos_vm_base_file") {
		t.Fatalf("tools update: %v", err)
	}
	if err := m.startPrepare(context.Background(), prepareArgs{helper: m.helper, runnerID: "runner-a", cpus: 4, memoryMiB: 8192, newImage: true}); err == nil ||
		!strings.Contains(err.Error(), "macos_vm_base_file") {
		t.Fatalf("prepare: %v", err)
	}
}

// A base built with another list than the setting names now gets one tools update per list digest; a
// base whose agent drifted is left to that update, and a list that cannot be read starts none.
func TestMacOSVMInstallListChangeStartsAToolsUpdate(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	base := m.layout.BaseDir(0)
	var asked int
	m.toolsUpdate = func(_ macvm.Manifest, cltRetry bool) {
		if cltRetry {
			t.Error("the install list's update was marked as the Command Line Tools retry")
		}
		asked++
	}
	man, err := macvm.ReadManifest(base)
	if err != nil {
		t.Fatal(err)
	}
	defer serving(m)()
	m.checkItems(man)
	if asked != 0 {
		t.Fatal("no list and no record asked for an update")
	}
	dir := t.TempDir()
	m.items.file = writeBaseList(t, dir, strings.Repeat("a", 64))
	m.checkItems(man)
	m.checkItems(man)
	if asked != 1 {
		t.Fatalf("a new list: %d updates", asked)
	}
	l, _ := macvm.LoadBaseList(m.items.file)
	writeToolsRecord(t, base, macvm.ToolsRecord{ItemsDigest: l.Digest()})
	m.items.file = writeBaseList(t, dir, strings.Repeat("b", 64))
	m.checkItems(man)
	if asked != 2 {
		t.Fatalf("a changed list: %d updates", asked)
	}
	m.items.file = writeBaseList(t, dir, "not-a-pin")
	m.checkItems(man)
	drifted := man
	drifted.AgentVersion = "0.0.1-old"
	m.items.file = writeBaseList(t, dir, strings.Repeat("c", 64))
	m.checkItems(drifted)
	if asked != 2 {
		t.Fatalf("a bad list or a drifted agent: %d updates", asked)
	}
}

// A runnerd that is not serving yet (its proxy image still missing) starts no install-list update either;
// once serving, a changed list asks for one.
func TestMacOSVMInstallListUpdateWaitsUntilServing(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	var asked int
	m.toolsUpdate = func(_ macvm.Manifest, cltRetry bool) {
		if cltRetry {
			t.Error("the install list's update was marked as the Command Line Tools retry")
		}
		asked++
	}
	man, err := macvm.ReadManifest(m.layout.BaseDir(0))
	if err != nil {
		t.Fatal(err)
	}
	m.items.file = writeBaseList(t, t.TempDir(), strings.Repeat("a", 64))
	m.checkItems(man)
	m.checkItems(man)
	if asked != 0 {
		t.Fatalf("%d install-list updates asked before serving", asked)
	}
	defer serving(m)()
	m.checkItems(man)
	m.checkItems(man)
	if asked != 1 {
		t.Fatalf("%d install-list updates asked once serving, want 1", asked)
	}
}

// An install-list update whose start was refused is asked again, but not before 10 minutes have passed;
// once one started for that list it is never asked again, and a newer list is asked for at once.
func TestMacOSVMInstallListUpdateRetriedAfterARefusedStart(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	now := time.Now()
	prevNow := driftNow
	driftNow = func() time.Time { return now }
	t.Cleanup(func() { driftNow = prevNow })
	var asked int
	m.toolsUpdate = func(macvm.Manifest, bool) { asked++ } // a refused start records nothing
	man, err := macvm.ReadManifest(m.layout.BaseDir(0))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	m.items.file = writeBaseList(t, dir, strings.Repeat("a", 64))
	defer serving(m)()
	m.checkItems(man)
	now = now.Add(5 * time.Minute)
	m.checkItems(man)
	if asked != 1 {
		t.Fatalf("%d asks within 10 minutes of a refused start, want 1", asked)
	}
	now = now.Add(6 * time.Minute)
	m.checkItems(man)
	if asked != 2 {
		t.Fatalf("%d asks after 11 minutes, want the refused start asked again", asked)
	}
	m.driftStarted(m.driftKey(man)) // what startToolsUpdate records when the update starts
	now = now.Add(time.Hour)
	m.checkItems(man)
	if asked != 2 {
		t.Fatalf("%d asks: a list whose update started was asked again", asked)
	}
	m.items.file = writeBaseList(t, dir, strings.Repeat("b", 64))
	m.checkItems(man)
	if asked != 3 {
		t.Fatalf("%d asks: a newer list was not asked for", asked)
	}
}

// The caps carry the base's items as tools.json records them.
func TestMacOSVMCapsCarryTheBaseItems(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	writeToolsRecord(t, m.layout.BaseDir(0), macvm.ToolsRecord{Items: []macvm.ItemRecord{{Kind: "pkg", Name: "edr", SHA256: strings.Repeat("a", 64), State: macvm.ItemInstalled}}})
	_, b := m.base()
	if want := []runnerwire.MacVMItem{{Kind: runnerwire.MacVMItemKindPkg, Name: "edr", State: runnerwire.MacVMItemInstalled}}; !slices.Equal(b.Customisation, want) {
		t.Fatalf("%+v", b.Customisation)
	}
}

// The caps carry the guest posture tools.json records, as it is, beside the items.
func TestMacOSVMCapsCarryTheGuestPosture(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	two := 2
	writeToolsRecord(t, m.layout.BaseDir(0), macvm.ToolsRecord{Guest: &macvm.GuestPosture{OSVersion: "26.6.2", OSBuild: "25G83", SIP: "on",
		Gatekeeper: "off", Profiles: &two, MDM: "not_enrolled", OrgCA: "trusted"}})
	_, b := m.base()
	got, _ := json.Marshal(b.Guest)
	if want := `{"os_version":"26.6.2","os_build":"25G83","sip":"on","gatekeeper":"off","profiles":2,"mdm":"not_enrolled","org_ca":"trusted"}`; string(got) != want {
		t.Fatalf("%s", got)
	}
	writeToolsRecord(t, m.layout.BaseDir(0), macvm.ToolsRecord{})
	if _, b := m.base(); b.Guest != nil {
		t.Fatalf("a base with no posture read: %+v", b.Guest)
	}
}
