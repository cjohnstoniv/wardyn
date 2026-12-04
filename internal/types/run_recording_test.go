// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

// TestRecordingChoiceResolve is the resolution table. Its first row is the golden: nothing set
// anywhere records terminal sessions, exactly what every run did before the level existed.
func TestRecordingChoiceResolve(t *testing.T) {
	org := func(l RecordingLevel, locked bool) *SiteRecording { return &SiteRecording{Level: l, Locked: locked} }
	for _, tc := range []struct {
		name string
		c    RecordingChoice
		want RecordingLevel
	}{
		{"nothing set", RecordingChoice{}, RecordingTerminal},
		{"nothing set, member", RecordingChoice{MemberAuthored: true}, RecordingTerminal},
		{"empty org document", RecordingChoice{Org: &SiteRecording{}}, RecordingTerminal},
		{"policy off, operator", RecordingChoice{Policy: RecordingOff}, RecordingOff},
		{"policy screen", RecordingChoice{Policy: RecordingScreenActions}, RecordingScreenActions},
		{"org default screen", RecordingChoice{Org: org(RecordingScreenActions, false)}, RecordingScreenActions},
		{"unlocked org, policy lower", RecordingChoice{Policy: RecordingOff, Org: org(RecordingScreenActions, false)}, RecordingOff},
		{"locked org, policy lower", RecordingChoice{Policy: RecordingOff, Org: org(RecordingTerminal, true)}, RecordingTerminal},
		{"locked org, ceiling lower", RecordingChoice{Policy: RecordingOff, MemberAuthored: true, Ceiling: RecordingOff, Org: org(RecordingScreenActions, true)}, RecordingScreenActions},
		{"locked org, policy higher", RecordingChoice{Policy: RecordingScreenActions, Org: org(RecordingTerminal, true)}, RecordingScreenActions},
		{"locked org off", RecordingChoice{Org: org(RecordingOff, true)}, RecordingOff},
		{"member inline, ceiling silent, lower", RecordingChoice{Policy: RecordingOff, MemberAuthored: true}, RecordingTerminal},
		{"member picks a stored off policy", RecordingChoice{Policy: RecordingOff}, RecordingOff},
		{"member inline, ceiling chose off", RecordingChoice{Policy: RecordingOff, MemberAuthored: true, Ceiling: RecordingOff}, RecordingOff},
		{"required raises off", RecordingChoice{Policy: RecordingOff, Required: true}, RecordingTerminal},
		{"required keeps screen", RecordingChoice{Policy: RecordingScreenActions, Required: true}, RecordingScreenActions},
		{"required over org off", RecordingChoice{Org: org(RecordingOff, false), Required: true}, RecordingTerminal},
		{"walls floor, nothing else", RecordingChoice{WallsFloor: RecordingScreenActions}, RecordingScreenActions},
		{"walls floor below an unlocked org default", RecordingChoice{WallsFloor: RecordingTerminal, Org: org(RecordingScreenActions, false)}, RecordingScreenActions},
		{"walls floor above an unlocked org default", RecordingChoice{WallsFloor: RecordingScreenActions, Org: org(RecordingTerminal, false)}, RecordingScreenActions},
		{"walls floor below a locked org", RecordingChoice{WallsFloor: RecordingTerminal, Org: org(RecordingScreenActions, true)}, RecordingScreenActions},
		{"walls floor above a locked org", RecordingChoice{WallsFloor: RecordingScreenActions, Org: org(RecordingTerminal, true)}, RecordingScreenActions},
		{"walls floor raises a policy off", RecordingChoice{Policy: RecordingOff, WallsFloor: RecordingTerminal}, RecordingTerminal},
		{"walls floor below the policy", RecordingChoice{Policy: RecordingScreenActions, WallsFloor: RecordingTerminal}, RecordingScreenActions},
		{"no walls floor, org default kept", RecordingChoice{Org: org(RecordingScreenActions, false)}, RecordingScreenActions},
	} {
		if got := tc.c.Resolve(); got != tc.want {
			t.Errorf("%s: Resolve() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestRecordingLevelsNameNoKeystrokes: no level, valid or ranked, records keystrokes.
func TestRecordingLevelsNameNoKeystrokes(t *testing.T) {
	for _, l := range []RecordingLevel{"keystrokes", "keys", "screen_actions_keystrokes", "all"} {
		if l.Valid() || l.Rank() != 0 {
			t.Errorf("%q is accepted as a recording level", l)
		}
	}
}

// TestRecordingChoiceFloor is what a run may not be recorded under: the ceiling's level, the
// organisation's when locked, terminal when required. The organisation's unlocked level is a default,
// so it is no floor, and a floor of off lets a run that cannot be recorded start.
func TestRecordingChoiceFloor(t *testing.T) {
	org := func(l RecordingLevel, locked bool) *SiteRecording { return &SiteRecording{Level: l, Locked: locked} }
	for _, tc := range []struct {
		name   string
		c      RecordingChoice
		want   RecordingLevel
		source RecordingFloorSource
	}{
		{"nothing set", RecordingChoice{}, "", ""},
		{"unlocked org default", RecordingChoice{Org: org(RecordingScreenActions, false)}, "", ""},
		{"policy level is no floor", RecordingChoice{Policy: RecordingScreenActions}, "", ""},
		{"locked org, default level", RecordingChoice{Org: org("", true)}, RecordingTerminal, RecordingFloorOrgLocked},
		{"locked org, screen", RecordingChoice{Org: org(RecordingScreenActions, true)}, RecordingScreenActions, RecordingFloorOrgLocked},
		{"locked org, off", RecordingChoice{Org: org(RecordingOff, true)}, RecordingOff, ""},
		{"ceiling terminal", RecordingChoice{Ceiling: RecordingTerminal}, RecordingTerminal, RecordingFloorCeiling},
		{"ceiling off", RecordingChoice{Ceiling: RecordingOff}, RecordingOff, ""},
		{"required", RecordingChoice{Required: true}, RecordingTerminal, RecordingFloorRequired},
		{"required over ceiling off", RecordingChoice{Ceiling: RecordingOff, Required: true}, RecordingTerminal, RecordingFloorRequired},
		{"highest layer wins the level", RecordingChoice{Ceiling: RecordingScreenActions, Org: org(RecordingTerminal, true)}, RecordingScreenActions, RecordingFloorOrgLocked},
		{"ceiling under a locked off org", RecordingChoice{Ceiling: RecordingTerminal, Org: org(RecordingOff, true)}, RecordingTerminal, RecordingFloorCeiling},
		{"walls floor alone", RecordingChoice{WallsFloor: RecordingTerminal}, RecordingTerminal, RecordingFloorWalls},
		{"walls floor raises the ceiling's level", RecordingChoice{Ceiling: RecordingTerminal, WallsFloor: RecordingScreenActions}, RecordingScreenActions, RecordingFloorCeiling},
		{"walls floor off", RecordingChoice{WallsFloor: RecordingOff}, RecordingOff, ""},
	} {
		if got := tc.c.Floor(); got != tc.want {
			t.Errorf("%s: Floor() = %q, want %q", tc.name, got, tc.want)
		}
		if got := tc.c.FloorSource(); got != tc.source {
			t.Errorf("%s: FloorSource() = %q, want %q", tc.name, got, tc.source)
		}
		// A floor above off is exactly a source: the two never disagree.
		if (tc.c.Floor().Rank() > RecordingOff.Rank()) != (tc.c.FloorSource() != "") {
			t.Errorf("%s: Floor() %q and FloorSource() %q disagree", tc.name, tc.c.Floor(), tc.c.FloorSource())
		}
	}
}

// TestRecordingOutputValidAndAtLeast: only empty, stream and recording-only are valid; recording-only only narrows;
// and a value that is not valid, on either side, reads as recording-only, so it never streams.
func TestRecordingOutputValidAndAtLeast(t *testing.T) {
	const typo RecordingOutput = "recording_only"
	for _, o := range []RecordingOutput{"", RecordingOutputStream, RecordingOutputOnly} {
		if !o.Valid() {
			t.Errorf("%q is not valid", o)
		}
	}
	for _, o := range []RecordingOutput{typo, "Stream", "on"} {
		if o.Valid() {
			t.Errorf("%q is valid", o)
		}
	}
	for _, tc := range []struct{ o, floor, want RecordingOutput }{
		{"", "", ""},
		{RecordingOutputStream, "", RecordingOutputStream},
		{"", RecordingOutputStream, ""},
		{"", RecordingOutputOnly, RecordingOutputOnly},
		{RecordingOutputStream, RecordingOutputOnly, RecordingOutputOnly},
		{RecordingOutputOnly, "", RecordingOutputOnly},
		{typo, "", RecordingOutputOnly},
		{"", typo, RecordingOutputOnly},
	} {
		if got := tc.o.AtLeast(tc.floor); got != tc.want {
			t.Errorf("%q.AtLeast(%q) = %q, want %q", tc.o, tc.floor, got, tc.want)
		}
	}
}
