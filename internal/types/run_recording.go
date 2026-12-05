// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

// RecordingRequirement is whether an organisation or a runner pool requires its runs recorded. Empty
// reads as preferred, which is how every organisation and pool behaved before the setting existed.
type RecordingRequirement string

const (
	// RecordingPreferred records a run whenever its organisation and runner can, and says on the run
	// when it is not recorded.
	RecordingPreferred RecordingRequirement = "preferred"
	// RecordingRequired refuses a run on a runner that does not record (runner_recording_off).
	RecordingRequired RecordingRequirement = "required"
)

// Valid reports whether r is empty, preferred or required.
func (r RecordingRequirement) Valid() bool {
	return r == "" || r == RecordingPreferred || r == RecordingRequired
}

// RunNotRecorded says why a run has no session recording. Empty: the run is recorded.
type RunNotRecorded string

const (
	// NotRecordedOrgOff: the organisation keeps no recordings (no recording store).
	NotRecordedOrgOff RunNotRecorded = "org_off"
	// NotRecordedRunnerDeclined: the run's runner does not record, by its own setting
	// (--recording-store off) or because it predates the per-run recording flag.
	NotRecordedRunnerDeclined RunNotRecorded = "runner_declined"
	// NotRecordedPolicyOff: the run's recording level resolved to off (RecordingOff).
	NotRecordedPolicyOff RunNotRecorded = "policy_off"
)

// NotRecordedFor is a run's NotRecorded when its organisation keeps recordings (orgOn) and its target
// records a run its organisation asks it to (targetRecords).
func NotRecordedFor(orgOn, targetRecords bool) RunNotRecorded {
	switch {
	case !orgOn:
		return NotRecordedOrgOff
	case !targetRecords:
		return NotRecordedRunnerDeclined
	}
	return ""
}

// RecordingLevel is how much of a run is recorded. Keystrokes are never recorded at any level: no
// value names them, and the desktop relay never reads the browser's side of the stream.
type RecordingLevel string

const (
	// RecordingOff records no terminal or screen. The audit log still shows what happened.
	RecordingOff RecordingLevel = "off"
	// RecordingTerminal records terminal sessions only: what the organisation recorded before the level
	// existed, and the level when nothing chooses one.
	RecordingTerminal RecordingLevel = "terminal"
	// RecordingScreenActions also records a desktop's screen and an action log of what was opened,
	// copied and transferred.
	RecordingScreenActions RecordingLevel = "screen_actions"
)

// Valid reports whether l is empty (no choice) or a level.
func (l RecordingLevel) Valid() bool {
	return l == "" || l == RecordingOff || l == RecordingTerminal || l == RecordingScreenActions
}

// Rank orders the levels, off lowest; empty ranks below off, so any choice is at least no choice.
func (l RecordingLevel) Rank() int {
	switch l {
	case RecordingOff:
		return 1
	case RecordingTerminal:
		return 2
	case RecordingScreenActions:
		return 3
	}
	return 0
}

// AtLeast is the higher of l and floor: a lower layer may record more, never less.
func (l RecordingLevel) AtLeast(floor RecordingLevel) RecordingLevel {
	if floor.Rank() > l.Rank() {
		return floor
	}
	return l
}

// SiteRecording is the organisation's recording level. Level is the level a run gets when its policy
// chooses none (empty: terminal). Locked makes Level a minimum: no policy, profile or run goes under
// it, an operator's included.
type SiteRecording struct {
	Level  RecordingLevel `json:"level,omitempty"`
	Locked bool           `json:"locked,omitempty"`
}

// OrgLevel is the organisation's level: terminal when nothing chose one.
func (r *SiteRecording) OrgLevel() RecordingLevel {
	if r == nil || r.Level == "" {
		return RecordingTerminal
	}
	return r.Level
}

// RecordingChoice is what a run's recording level is resolved from.
type RecordingChoice struct {
	// Policy is the run's own policy's level, already raised to its ceiling's (composer.Clamp).
	Policy RecordingLevel
	// MemberAuthored is a member's own inline policy, and Ceiling is the level of the ceiling it was
	// clamped to. A member's policy under a ceiling that chooses no level may not go under the
	// organisation's level: a member could not opt out of recording before levels, and still cannot.
	MemberAuthored bool
	Ceiling        RecordingLevel
	Org            *SiteRecording
	// Required is the organisation's or the run's pool's required setting: at least terminal.
	Required bool
	// WallsFloor is the run owner's own walls' recording floor, read at dispatch: it raises the level
	// resolved from everything else, never lowers it. Empty when their walls name none.
	WallsFloor RecordingLevel
	// CeilingBy names the profile that set Ceiling, for a refusal that says whose it is; "" for none.
	CeilingBy string
}

