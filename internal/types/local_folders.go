// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"slices"
	"time"

	"github.com/google/uuid"
)

// LocalFolderRules are the organisation's walls for folders from a person's computer (#2990): whether one may go
// to a run that is not on that computer, whether the sandbox's changes may come back, the most one sync session
// carries each way, and ignore patterns added to the deployment's. They only narrow: a deny stays set, a cap only
// shrinks, patterns only add.
type LocalFolderRules struct {
	DenyRemote bool     `json:"deny_remote,omitempty"`
	DenyPull   bool     `json:"deny_pull,omitempty"`
	MaxPushMiB int      `json:"max_push_mib,omitempty"` // 0 is no cap
	MaxPullMiB int      `json:"max_pull_mib,omitempty"` // 0 is no cap
	Deny       []string `json:"deny,omitempty"`
}

// Clone is a deep copy, nil for nil.
func (r *LocalFolderRules) Clone() *LocalFolderRules {
	if r == nil {
		return nil
	}
	out := *r
	out.Deny = slices.Clone(r.Deny)
	return &out
}

// Meet is the stricter of r and o, nil when both are nil. A field one side omits takes the other side's value.
func (r *LocalFolderRules) Meet(o *LocalFolderRules) *LocalFolderRules {
	if r == nil {
		return o.Clone()
	}
	if o == nil {
		return r.Clone()
	}
	out := &LocalFolderRules{
		DenyRemote: r.DenyRemote || o.DenyRemote, DenyPull: r.DenyPull || o.DenyPull,
		MaxPushMiB: smallerCap(r.MaxPushMiB, o.MaxPushMiB), MaxPullMiB: smallerCap(r.MaxPullMiB, o.MaxPullMiB),
		Deny: slices.Clone(r.Deny),
	}
	for _, p := range o.Deny {
		if !slices.Contains(out.Deny, p) {
			out.Deny = append(out.Deny, p)
		}
	}
	return out
}

// WidensAsOverlay reports whether the overlay o would loosen base. An overlay's omitted field inherits the base's
// value, so the one widening it can express is a positive cap larger than the base's positive cap.
func (o *LocalFolderRules) WidensAsOverlay(base *LocalFolderRules) bool {
	if o == nil || base == nil {
		return false
	}
	return capRaises(o.MaxPushMiB, base.MaxPushMiB) || capRaises(o.MaxPullMiB, base.MaxPullMiB)
}

// AtLeastAsStrict reports whether the whole spec r narrows at least as much as the whole spec o. Here an omitted
// field is no wall, so r without a cap is looser than o with one.
func (r *LocalFolderRules) AtLeastAsStrict(o *LocalFolderRules) bool {
	if o == nil {
		return true
	}
	if r == nil {
		return !o.DenyRemote && !o.DenyPull && o.MaxPushMiB <= 0 && o.MaxPullMiB <= 0 && len(o.Deny) == 0
	}
	return (r.DenyRemote || !o.DenyRemote) && (r.DenyPull || !o.DenyPull) &&
		capAtMost(r.MaxPushMiB, o.MaxPushMiB) && capAtMost(r.MaxPullMiB, o.MaxPullMiB) &&
		!slices.ContainsFunc(o.Deny, func(p string) bool { return !slices.Contains(r.Deny, p) })
}

// LocalFolderWallsRecord is what a run's row keeps (agent_runs.local_folder_walls): the walls dispatch resolved and,
// per wall, the layer that set it. A nil Walls is no walls.
type LocalFolderWallsRecord struct {
	Walls *LocalFolderRules `json:"walls,omitempty"`
	// Layers is keyed by a wall's json name: deny_remote, deny_pull, max_push_mib, max_pull_mib. deny has no
	// entry: the server refuses nothing on it.
	Layers map[string]LocalFolderWallLayer `json:"layers,omitempty"`
}

// LocalFolderWallLayer is the layer that set one wall: its kind (policyref's layer names), the unit's name, and
// whether the local_folders knob is locked, which locks every wall in it.
type LocalFolderWallLayer struct {
	Layer  string `json:"layer"`
	Name   string `json:"name,omitempty"`
	Locked bool   `json:"locked,omitempty"`
}

func smallerCap(a, b int) int {
	switch {
	case a <= 0:
		return max(b, 0)
	case b <= 0:
		return a
	}
	return min(a, b)
}

