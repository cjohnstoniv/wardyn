// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package agentconfig

// The state file is the contract with the server, so it builds on every platform: internal/api decodes it
// (run_agent_config_status.go) with these types and values, and only the installer is unix-only.

// StateFile is the outcome file in ~/.wardyn. internal/api/run_agent_config_status.go reads it.
const StateFile = "agent-config.json"

// The outcomes and refusal reasons State records. internal/api/run_agent_config_status.go decodes exactly these.
const (
	OutcomeLoaded  = "loaded"  // every entry is in place: installed, already there, or a same-named one wins
	OutcomePartial = "partial" // some entry was not installed, or its name could not be read
	OutcomeRefused = "refused" // nothing was taken; Reason says why
	OutcomeNone    = "none"    // the drive has no agent config

	ReasonPath       = "path"       // not one of this run's drive paths, or not mounted
	ReasonLink       = "link"       // a link, or something that is not a plain file or folder
	ReasonLimit      = "limit"      // more entries, depth or bytes than the bounds
	ReasonDeadline   = "deadline"   // the walk ran past the deadline
	ReasonChanged    = "changed"    // an entry changed between its look and its open
	ReasonUnreadable = "unreadable" // any other error reading the drive
	ReasonStage      = "stage"      // the stage in ~/.wardyn could not be made or written
)

// StateVersion is the version of StateFile this writes and internal/api decodes.
const StateVersion = 2

// State is StateFile, version StateVersion: the run it was written for (WARDYN_RUN_ID; empty when the sandbox
// has none) and one entry per drive, in the run's order.
type State struct {
	V      int     `json:"v"`
	Run    string  `json:"run"`
	Drives []Drive `json:"drives"`
}

// Drive is what one drive gave. Installed entries were renamed into place; Kept ones were already there at the
// rename (another start at the same time, or a memory file an earlier start installed) and were not replaced;
// Skipped ones lost to a same-named entry in the repository or already in place (the image's, an earlier
// drive's or an earlier start's); Failed ones were not installed (the entry's name could not be read, the
// destination was refused, the deadline passed, or the rename failed). A drive whose every entry could not be
// read is refused as unreadable, with those entries counted as Failed.
type Drive struct {
	Path      string `json:"path"`
	Outcome   string `json:"outcome"`
	Reason    string `json:"reason,omitempty"`
	Installed int    `json:"installed"`
	Kept      int    `json:"kept"`
	Skipped   int    `json:"skipped"`
	Failed    int    `json:"failed"`
}