// Resolve is the run's recording level, raised last to the owner's walls' floor. Whether the organisation keeps recordings at all
// (WARDYN_RECORDING_STORE) is not part of it: off there is off for every level.
func (c RecordingChoice) Resolve() RecordingLevel {
	org := c.Org.OrgLevel()
	l := c.Policy
	if l == "" || (c.MemberAuthored && c.Ceiling == "") || (c.Org != nil && c.Org.Locked) {
		l = l.AtLeast(org)
	}
	if c.Required {
		l = l.AtLeast(RecordingTerminal)
	}
	return l.AtLeast(c.WallsFloor)
}

// RecordingFloorSource is the layer that makes a run's recording a minimum.
type RecordingFloorSource string

const (
	// RecordingFloorRequired: the organisation or the run's pool requires recording.
	RecordingFloorRequired RecordingFloorSource = "required"
	// RecordingFloorOrgLocked: the organisation's level is locked above off.
	RecordingFloorOrgLocked RecordingFloorSource = "org_locked"
	// RecordingFloorCeiling: the run's governance ceiling sets a level above off.
	RecordingFloorCeiling RecordingFloorSource = "ceiling"
	// RecordingFloorWalls: the run owner's own walls set a level above off.
	RecordingFloorWalls RecordingFloorSource = "walls"
)

// Floor is the lowest level a run may be recorded at: the highest of its ceiling's level, the
// organisation's when that is locked, terminal when recording is required, and the owner's walls' floor. The organisation's
// unlocked level is a default, not a minimum, so it is no part of it. Empty when no layer sets one.
// Resolve is unchanged: a container run keeps the opt-out rule it has.
func (c RecordingChoice) Floor() RecordingLevel {
	l := c.Ceiling
	if c.Org != nil && c.Org.Locked {
		l = l.AtLeast(c.Org.OrgLevel())
	}
	if c.Required {
		l = l.AtLeast(RecordingTerminal)
	}
	return l.AtLeast(c.WallsFloor)
}

// FloorSource is the layer that sets a floor above off, the first of required, a locked organisation
// level, the ceiling and the owner's walls; empty when the floor is off or unset, which a run that cannot be recorded may
// start under.
func (c RecordingChoice) FloorSource() RecordingFloorSource {
	switch {
	case c.Required:
		return RecordingFloorRequired
	case c.Org != nil && c.Org.Locked && c.Org.OrgLevel().Rank() > RecordingOff.Rank():
		return RecordingFloorOrgLocked
	case c.Ceiling.Rank() > RecordingOff.Rank():
		return RecordingFloorCeiling
	case c.WallsFloor.Rank() > RecordingOff.Rank():
		return RecordingFloorWalls
	}
	return ""
}

// RecordingOutput is where a recorded run's terminal output is kept (docs/POLICIES.md#recording_output). Empty is
// stream.
type RecordingOutput string

const (
	// RecordingOutputStream copies the output to the agent's container log as it runs, and its stored output streams.
	RecordingOutputStream RecordingOutput = "stream"
	// RecordingOutputOnly keeps the output out of the container log: the run's output is read from its recording
	// alone. Only a Kubernetes target that advertises it takes such a run (runner.TargetFacts.RecordingOnly).
	RecordingOutputOnly RecordingOutput = "recording-only"
)

// Valid reports whether o is empty, stream or recording-only.
func (o RecordingOutput) Valid() bool {
	return o == "" || o == RecordingOutputStream || o == RecordingOutputOnly
}

// AtLeast is recording-only when o or floor is: recording-only only narrows. A value that is not Valid on either side
// reads as recording-only, so a value validation should have refused never streams.
func (o RecordingOutput) AtLeast(floor RecordingOutput) RecordingOutput {
	if floor == RecordingOutputOnly || !floor.Valid() || !o.Valid() {
		return RecordingOutputOnly
	}
	return o
}
