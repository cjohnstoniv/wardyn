// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egresslist

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func wantParseFailure(t *testing.T, body string, knob Knob, class string, line int) {
	t.Helper()
	_, err := Parse([]byte(body), knob, nil)
	e, ok := err.(*Error)
	if !ok || e.Class != class || e.Line != line {
		t.Errorf("Parse(%.40q) = %v, want %s at line %d", body, err, class, line)
	}
}

// Comments, blank lines and CRLF are skipped, entries are lower-cased and sorted, and a reason after "#" is kept.
func TestParseLinesAndReasons(t *testing.T) {
	body := "# the org's list\r\n\r\nB.example\r\n   \n*.cdn.example # the CDN serves our installers\r\n# end\n"
	l, err := Parse([]byte(body), KnobAllowed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.Entries, []string{"*.cdn.example", "b.example"}) {
		t.Errorf("entries = %q", l.Entries)
	}
	if len(l.Reasons) != 1 || l.Reasons["*.cdn.example"] != "the CDN serves our installers" {
		t.Errorf("reasons = %q", l.Reasons)
	}
	if !strings.HasPrefix(l.Revision, "sha256:") {
		t.Errorf("revision = %q", l.Revision)
	}
	d, err := Parse([]byte("a.example # why\n"), KnobDenied, nil)
	if err != nil || d.Reasons["a.example"] != "why" {
		t.Errorf("denied list with a reason = %+v, %v", d, err)
	}
}

// A leading byte order mark is dropped, so the first line parses and the list hashes as it does without one. A mark
// anywhere else stays part of its line, which is then parse_invalid.
func TestParseLeadingByteOrderMark(t *testing.T) {
	with, err := Parse([]byte("\ufeffa.example\nb.example\n"), KnobAllowed, nil)
	if err != nil {
		t.Fatal(err)
	}
	without, err := Parse([]byte("a.example\nb.example\n"), KnobAllowed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(with.Entries, without.Entries) || with.Revision != without.Revision {
		t.Errorf("with a mark = %q %s, want %q %s", with.Entries, with.Revision, without.Entries, without.Revision)
	}
	wantParseFailure(t, "a.example\n\ufeffb.example\n", KnobAllowed, ClassParseInvalid, 2)
}

// Trailing junk, a bad entry, a bad reason, a duplicate, a NUL and invalid UTF-8 are parse_invalid at their line.
func TestParseRefusals(t *testing.T) {
	wantParseFailure(t, "a.example\nb.example junk\n", KnobAllowed, ClassParseInvalid, 2)
	wantParseFailure(t, "a.example\n\nhttps://b.example/\n", KnobDenied, ClassParseInvalid, 3)
	wantParseFailure(t, "a.example\nA.example # again\n", KnobAllowed, ClassParseInvalid, 2)
	wantParseFailure(t, "a.example # line break\n", KnobAllowed, ClassParseInvalid, 1)
	wantParseFailure(t, "a.example\nb.ex\x00ample\n", KnobAllowed, ClassParseInvalid, 2)
	wantParseFailure(t, "a.example\n\xff\n", KnobAllowed, ClassParseInvalid, 2)
	wantParseFailure(t, "a.example\n", Knob("tool_rules"), ClassParseInvalid, 0)
}

// The caps: 256 allowed and 1024 denied entries are accepted, one more is too_many_entries at the line that passes
// the cap, naming the cap. Comments and blank lines after the last allowed entry are not entries, and a malformed
// line after the cap does not hide the cap.
func TestParseCaps(t *testing.T) {
	list := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "h%d.example\n", i)
		}
		return b.String()
	}
	wantCap := func(body string, knob Knob, limit, line int) {
		t.Helper()
		_, err := Parse([]byte(body), knob, nil)
		e, ok := err.(*Error)
		if !ok || e.Class != ClassTooManyEntries || e.Limit != limit || e.Line != line {
			t.Errorf("Parse(%.20q) = %v, want %s limit %d at line %d", body, err, ClassTooManyEntries, limit, line)
		}
	}
	if _, err := Parse([]byte(list(256)), KnobAllowed, nil); err != nil {
		t.Errorf("256 allowed: %v", err)
	}
	wantCap(list(257), KnobAllowed, 256, 257)
	if _, err := Parse([]byte(list(1024)), KnobDenied, nil); err != nil {
		t.Errorf("1024 denied: %v", err)
	}
	wantCap(list(1025), KnobDenied, 1024, 1025)
	if _, err := Parse([]byte(list(256)+"# done\n\n   \n"), KnobAllowed, nil); err != nil {
		t.Errorf("256 allowed then comments and blanks: %v", err)
	}
	wantCap(list(256)+"# done\n\nh256.example\n", KnobAllowed, 256, 259)
	wantCap(list(256)+"not a host at all\n", KnobAllowed, 256, 257)
	wantCap(list(256)+"h0.example\n", KnobAllowed, 256, 257)
}

// No entries is empty_list, comments alone included.
func TestParseEmptyList(t *testing.T) {
	for _, body := range []string{"", "\n\n", "# nothing yet\n"} {
		wantParseFailure(t, body, KnobAllowed, ClassEmptyList, 0)
		wantParseFailure(t, body, KnobDenied, ClassEmptyList, 0)
	}
}

// An allowed wildcard, or an entry the operator's patterns name, needs a reason; a denied one does not.
func TestParseReasonRequired(t *testing.T) {
	wantParseFailure(t, "a.example\n*.b.example\n", KnobAllowed, ClassReasonRequired, 2)
	wantParseFailure(t, "a.example # \n*.b.example #\n", KnobAllowed, ClassReasonRequired, 2)
	if _, err := Parse([]byte("files.corp.example\n"), KnobAllowed, []string{"*.corp.example"}); err == nil {
		t.Error("an entry the patterns name was accepted without a reason")
	}
	if _, err := Parse([]byte("*.b.example\n"), KnobDenied, nil); err != nil {
		t.Errorf("denied wildcard without a reason: %v", err)
	}
}

// A changed reason changes the revision; reordered lines, comments and spacing do not.
func TestParseRevision(t *testing.T) {
	rev := func(body string) string {
		t.Helper()
		l, err := Parse([]byte(body), KnobAllowed, nil)
		if err != nil {
			t.Fatal(err)
		}
		return l.Revision
	}
	base := rev("a.example\n*.b.example # mirror\n")
	if got := rev("# reordered\n*.b.example   #   mirror\r\nA.example\n"); got != base {
		t.Errorf("reordered lines changed the revision: %s vs %s", got, base)
	}
	if got := rev("a.example\n*.b.example # the mirror\n"); got == base {
		t.Error("a changed reason kept the revision")
	}
	if got := rev("a.example\n*.b.example # mirror\nc.example\n"); got == base {
		t.Error("an added entry kept the revision")
	}
}
