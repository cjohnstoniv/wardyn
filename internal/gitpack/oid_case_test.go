// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package gitpack

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// Git reads an object id in either hex case, so a command with a mixed-case id is parsed, and kept lower-case.
func TestParseCommand_MixedCaseIDsAreKeptLowerCase(t *testing.T) {
	old, nw := strings.Repeat("aB", 20), strings.Repeat("0F", 20)
	c, _, err := parseCommand(old + " " + nw + " refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	if c.Old != strings.ToLower(old) || c.New != strings.ToLower(nw) {
		t.Errorf("command = %+v, want lower-case ids", c)
	}
	for _, bad := range []string{"xyz " + nw + " r", old + " 12g " + nw[:38] + " r", " " + nw + " r"} {
		if _, _, err := parseCommand(bad); err == nil {
			t.Errorf("parseCommand(%q) accepted a non-hex id", bad)
		}
	}
}

// A commit's tree and parent headers and a tag's object header may be spelled in either case; each is kept lower-case.
func TestParseCommitAndTag_MixedCaseReferences(t *testing.T) {
	for _, n := range []int{20, 32} {
		tree, parent := strings.Repeat("Ab", n), strings.Repeat("cD", n)
		ci, err := parseCommit([]byte("tree "+tree+"\nparent "+parent+"\nauthor a <a> 1 +0000\n\nmsg"), n)
		if err != nil {
			t.Fatalf("%d: %v", n, err)
		}
		if ci.tree != strings.ToLower(tree) || len(ci.parents) != 1 || ci.parents[0] != strings.ToLower(parent) {
			t.Errorf("%d: commit = %+v, want lower-case references", n, ci)
		}
		if got, ok := tagTarget([]byte("object "+tree+"\ntype commit\ntag t\n\nmsg"), n); !ok || got != strings.ToLower(tree) {
			t.Errorf("%d: tag target = %q, %v", n, got, ok)
		}
		if _, err := parseCommit([]byte("tree "+tree[:len(tree)-1]+"\n\nm"), n); err == nil {
			t.Errorf("%d: a short tree id was accepted", n)
		}
	}
}

// Inspect checks both ids of every command against the object format's width before any exit, so a delete-only
// push with a malformed id is refused, and a no-pack push accepts an all-zero new id only at the full width.
func TestInspect_CommandIDWidthFollowsTheObjectFormat(t *testing.T) {
	z := func(n int) string { return strings.Repeat("0", n) }
	a := func(n int) string { return strings.Repeat("a", n) }
	body := func(caps, old, nw string) []byte {
		return []byte(pktLine(old+" "+nw+" refs/heads/main\x00"+caps) + "0000")
	}
	for _, tc := range []struct {
		name, caps, old, nw string
		ok                  bool
	}{
		{"sha1 delete", "report-status", a(40), z(40), true},
		{"sha1 delete, mixed case", "report-status", strings.Repeat("aB", 20), z(40), true},
		{"sha256 delete", "object-format=sha256", a(64), z(64), true},
		{"sha1 delete, short zero", "report-status", a(40), z(1), false},
		{"sha1 delete, 41 zeros", "report-status", a(40), z(41), false},
		{"sha1 delete, odd old", "report-status", a(39), z(40), false},
		{"sha1 delete, sha256 width", "report-status", a(64), z(64), false},
		{"sha256 delete, sha1 width", "object-format=sha256", a(40), z(40), false},
		{"sha256 delete, 63 zeros", "object-format=sha256", a(64), z(63), false},
	} {
		_, err := Inspect(body(tc.caps, tc.old, tc.nw))
		if tc.ok != (err == nil) {
			t.Errorf("%s: err = %v, want ok = %v", tc.name, err, tc.ok)
		}
	}
	// A well-formed create with no pack is still the missing-object refusal, not a width error.
	var m *MissingObjectError
	if _, err := Inspect(body("report-status", z(40), a(40))); !errors.As(err, &m) {
		t.Errorf("no-pack create: err = %v, want MissingObjectError", err)
	}
}

// A real push whose command ids are upper-cased on the wire is read as the lower-case push.
func TestPackInspect_UpperCaseCommandIDsFromARealPush(t *testing.T) {
	r := newRepo(t)
	r.write("a.txt", "a\n", 0o644)
	sha := r.commit("one")
	body := r.push("HEAD:refs/heads/main", "--no-thin")
	want, err := Inspect(body)
	if err != nil {
		t.Fatal(err)
	}
	sha = strings.TrimSpace(sha)
	up := strings.Replace(string(body), sha, strings.ToUpper(sha), 1)
	if up == string(body) {
		t.Fatal("the commit id is not in the command line")
	}
	got, err := Inspect([]byte(up))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if got.Commands[0].New != sha || len(got.Changes) != len(want.Changes) {
		t.Errorf("commands %+v changes %v, want new id %s and %d changes", got.Commands, paths(got.Changes), sha, len(want.Changes))
	}
}
