// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/movepack"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func moveGrant(kind types.GrantKind, approval bool, delivery types.GrantDelivery) types.CredentialGrant {
	return types.CredentialGrant{ID: uuid.New(), Spec: types.GrantSpec{Kind: kind, Scope: json.RawMessage(`{}`), RequiresApproval: approval}, Delivery: delivery}
}

// The destination's judgement never widens the run: Keep is a subset of the run's grants, Keep and Drop together are
// exactly them, and a needed grant the destination withholds refuses the move, naming the layer and the kind.
func TestMove_DestinationPolicyNeverWidens(t *testing.T) {
	gh := moveGrant(types.GrantGitHubToken, false, "")
	pat := moveGrant(types.GrantGitPAT, false, "")
	res := moveGrant(types.GrantAPIKey, false, types.GrantDeliveryResident)
	all := []types.CredentialGrant{gh, pat, res}
	withholdKind := func(kind types.GrantKind) withholding {
		return withholding{layers: []sealLayer{{rec: policyref.Provenance{Layer: policyref.LayerRestriction}, withheldGrants: []types.GrantSpec{{Kind: kind}}}}}
	}
	cases := []struct {
		name      string
		minted    []uuid.UUID
		dest      withholding
		refused   *types.CredentialGrant
		wantLayer string
		wantDrop  []uuid.UUID
	}{
		{name: "nothing withheld", minted: []uuid.UUID{gh.ID}},
		{name: "unused grant withheld narrows", minted: []uuid.UUID{pat.ID}, dest: withholdKind(types.GrantGitHubToken), wantDrop: []uuid.UUID{gh.ID}},
		{name: "minted grant withheld refuses", minted: []uuid.UUID{gh.ID}, dest: withholdKind(types.GrantGitHubToken), refused: &gh, wantLayer: policyref.LayerRestriction},
		{name: "resident grant withheld refuses", dest: withholdKind(types.GrantAPIKey), refused: &res, wantLayer: policyref.LayerRestriction},
		{name: "unit pin withholds every grant", minted: []uuid.UUID{pat.ID}, dest: withholding{pinnedOut: "c"}, refused: &pat, wantLayer: "unit_pin"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			plan, ref := judgeAtDestination(all, c.minted, c.dest)
			if c.refused != nil {
				if ref == nil || ref.GrantID != c.refused.ID || ref.Kind != c.refused.Spec.Kind || ref.Layer != c.wantLayer || ref.Reason != "move_grant_refused" {
					t.Fatalf("refusal = %+v; want grant %s (%s) by %s", ref, c.refused.ID, c.refused.Spec.Kind, c.wantLayer)
				}
				return
			}
			if ref != nil {
				t.Fatalf("refused: %+v", ref)
			}
			got := append(slices.Clone(plan.Keep), plan.Drop...)
			if len(got) != len(all) {
				t.Fatalf("Keep+Drop = %v; want exactly the run's %d grants", got, len(all))
			}
			for _, g := range all {
				if !slices.Contains(got, g.ID) {
					t.Fatalf("grant %s is in neither Keep nor Drop", g.ID)
				}
			}
			for _, id := range plan.Keep {
				if !slices.ContainsFunc(all, func(g types.CredentialGrant) bool { return g.ID == id }) || slices.Contains(plan.Drop, id) {
					t.Fatalf("Keep holds %s, which is not one of the run's grants or is also dropped", id)
				}
			}
			if !slices.Equal(plan.Drop, c.wantDrop) {
				t.Fatalf("Drop = %v; want %v", plan.Drop, c.wantDrop)
			}
		})
	}
}

