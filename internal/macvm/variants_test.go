// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
)

// A derived base is a clone of Standard whose stage-2 boot installs its own list and no tools; it is current
// until Standard changes, and is then derived again.
func TestDeriveBaseClonesStandardAndInstallsItsList(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	std, dir := f.opts.Layout.BaseDir(0), f.opts.Layout.VariantDir("xcode-16")
	p, pin := itemFile(t, t.TempDir(), "xcode.cfg", "xcode-config")
	list := macvm.BaseList{Version: 1, Items: []macvm.BaseItem{{Kind: "file", Name: "xcode-cfg", Path: p, SHA256: pin, Dest: "/Library/Application Support/Org/xcode.cfg"}}}
	derive := func() (*itemGuest, macvm.Manifest, bool) {
		t.Helper()
		g := newItemGuest()
		tf.opts.Items = list
		o := updateOpts(f, tf, g.guest, "0.10.0")
		o.Stage, o.ItemsDigest = tf.itemStage(g), list.Digest()
		m, changed, err := macvm.DeriveBase(context.Background(), o, "xcode-16")
		if err != nil {
			t.Fatal(err)
		}
		return g, m, changed
	}
	g, m, changed := derive()
	stamp, err := macvm.BaseStamp(std)
	if err != nil || !changed || m.DerivedFrom != stamp || !macvm.VariantCurrent(dir, stamp, list.Digest()) {
		t.Fatalf("derive: changed %v manifest %+v stamp %s err %v", changed, m, stamp, err)
	}
	if slices.ContainsFunc(g.runs, func(argv []string) bool { return strings.HasSuffix(argv[0], "softwareupdate") }) {
		t.Fatal("a derivation installed the Command Line Tools again: it keeps Standard's tools")
	}
	if string(g.files["/Library/Application Support/Org/xcode.cfg"]) != "xcode-config" {
		t.Fatalf("the derived base's item was not installed: %v", g.steps)
	}
	rec, err := macvm.ReadToolsRecord(dir)
	if err != nil || rec.ItemsDigest != list.Digest() || len(rec.Items) != 1 || !slices.Contains(rec.Harnesses, macvm.HarnessClaudeCode) {
		t.Fatalf("derived tools record %+v %v", rec, err)
	}
	if _, err := os.Stat(dir + ".update"); !os.IsNotExist(err) {
		t.Fatal("the derivation's staging dir was left")
	}
	// Current: nothing runs.
	if g, _, changed := derive(); changed || len(g.steps) != 0 {
		t.Fatalf("a current derived base was derived again: %v", g.steps)
	}
	// Standard changes: the derived base is stale, and derived again.
	stdRec, _ := macvm.ReadToolsRecord(std)
	stdRec.Harnesses = append(stdRec.Harnesses, "extra")
	writeToolsJSON(t, std, stdRec)
	if macvm.VariantCurrent(dir, mustStamp(t, std), list.Digest()) {
		t.Fatal("a derived base of the old Standard reads as current")
	}
	if _, m, changed := derive(); !changed || m.DerivedFrom != mustStamp(t, std) || !slices.Contains(m.Harnesses, "extra") {
		t.Fatalf("re-derive: changed %v manifest %+v", changed, m)
	}
}

// The runner's Command Line Tools retry that finds no offer again installs nothing new: Standard is left as it
// was, tools.json and all, so its stamp holds and a derived base stays ready, try after try.
func TestNoOfferTriesLeaveDerivedBasesReady(t *testing.T) {
	f, tf, g := stage2Prep(t)
	noOffer := func([]string) (string, int) { return "No new software available.\n", 0 }
	g.sw = noOffer
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	std, dir := f.opts.Layout.BaseDir(0), f.opts.Layout.VariantDir("xcode-16")
	p, pin := itemFile(t, t.TempDir(), "xcode.cfg", "xcode-config")
	list := macvm.BaseList{Version: 1, Items: []macvm.BaseItem{{Kind: "file", Name: "xcode-cfg", Path: p, SHA256: pin, Dest: "/Library/Application Support/Org/xcode.cfg"}}}
	stdItems := tf.opts.Items
	ig := newItemGuest()
	tf.opts.Items = list
	o := updateOpts(f, tf, ig.guest, "0.10.0")
	o.Stage, o.ItemsDigest = tf.itemStage(ig), list.Digest()
	if _, changed, err := macvm.DeriveBase(context.Background(), o, "xcode-16"); err != nil || !changed {
		t.Fatalf("derive: changed %v err %v", changed, err)
	}
	tf.opts.Items = stdItems
	stamp := mustStamp(t, std)
	rec, err := macvm.ReadToolsRecord(std)
	if err != nil || len(rec.Withheld) == 0 {
		t.Fatalf("Standard's record %+v %v, want harnesses the Tools withheld", rec, err)
	}
	man, err := macvm.ReadManifest(std)
	if err != nil {
		t.Fatal(err)
	}
	for try := 1; try <= 2; try++ {
		ng := newGuest()
		ng.sw = noOffer
		o := updateOpts(f, tf, ng, "0.10.0")
		o.HelperVersion, o.CLTRetry = man.HelperVersion, true // the runner's Tools retry asks
		o.Now = func() time.Time { return rec.TriedAt.Add(time.Duration(try) * time.Minute) }
		if _, changed, err := macvm.UpdateTools(context.Background(), o); err != nil || changed {
			t.Fatalf("try %d: changed %v err %v, want an unchanged base", try, changed, err)
		}
		if !slices.ContainsFunc(ng.runs, func(argv []string) bool { return strings.HasSuffix(argv[0], "softwareupdate") }) {
			t.Fatalf("try %d asked softwareupdate nothing: %v", try, ng.runs)
		}
		if s := mustStamp(t, std); s != stamp || !macvm.VariantCurrent(dir, stamp, list.Digest()) {
			t.Fatalf("try %d: Standard's stamp %s, was %s; derived base current %v", try, s, stamp, macvm.VariantCurrent(dir, s, list.Digest()))
		}
		if after, _ := macvm.ReadToolsRecord(std); !after.TriedAt.Equal(rec.TriedAt) {
			t.Fatalf("try %d rewrote tools.json: tried %v, was %v", try, after.TriedAt, rec.TriedAt)
		}
		if _, err := os.Stat(std + ".update"); !os.IsNotExist(err) {
			t.Fatalf("try %d left its staging dir: %v", try, err)
		}
	}
}