func capAtMost(a, b int) bool { return b <= 0 || (a > 0 && a <= b) }

func capRaises(o, base int) bool { return o > 0 && base > 0 && o > base }

// RunLocalFolder is a run's folder on the person's computer, which reaches a remote sandbox by
// `wardyn sync` or through their runner. Name is how that computer names it (its base name), for the messages that
// refer to it; RemoteDir is where in the sandbox it lands. A run that has one does not start its
// agent until the first sync of that folder into RemoteDir has completed.
//
// RunnerID, when set, names the person's own folder-only runner that holds the folder at Path, an
// absolute path on that computer: Wardyn then seeds the folder through that runner itself, with no
// `wardyn sync` (run_computer_folder.go). Direction is ComputerFolderBoth (the sandbox's changes come
// back when the run ends) or ComputerFolderIn (a copy in only).
type RunLocalFolder struct {
	Name      string     `json:"name"`
	RemoteDir string     `json:"remote_dir,omitempty"`
	RunnerID  *uuid.UUID `json:"runner_id,omitempty"`
	Path      string     `json:"path,omitempty"`
	Direction string     `json:"direction,omitempty"`
}

// RunLocalFolder.Direction values.
const (
	ComputerFolderBoth = "both"
	ComputerFolderIn   = "in"
)

// RunLocalFolderStatus is what Wardyn knows of the passes a runner made for a run's computer folder
// (0198): the first sync in, and the one that brought the sandbox's changes back. Both are nil until
// that pass ends.
type RunLocalFolderStatus struct {
	Seed *FolderPassRecord `json:"seed,omitempty"`
	Back *FolderPassRecord `json:"back,omitempty"`
	// Resume is set while a pass back that was cut short keeps the run's sandbox for a later
	// sweep to resume it.
	Resume *FolderResume `json:"resume,omitempty"`
	// Gen is the record's generation: a pass back's owner moves it on before its pass and writes the
	// record only at the generation it moved it to, so a stale owner's write cannot land. Absent is 0.
	Gen int `json:"gen,omitempty"`
	// Settled is the latest generation whose pass the runner answered for, or that sent nothing.
	Settled int `json:"settled,omitempty"`
	// GenAt is when the record was moved to Gen, so when that generation's pass was sent at the
	// earliest. Absent (a record from before it) is not taken as long ago: the first pass back that
	// finds it absent stamps it, and the wait for an unanswered pass runs from there.
	GenAt time.Time `json:"gen_at,omitzero"`
}

// FolderResume is a pass back kept for a resume: Stalled counts the cut passes in a row that
// saved nothing, and Unsynced is the sandbox's changed files the latest pass that counted them
// had not brought back.
type FolderResume struct {
	Stalled  int `json:"stalled"`
	Unsynced int `json:"unsynced,omitempty"`
	// Counted is set when Unsynced came from a runner's counting cut: a count of zero that is not
	// set is a count nobody made. Paths names those files (at most 50, as the runner sent them);
	// a count with no names keeps its count and has no list.
	Counted bool     `json:"counted,omitempty"`
	Paths   []string `json:"paths,omitempty"`
}

// FolderPassRecord is one pass as the runner counted it. Error is set when it did not complete.
type FolderPassRecord struct {
	At      time.Time       `json:"at"`
	Files   int             `json:"files"`
	Bytes   int64           `json:"bytes"`
	Refused []FolderRefusal `json:"refused"`
	Error   string          `json:"error,omitempty"`
	// GivenUpAt is when the sandbox's keep ended with changes not yet back: the record is final from
	// then, and no pass runs again. GivenUpCount is the count of those changes, nil when nobody
	// counted them; GivenUpPaths names up to 50 of them and GivenUpPathsMore says how many more the
	// count has. GivenUpAudited is set once the run.folder.transfer given_up row was written.
	GivenUpAt        *time.Time `json:"given_up_at,omitempty"`
	GivenUpCount     *int       `json:"given_up_count,omitempty"`
	GivenUpPaths     []string   `json:"given_up_paths,omitempty"`
	GivenUpPathsMore int        `json:"given_up_paths_more,omitempty"`
	GivenUpAudited   bool       `json:"given_up_audited,omitempty"`
}

// FolderRefusal is one path a pass refused and why.
type FolderRefusal struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}