// A kept grant whose spec asks for approval is in Reapprove, and the pause before the move ends its run-scoped lease.
func TestMove_DestinationPolicyReapprovesWhereAsked(t *testing.T) {
	asked := moveGrant(types.GrantGitPAT, true, "")
	auto := moveGrant(types.GrantGitHubToken, false, "")
	plan, ref := judgeAtDestination([]types.CredentialGrant{asked, auto}, []uuid.UUID{asked.ID, auto.ID}, withholding{})
	if ref != nil || !slices.Equal(plan.Reapprove, []uuid.UUID{asked.ID}) || len(plan.Keep) != 2 {
		t.Fatalf("plan = %+v, %+v; want both kept and only the asked grant re-approved", plan, ref)
	}
	f := newRevokeFixture(t)
	f.srv.cfg.Broker = nil
	f.ep.leases = []uuid.UUID{uuid.New()}
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	rc, err := f.revokeHeld(t)
	if err != nil || rc.LeasesEnded != 1 || len(f.ep.leases) != 0 {
		t.Fatalf("revokeAtPause = %+v, %v, leases left %v; want the run-scoped lease ended", rc, err, f.ep.leases)
	}
}

// The carried set is the work folder and the run's own writable drives, less every delivered file and drive the run
// does not own under them and any harness login file; the transcripts, .git and the boot marker are carried.
func TestMove_CarriedStateExcludesCredentials(t *testing.T) {
	work := runner.ScratchWorkPath
	rec := runSandboxSpecRecord{
		Drives: []types.DriveMount{
			{Target: work},
			{Target: "/home/agent/drives/notes"},
			{Target: work + "/team", Team: true},
			{Target: work + "/ref", ReadOnly: true},
		},
		ManagedFiles: []runner.ManagedFile{{Path: work + "/.config/delivered.pem"}, {Path: runner.ComponentSecretDir + "/x"}},
	}
	grants := []types.CredentialGrant{
		{ID: uuid.New(), Spec: types.GrantSpec{Kind: types.GrantFileSecret, Scope: json.RawMessage(`{"file":"db.pem","secret_name":"s"}`)}},
		{ID: uuid.New(), Spec: types.GrantSpec{Kind: types.GrantSSHKey, Scope: json.RawMessage(`{"host":"h","key_secret_ref":"k"}`)}},
	}
	set := carriedSet(rec, grants)
	if !slices.Equal(set.Roots, []string{work, "/home/agent/drives/notes"}) {
		t.Fatalf("roots = %v", set.Roots)
	}
	rel := func(p string) string { return p[1:] }
	deep := work + "/.wardyn/harness" + strings.Repeat("/d", 12)
	excluded := map[string]bool{
		work + "/team/a":                true,
		work + "/ref/b":                 true,
		work + "/.config/delivered.pem": true,
		work + "/.wardyn/harness/run-1/claude/.credentials.json":            true,
		work + "/.wardyn/harness/run-1/codex/auth.json":                     true,
		work + "/.wardyn/harness/run-1/codex/sessions/2026/11/27/auth.json": true,
		work + "/src/main.go": false,
		work + "/.git/HEAD":   false,
		work + "/.wardyn/harness/run-1/claude/projects/p/c.jsonl":                 false,
		work + "/.wardyn/harness/run-1/codex/sessions/2026/11/27/rollout-x.jsonl": false,
		work + "/.wardyn/booted-run-1":                                            false,
		work + "/.wardyn/harness/.credentials.json":                               true,
		deep + "/auth.json":         true,
		deep + "/.credentials.json": true,
		work + "/app/auth.json":     false,
	}
	for p, want := range excluded {
		if got := movepack.Excluded(rel(p), set.Exclude); got != want {
			t.Errorf("%s excluded = %v; want %v (patterns %v)", p, got, want, set.Exclude)
		}
	}
	if !movepack.ExcludedEntry(rel(work+"/.wardyn/harness/run-2"), movepack.TypeSymlink, set.Exclude) ||
		movepack.ExcludedEntry(rel(work+"/app/link"), movepack.TypeSymlink, set.Exclude) ||
		movepack.ExcludedEntry(rel(work+"/.wardyn/harness/run-1"), movepack.TypeDir, set.Exclude) {
		t.Fatal("the link rule must drop only a symlink directly in the harness directory")
	}
	for _, never := range []string{runner.ComponentSecretDir, "/home/agent/.wardyn", "/tmp/wardyn", "/home/agent/.aws", "/home/agent/.claude", "/home/agent/.codex"} {
		for _, r := range set.Roots {
			if never == r || len(never) > len(r) && never[:len(r)+1] == r+"/" {
				t.Fatalf("%s is under carried root %s", never, r)
			}
		}
	}
}