func mustStamp(t *testing.T, dir string) string {
	t.Helper()
	s, err := macvm.BaseStamp(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeToolsJSON(t *testing.T, dir string, rec macvm.ToolsRecord) {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, macvm.ToolsRecordFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A derivation stamps the dial it reports, as the tools update does.
func TestDeriveBaseStampsTheDialItReports(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	p, pin := itemFile(t, t.TempDir(), "xcode.cfg", "xcode-config")
	list := macvm.BaseList{Version: 1, Items: []macvm.BaseItem{{Kind: "file", Name: "xcode-cfg", Path: p, SHA256: pin, Dest: "/Library/Application Support/Org/xcode.cfg"}}}
	tf.opts.Items = list
	g := newItemGuest()
	ev := &events{}
	o := updateOpts(f, tf, g.guest, "0.10.0")
	o.Stage, o.ItemsDigest, o.Progress = tf.itemStage(g), list.Digest(), ev.add
	before := time.Now().UnixNano()
	if _, _, err := macvm.DeriveBase(context.Background(), o, "xcode-16"); err != nil {
		t.Fatal(err)
	}
	ev.mu.Lock()
	defer ev.mu.Unlock()
	n := 0
	for _, e := range ev.evs {
		if e.ToolsDial != "" {
			n++
			if e.ToolsDialAt < before {
				t.Errorf("dial %q stamped %d, want >= %d", e.ToolsDial, e.ToolsDialAt, before)
			}
		}
	}
	if n != 1 {
		t.Fatalf("dial events = %d, want 1", n)
	}
}

func TestLoadBaseVariants(t *testing.T) {
	dir := t.TempDir()
	p, pin := itemFile(t, t.TempDir(), "a.pkg", "pkg")
	write := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("xcode-16.json", listJSON(t, map[string]any{"kind": "pkg", "name": "xcode", "path": p, "sha256": pin}))
	write("security-tools.json", listJSON(t))
	write("README.txt", []byte("not a list"))
	vs, err := macvm.LoadBaseVariants(dir)
	if err != nil || len(vs) != 2 || vs[0].Name != "security-tools" || vs[1].Name != "xcode-16" || len(vs[1].List.Items) != 1 {
		t.Fatalf("variants %+v %v", vs, err)
	}
	// A base with no name is not loaded at all.
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, "Standard.json"), listJSON(t), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := macvm.LoadBaseVariants(bad); err == nil {
		t.Error("Standard.json was accepted")
	}
	// A list that cannot be used leaves its base with the reason and the others loaded.
	wifi, wifiPin := itemFile(t, t.TempDir(), "wifi.mobileconfig", "profile")
	write("wifi.json", listJSON(t, map[string]any{"kind": "profile", "name": "wifi", "path": wifi, "sha256": wifiPin, "identifier": "org.example.wifi"}))
	write("old.json", []byte(`{"items":[]}`))
	vs, err = macvm.LoadBaseVariants(dir)
	if err != nil || len(vs) != 4 {
		t.Fatalf("variants %+v %v", vs, err)
	}
	for _, v := range vs {
		want := map[string]string{"old": "version 0 is not 1", "wifi": "is a profile"}[v.Name]
		if (v.Err == nil) != (want == "") || v.Err != nil && !strings.Contains(v.Err.Error(), want) {
			t.Errorf("%s: err %v, want %q", v.Name, v.Err, want)
		}
	}
}

func TestNamedBaseDir(t *testing.T) {
	l := macvm.Layout{Root: "/r"}
	for name, want := range map[string]string{"": l.BaseDir(0), "Standard": l.BaseDir(0), "xcode-16": "/r/variants/xcode-16"} {
		if got, err := l.NamedBaseDir(name); err != nil || got != want {
			t.Errorf("NamedBaseDir(%q) = %q, %v", name, got, err)
		}
	}
	for _, name := range []string{"../bases/0", "Xcode", "a/b", "."} {
		if _, err := l.NamedBaseDir(name); err == nil {
			t.Errorf("NamedBaseDir(%q) was accepted", name)
		}
	}
}
