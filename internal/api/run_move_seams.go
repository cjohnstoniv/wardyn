// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/movepack"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// harnessResume is the conversation a stopped pause recorded for its run's harness (agent-run --at-pause, which
// also writes it to session.json on the run's work drive, where the revive's launcher reads it). Resumable is true
// only for a harness proven to resume by id with an id recorded, from a record checked against the run (Record).
type harnessResume struct {
	Harness        string
	Resumable      bool
	ConversationID string
	ProjectPath    string
	Record         string
}

// resumableHarnesses are the harnesses whose launcher resumes a recorded conversation by id. Every other harness is
// not resumable until it is proven to be.
var resumableHarnesses = []string{"claude-code", "codex-cli"}

// atPauseOutputMax bounds what parseAtPause reads of agent-run --at-pause's output.
const atPauseOutputMax = 8 << 10

// harnessConversationID is the conversation id shape the launcher records and resumes (agent-run-lib.sh
// HARNESS_ID_RE): Claude Code's transcript name and the uuid in a Codex rollout name.
var harnessConversationID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// How an at-pause record checked against the run: its run_id is the run's and its id, if any, has the launcher's
// shape; it names no run (a launcher from before the record carried one); it names another run; or its id is not one
// the launcher resumes. Only a verified record can be resumable.
const (
	recordVerified    = "verified"
	recordUnverified  = "unverified"
	recordOtherRun    = "other_run"
	recordMalformedID = "malformed_id"
)

// parseAtPause reads agent-run --at-pause's output for runID: its last line is the session record. Anything else, an
// image without the mode included, is not resumable (ok false). The conversation id and project path are kept only
// from a verified record, the path only when it is clean and under the work folder.
func parseAtPause(out string, runID uuid.UUID) (h harnessResume, ok bool) {
	if len(out) > atPauseOutputMax {
		return harnessResume{}, false
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var rec struct {
		Harness        string `json:"harness"`
		RunID          string `json:"run_id"`
		ConversationID string `json:"conversation_id"`
		ProjectPath    string `json:"project_path"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(lines[len(lines)-1])), &rec); err != nil || rec.Harness == "" {
		return harnessResume{}, false
	}
	h = harnessResume{Harness: rec.Harness}
	switch id, err := uuid.Parse(rec.RunID); {
	case rec.RunID == "":
		h.Record = recordUnverified
	case err != nil || id != runID || len(rec.RunID) != 36:
		h.Record = recordOtherRun
	case rec.ConversationID != "" && !harnessConversationID.MatchString(rec.ConversationID):
		h.Record = recordMalformedID
	default:
		h.Record = recordVerified
		h.ConversationID = rec.ConversationID
		if p := rec.ProjectPath; path.Clean(p) == p && (p == runner.ScratchWorkPath || strings.HasPrefix(p, runner.ScratchWorkPath+"/")) {
			h.ProjectPath = p
		}
	}
	h.Resumable = h.Record == recordVerified && slices.Contains(resumableHarnesses, h.Harness) && h.ConversationID != ""
	return h, true
}

// How a stopped pause's --at-pause answered (harnessAtPause): its record read, an image without the mode, a mode
// that wrote no record or could not be run, or not run because the agent had not exited.
const (
	atPauseOK          = "ok"
	atPauseUnsupported = "unsupported"
	atPauseFailed      = "failed"
	atPauseNotRun      = "not_run"
)

// harnessAudit is h's value on the run.pause row, with how --at-pause answered.
func harnessAudit(h harnessResume, atPause string) map[string]any {
	if atPause != atPauseOK {
		return map[string]any{"resumable": false, "at_pause": atPause}
	}
	d := map[string]any{"harness": h.Harness, "resumable": h.Resumable, "record": h.Record, "at_pause": atPauseOK}
	if h.Record == recordVerified {
		d["conversation_id"], d["project_path"] = h.ConversationID, h.ProjectPath
	}
	return d
}

// runMintedGrantsReader is the store read mintAtDestination judges "needed" by (store.PG).
type runMintedGrantsReader interface {
	RunMintedGrantIDs(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error)
}

var _ runMintedGrantsReader = store.PG{}

// errMintedGrantsUnwired is mintAtDestination's answer on a store that cannot say which grants a run minted.
//
//lint:ignore U1000 The move's executor, a later change, calls mintAtDestination; until it lands nothing does.
var errMintedGrantsUnwired = errors.New("api: this store cannot list the grants a run minted")

// mintPlan is the destination's judgement of a moved run's grants: Keep and Drop together are exactly the run's
// grants, and Reapprove is the kept ones whose spec asks a person again.
type mintPlan struct {
	Keep, Drop, Reapprove []uuid.UUID
}

// grantRefusal is a grant the run has used that the destination withholds: the move is refused, naming the layer.
type grantRefusal struct {
	Layer   string
	GrantID uuid.UUID
	Kind    types.GrantKind
	Reason  string
	Msg     string
}

func (e *grantRefusal) Error() string { return e.Reason + ": " + e.Layer }

// mintAtDestination judges run's grants against the destination's withholding before a move: a grant the run
// needs (minted in any epoch, or delivered resident) that the destination withholds refuses the move; one it does
// not need and the destination withholds is dropped, so the run narrows; every other grant is kept. It mints
// nothing and never adds a grant: the destination's proxy mints lazily on the new lineage, and resident grants are
// delivered at the destination's create.
//
//lint:ignore U1000 The move's executor, a later change, calls this; until it lands nothing does.
func (s *Server) mintAtDestination(ctx context.Context, run types.AgentRun, dest withholding) (mintPlan, *grantRefusal, error) {
	mr, ok := s.cfg.Store.(runMintedGrantsReader)
	if !ok {
		return mintPlan{}, nil, errMintedGrantsUnwired
	}
	grants, err := s.cfg.Store.ListGrantsByRun(ctx, run.ID)
	if err != nil {
		return mintPlan{}, nil, err
	}
	minted, err := mr.RunMintedGrantIDs(ctx, run.ID)
	if err != nil {
		return mintPlan{}, nil, err
	}
	plan, refusal := judgeAtDestination(grants, minted, dest)
	return plan, refusal, nil
}

// judgeAtDestination is mintAtDestination's judgement over grants read already.
func judgeAtDestination(grants []types.CredentialGrant, minted []uuid.UUID, dest withholding) (mintPlan, *grantRefusal) {
	var plan mintPlan
	for _, g := range grants {
		needed := slices.Contains(minted, g.ID) || g.Delivery == types.GrantDeliveryResident
		withheld := dest.credentialWithheld(g.Spec)
		switch {
		case withheld && needed:
			layer := dest.withholdingLayer(g.Spec)
			return mintPlan{}, &grantRefusal{Layer: layer, GrantID: g.ID, Kind: g.Spec.Kind, Reason: "move_grant_refused",
				Msg: "The destination's " + layer + " policy withholds the run's " + string(g.Spec.Kind) + " credential, which the run has used."}
		case withheld:
			plan.Drop = append(plan.Drop, g.ID)
		default:
			plan.Keep = append(plan.Keep, g.ID)
			if g.Spec.RequiresApproval {
				plan.Reapprove = append(plan.Reapprove, g.ID)
			}
		}
	}
	return plan, nil
}

// withholdingLayer names what withholds g, in credentialWithheld's order: the unit pin, a withdrawn component, the
// first layer that withholds the grant or one of its hosts, else the ceiling.
func (w withholding) withholdingLayer(g types.GrantSpec) string {
	switch {
	case w.pinnedOut != "":
		return "unit_pin"
	case w.withdrawn != "":
		return "component_withdrawn"
	}
	hosts := grantHosts(g)
	for _, l := range w.layers {
		one := withholding{layers: []sealLayer{l}}
		if one.grantWithheld(g) || slices.ContainsFunc(hosts, one.layerWithheld) {
			return cmp.Or(l.rec.Layer, "boundary")
		}
	}
	return "ceiling"
}

// CarriedSet is what a move carries out of the run's stopped sandbox (runner.CarriedSet).
type CarriedSet = runner.CarriedSet

// carriedHarness is the per-run harness directory on the work drive (agent-run-lib.sh harness_dir).
const carriedHarness = runner.ScratchWorkPath + "/.wardyn/harness"

// harnessLoginNames are the file names a harness keeps its login in (Claude Code's .credentials.json, Codex's
// auth.json): none is carried from beneath the harness directory, at any depth, whatever the transcripts' layout.
var harnessLoginNames = []string{".credentials.json", "auth.json"}

// carriedSet is what a move carries of run: the work folder (its .git, the harness transcripts and the boot marker
// included) and the run's own writable drives, less every delivered file and drive the run does not own that falls
// under them, and any harness login file. Never under a root, so never carried: runner.ComponentSecretDir,
// ~/.wardyn (the git helper's secret, the markers and workdir), /tmp/wardyn (the run CA), ~/.aws, and
// $CLAUDE_CONFIG_DIR and $CODEX_HOME outside their linked transcript directories. A symlink anywhere else is
// carried as its text only, never followed (runner.StateExporter).
func carriedSet(rec runSandboxSpecRecord, grants []types.CredentialGrant) CarriedSet {
	set := CarriedSet{Roots: []string{runner.ScratchWorkPath}}
	under := func(p string) bool {
		return slices.ContainsFunc(set.Roots, func(r string) bool { return p == r || strings.HasPrefix(p, r+"/") })
	}
	var skipped []string
	for _, d := range rec.Drives {
		t := path.Clean(d.Target)
		if d.Team || d.ReadOnly {
			skipped = append(skipped, t)
		} else if !under(t) {
			set.Roots = append(set.Roots, t)
		}
	}
	for _, t := range skipped {
		if under(t) {
			set.Exclude = append(set.Exclude, t)
		}
	}
	for _, f := range rec.ManagedFiles {
		if p := path.Clean(f.Path); under(p) {
			set.Exclude = append(set.Exclude, p)
		}
	}
	for _, g := range grants {
		if p := grantFilePath(g.Spec); p != "" && under(p) {
			set.Exclude = append(set.Exclude, p)
		}
	}
	for _, name := range harnessLoginNames {
		set.Exclude = append(set.Exclude, movepack.SubtreeName(carriedHarness, name))
	}
	// A symlink directly in the harness directory is never this run's harness state, which link_harness_state
	// makes as plain directories and refuses beside a link; it is dropped, its text not carried.
	set.Exclude = append(set.Exclude, movepack.LinksIn(carriedHarness))
	return set
}

// grantFilePath is where a file_secret grant's file lands in the sandbox, "" for every other kind.
func grantFilePath(g types.GrantSpec) string {
	if g.Kind != types.GrantFileSecret {
		return ""
	}
	var sc struct {
		File string `json:"file"`
	}
	if json.Unmarshal(g.Scope, &sc) != nil || sc.File == "" {
		return ""
	}
	return path.Join(runner.ComponentSecretDir, sc.File)
}
