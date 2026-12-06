// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/pathutil"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// targetOverlapRefusalPairwise is the plain pairwise check, kept as the oracle
// targetOverlapRefusal must agree with on every input.
func targetOverlapRefusalPairwise(targets []runTarget) *runRefusal {
	var placed []runTarget
	for _, t := range targets {
		if t.kind == attachmentRepository {
			if i := indexRepoAt(placed, t.target); i >= 0 {
				if placed[i].repo == t.repo && placed[i].ref == t.ref {
					continue
				}
				return overlapRefusal(t.target, t.name, placed[i].name, placed[i].target)
			}
		}
		for _, p := range placed {
			if !sharesCarrier(p.carriers, t.carriers) && (pathutil.Within(p.target, t.target) || pathutil.Within(t.target, p.target)) {
				return overlapRefusal(t.target, t.name, p.name, p.target)
			}
		}
		placed = append(placed, t)
	}
	return nil
}

func indexRepoAt(placed []runTarget, target string) int {
	for i, p := range placed {
		if p.kind == attachmentRepository && p.target == target {
			return i
		}
	}
	return -1
}

func sameRefusal(a, b *runRefusal) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.status == b.status && a.body == b.body
}

// folders builds folder targets from owner/target pairs; the owner is its name.
func folders(pairs ...string) []runTarget {
	var out []runTarget
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, runTarget{kind: attachmentFolder, owner: pairs[i], name: pairs[i], carriers: []string{pairs[i]}, target: pairs[i+1]})
	}
	return out
}

// shared is a repository the policy carries, shown under owner and carried by each of carriers.
func shared(owner string, carriers []string, repo, target string) runTarget {
	return runTarget{kind: attachmentRepository, owner: owner, name: owner, carriers: carriers, repo: repo, target: target}
}

func repoAt(owner, repo, ref, target string) runTarget {
	return runTarget{kind: attachmentRepository, owner: owner, name: owner, carriers: []string{owner}, repo: repo, ref: ref, target: target}
}

func TestTargetOverlapRefusalCases(t *testing.T) {
	const h = "/home/agent/"
	drive := runTarget{kind: attachmentDrive, owner: attachmentDrive, name: runDriveName, carriers: []string{attachmentDrive}, target: h + "drive"}
	for _, tc := range []struct {
		name    string
		targets []runTarget
		msg     string
	}{
		{"none", nil, ""},
		{"equal across workspaces", folders("A", h+"w", "B", h+"w"), h + "w is also where A mounts. Give one of them another path."},
		{"nested inside an earlier one", folders("A", h+"w", "B", h+"w/x"), h + "w/x is inside " + h + "w, where A mounts. Two mounts can't nest."},
		{"an earlier one nested inside", folders("A", h+"w/x", "B", h+"w"), h + "w/x is inside " + h + "w, where B mounts. Two mounts can't nest."},
		{"sibling prefix is not nesting", folders("A", h+"w", "B", h+"w2"), ""},
		{"same workspace may repeat and nest", folders("A", h+"w", "A", h+"w", "A", h+"w/x"), ""},
		{"earliest overlapping mount is named", folders("A", h+"w/x", "A", h+"w", "B", h+"w/x/y"), h + "w/x/y is inside " + h + "w/x, where A mounts. Two mounts can't nest."},
		{"drive equal", append([]runTarget{drive}, folders("A", h+"drive")...), h + "drive is also where your drive mounts. Give one of them another path."},
		{"drive nested in a workspace", append(folders("A", h+"work"), runTarget{kind: attachmentDrive, owner: attachmentDrive, name: runDriveName, carriers: []string{attachmentDrive}, target: h + "work/drive"}),
			h + "work/drive is inside " + h + "work, where A mounts. Two mounts can't nest."},
		{"two repos one directory in one workspace", []runTarget{repoAt("A", "acme/web", "", h+"work/web"), repoAt("A", "other/web", "", h+"work/web")},
			h + "work/web is also where A mounts. Give one of them another path."},
		{"one repo twice is one clone", []runTarget{repoAt("A", "acme/web", "", h+"work/web"), repoAt("A", "acme/web", "", h+"work/web")}, ""},
		{"one repo at two refs collides", []runTarget{repoAt("A", "acme/web", "", h+"work/web"), repoAt("A", "acme/web", "dev", h+"work/web")},
			h + "work/web is also where A mounts. Give one of them another path."},
		{"a repo inside its own folder", append(folders("A", h+"work"), repoAt("A", "acme/web", "", h+"work/web")), ""},
		// A source two workspaces carry belongs to both: it nests in either one's mount.
		{"shared repo inside a carrier's folder", append(folders("A", h+"work"), shared("B", []string{"B", "A"}, "acme/web", h+"work/web")), ""},
		{"a folder around a shared repo", append([]runTarget{shared("B", []string{"B", "A"}, "acme/web", h+"work/web")}, folders("A", h+"work")...), ""},
		{"shared repo inside a stranger's folder", append(folders("C", h+"work"), shared("B", []string{"B", "A"}, "acme/web", h+"work/web")),
			h + "work/web is inside " + h + "work, where C mounts. Two mounts can't nest."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := targetOverlapRefusal(tc.targets)
			if want := targetOverlapRefusalPairwise(tc.targets); !sameRefusal(got, want) {
				t.Fatalf("refusal %+v differs from the pairwise check %+v", got, want)
			}
			if tc.msg == "" {
				if got != nil {
					t.Fatalf("refused: %+v", got.body)
				}
				return
			}
			if got == nil || got.body.Reason != reasonWorkspaceTargetOverlap || got.body.Error != tc.msg {
				t.Fatalf("refusal = %+v, want %q", got, tc.msg)
			}
		})
	}
}

// TestTargetOverlapRefusalAgreesWithPairwise runs random target lists, with
// shapes that are nested, prefix-alike, repeated and repository clones, through
// both checks and requires the same refusal, message and order.
func TestTargetOverlapRefusalAgreesWithPairwise(t *testing.T) {
	paths := []string{"/home/agent/a", "/home/agent/a/b", "/home/agent/a/b/c", "/home/agent/ab", "/home/agent/b", "/home/agent/b/c",
		"/home/agent/a/bc", "/home/agent/drive", "/home/agent/drive/x"}
	owners := []string{"A", "B", "C", attachmentDrive}
	repos := []string{"acme/web", "other/web"}
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 30000; n++ {
		var targets []runTarget
		for k := rng.Intn(7); k > 0; k-- {
			o := owners[rng.Intn(len(owners))]
			tgt := runTarget{kind: attachmentFolder, owner: o, name: o, carriers: []string{o}, target: paths[rng.Intn(len(paths))]}
			if rng.Intn(3) == 0 {
				tgt.carriers = append(tgt.carriers, owners[rng.Intn(len(owners))])
			}
			if rng.Intn(2) == 0 {
				tgt.kind, tgt.repo, tgt.ref = attachmentRepository, repos[rng.Intn(len(repos))], []string{"", "dev"}[rng.Intn(2)]
			}
			targets = append(targets, tgt)
		}
		if got, want := targetOverlapRefusal(targets), targetOverlapRefusalPairwise(targets); !sameRefusal(got, want) {
			t.Fatalf("targets %+v: refusal %+v, pairwise check %+v", targets, got, want)
		}
	}
}

// TestTargetOverlapRefusalLongListsCompact places dozens of mounts that share one of three carrier sets, so each
// node's multi-carrier list compacts more than once, then probes the list with a target that overlaps many of them.
// The probe must name the same mount as the pairwise check: the earliest one with no carrier in common with it,
// which only holds while a compaction keeps the first mount of a set. The refusal's wording puts the inner path
// first and names the outer mount, so a probe that encloses the mounts is named as the outer one and the mount it
// selected shows as the inner path; a probe inside a mount names that mount. It runs over mounts that are siblings on
// four branches, and over mounts nested in four levels, where several share each level's path.
func TestTargetOverlapRefusalLongListsCompact(t *testing.T) {
	const base = "/home/agent/w"
	const inside, equal = "%s is inside %s, where %s mounts. Two mounts can't nest.", "%s is also where %s mounts. Give one of them another path."
	sets := [][]string{{"A", "B"}, {"B", "C"}, {"A", "C"}}
	lists := func(target func(i int) string) []runTarget {
		var mounts []runTarget
		for i := 0; i < 60; i++ {
			owner := fmt.Sprintf("m%02d", i)
			mounts = append(mounts, runTarget{kind: attachmentFolder, owner: owner, name: owner, carriers: sets[i%len(sets)], target: target(i)})
		}
		return mounts
	}
	probe := func(owner string, carriers []string, target string) runTarget {
		return runTarget{kind: attachmentFolder, owner: owner, name: owner, carriers: carriers, target: target}
	}
	type probeCase struct {
		name  string
		probe runTarget
		want  string // the refusal's whole sentence
	}
	siblings := func(i int) string { return fmt.Sprintf("%s/d%d/m%02d", base, i%4, i) }
	nested := func(i int) string { return base + strings.Repeat("/n", i%4+1) }
	for layout, c := range map[string]struct {
		target func(int) string
		probes []probeCase
	}{
		"siblings on four branches": {siblings, []probeCase{
			// Enclosing probes: the mount each selects is the inner path, the probe is the outer mount named.
			{"around all, a stranger", probe("Z", []string{"Z"}, base), fmt.Sprintf(inside, base+"/d0/m00", base, "Z")},
			{"around all, sharing the first set's carrier", probe("A", []string{"A"}, base), fmt.Sprintf(inside, base+"/d1/m01", base, "A")},
			{"around all, sharing two sets' carrier", probe("B", []string{"B"}, base), fmt.Sprintf(inside, base+"/d2/m02", base, "B")},
			{"around one branch", probe("Z", []string{"Z"}, base+"/d3"), fmt.Sprintf(inside, base+"/d3/m03", base+"/d3", "Z")},
			{"at the path of a mount", probe("Z", []string{"Z"}, siblings(41)), fmt.Sprintf(equal, siblings(41), "m41")},
		}},
		"nested in four levels": {nested, []probeCase{
			{"around all, a stranger", probe("Z", []string{"Z"}, base), fmt.Sprintf(inside, base+"/n", base, "Z")},
			{"around all, sharing the first set's carrier", probe("A", []string{"A"}, base), fmt.Sprintf(inside, base+"/n/n", base, "A")},
			{"inside every level, a stranger", probe("Z", []string{"Z"}, base+"/n/n/n/n/x"), fmt.Sprintf(inside, base+"/n/n/n/n/x", base+"/n", "m00")},
			{"inside every level, sharing the first set's carrier", probe("A", []string{"A"}, base+"/n/n/n/n/x"), fmt.Sprintf(inside, base+"/n/n/n/n/x", base+"/n/n", "m01")},
			{"inside the third level, sharing two sets' carrier", probe("B", []string{"B"}, base+"/n/n/n/x"), fmt.Sprintf(inside, base+"/n/n/n/x", base+"/n/n/n", "m02")},
		}},
	} {
		mounts := lists(c.target)
		for _, tc := range c.probes {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				targets := append(slices.Clone(mounts), tc.probe)
				got := targetOverlapRefusal(targets)
				if want := targetOverlapRefusalPairwise(targets); !sameRefusal(got, want) {
					t.Fatalf("refusal %+v differs from the pairwise check %+v", got, want)
				}
				if got == nil || got.body.Reason != reasonWorkspaceTargetOverlap || got.body.Error != tc.want {
					t.Fatalf("refusal = %+v, want %q", got, tc.want)
				}
			})
		}
	}
}

// TestTargetOverlapRefusalLargeListIsFast pins the cost of a long target list
// (a policy may carry many mounts) to linear growth. One check of a list is timed
// against 16 checks of a list a sixteenth as long, the same number of targets: a
// linear check takes about as long for both, a quadratic one 16 times as long for
// the long list. The two timings are the same length and taken in turn, so runner
// load and garbage collection fall on both alike; a short timing against a long
// one did not share them, and a list four times as long took 11.7 times as long
// on a loaded runner. The best of nine of each is held to 5 times: measured
// outside CI the ratio is about 1 (up to 2.2 on two CPUs shared with busy loops
// and an allocating heap); it is 14 for a check without its limit on
// single-carrier mounts and 17 for the pairwise check.
func TestTargetOverlapRefusalLargeListIsFast(t *testing.T) {
	const n, k = 1200, 16
	list := func(size int) []runTarget {
		var targets []runTarget
		for i := 0; i < size; i++ {
			targets = append(targets, folders(fmt.Sprint(i), fmt.Sprintf("/home/agent/%d", i))...)
		}
		return append(targets, folders("last", "/home/agent/7/inner")...)
	}
	check := func(targets []runTarget) {
		if got := targetOverlapRefusal(targets); got == nil || got.body.Reason != reasonWorkspaceTargetOverlap {
			t.Fatalf("%d targets: refusal = %+v, want %s", len(targets), got, reasonWorkspaceTargetOverlap)
		}
	}
	short, long := list(n), list(k*n)
	bestShort, bestLong := time.Hour, time.Hour
	for range 9 {
		start := time.Now()
		for range k {
			check(short)
		}
		bestShort = min(bestShort, time.Since(start))
		start = time.Now()
		check(long)
		bestLong = min(bestLong, time.Since(start))
	}
	if bestLong > 5*bestShort {
		t.Fatalf("one check of %d targets took %v but %d checks of %d took %v: grows faster than linearly", len(long), bestLong, k, len(short), bestShort)
	}
}

// TestWorkspaceSelectionsShape pins the shape checks of workspaces[]: ids, the
// workspace_id alias, the list's bound, targets (the drive's own path is left
// to the overlap check) and the repos list.
func TestWorkspaceSelectionsShape(t *testing.T) {
	a, b := uuid.NewString(), uuid.NewString()
	aID, bID := uuid.MustParse(a), uuid.MustParse(b)
	repos := func(rs ...client.RepoSelection) *[]client.RepoSelection { return &rs }
	sels := func(s ...client.WorkspaceSelection) createRunRequest { return createRunRequest{Workspaces: s} }
	withAlias := func(id *uuid.UUID, req createRunRequest) createRunRequest { req.WorkspaceID = id; return req }
	withDrive := func(req createRunRequest) createRunRequest {
		req.Drive = &client.DriveSelection{Enabled: true}
		return req
	}
	var many []client.WorkspaceSelection
	for i := 0; i <= maxRunWorkspaces; i++ {
		many = append(many, client.WorkspaceSelection{WorkspaceID: uuid.NewString()})
	}
	for _, tc := range []struct {
		name   string
		req    createRunRequest
		reason string
	}{
		{"none", createRunRequest{}, ""},
		{"two workspaces", sels(client.WorkspaceSelection{WorkspaceID: a}, client.WorkspaceSelection{WorkspaceID: b}), ""},
		{"alias equals the first", withAlias(&aID, sels(client.WorkspaceSelection{WorkspaceID: a}, client.WorkspaceSelection{WorkspaceID: b})), ""},
		{"alias names another", withAlias(&bID, sels(client.WorkspaceSelection{WorkspaceID: a}, client.WorkspaceSelection{WorkspaceID: b})), reasonWorkspaceSelectionInvalid},
		{"malformed id", sels(client.WorkspaceSelection{WorkspaceID: "A"}), reasonWorkspaceSelectionInvalid},
		{"listed twice", sels(client.WorkspaceSelection{WorkspaceID: a}, client.WorkspaceSelection{WorkspaceID: a}), reasonWorkspaceSelectionInvalid},
		// r1 H2: another spelling of a valid id would miss the options keyed by it.
		// A fixed id with letters: a random one can be all digits, and then upper case changes nothing.
		{"upper-case id", sels(client.WorkspaceSelection{WorkspaceID: strings.ToUpper("6f9619ff-8b86-4d01-b42d-00c04fc964ff"), Repos: repos()}), reasonWorkspaceSelectionInvalid},
		{"braced id", sels(client.WorkspaceSelection{WorkspaceID: "{" + a + "}", Repos: repos()}), reasonWorkspaceSelectionInvalid},
		{"urn id", sels(client.WorkspaceSelection{WorkspaceID: "urn:uuid:" + a, Repos: repos()}), reasonWorkspaceSelectionInvalid},
		{"too many", sels(many...), reasonWorkspaceSelectionInvalid},
		{"relative target", sels(client.WorkspaceSelection{WorkspaceID: a, Target: "rel"}), reasonWorkspaceTargetInvalid},
		{"drive path without the drive", sels(client.WorkspaceSelection{WorkspaceID: a, Target: "/home/agent/drive"}), reasonWorkspaceTargetInvalid},
		{"drive path with the drive overlaps it", withDrive(sels(client.WorkspaceSelection{WorkspaceID: a, Target: "/home/agent/drive/x"})), reasonWorkspaceTargetOverlap},
		{"drives root is reserved", sels(client.WorkspaceSelection{WorkspaceID: a, Target: "/home/agent/drives/x"}), reasonWorkspaceTargetInvalid},
		{"shared root is reserved", sels(client.WorkspaceSelection{WorkspaceID: a, Target: "/home/agent/shared"}), reasonWorkspaceTargetInvalid},
		{"empty repos is valid", sels(client.WorkspaceSelection{WorkspaceID: a, Repos: repos()}), ""},
		{"repo listed twice", sels(client.WorkspaceSelection{WorkspaceID: a, Repos: repos(client.RepoSelection{Repo: "x/y"}, client.RepoSelection{Repo: "x/y", Ref: "dev"})}), reasonRunRefInvalid},
		{"empty repo", sels(client.WorkspaceSelection{WorkspaceID: a, Repos: repos(client.RepoSelection{})}), reasonRunRefInvalid},
		{"option-like ref", sels(client.WorkspaceSelection{WorkspaceID: a, Repos: repos(client.RepoSelection{Repo: "x/y", Ref: "--upload-pack=sh"})}), reasonRunRefInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := workspaceTargetsRefusal(tc.req)
			switch {
			case tc.reason == "" && got != nil:
				t.Fatalf("refused: %+v", got.body)
			case tc.reason != "" && (got == nil || got.body.Reason != tc.reason):
				t.Fatalf("refusal = %+v, want %s", got, tc.reason)
			}
		})
	}
}

// TestRunRefShape pins validRunRef: nothing git could read as an option or a
// revision expression gets through to clone_one's `git fetch origin "$ref"`.
func TestRunRefShape(t *testing.T) {
	for _, ref := range []string{"-x", "--upload-pack=touch /tmp/p", "a..b", "x@{1}", "a b", "a\tb", "a\x01b", "a~1", "a^", "a:b", "a?", "a*", "a[", `a\b`,
		"dir/", "x.lock", strings.Repeat("a", 256), "é"} {
		if validRunRef(ref) {
			t.Errorf("validRunRef(%q) = true, want refused", ref)
		}
	}
	for _, ref := range []string{"main", "release/1.2", "v1.2.3", "0123456789abcdef0123456789abcdef01234567", "feature/x-y_z", strings.Repeat("a", 255)} {
		if !validRunRef(ref) {
			t.Errorf("validRunRef(%q) = false, want accepted", ref)
		}
	}
}

// TestTargetOverlapSharedChainIsBounded (fix-r4 L-1): the costliest shape the
// shared-carrier lists allow, nested targets carried by 32 workspaces each,
// every set distinct and sharing one carrier, placed deepest first so each
// encloses all placed before it. The 1 MiB request body bounds the chain near
// 1,000 targets.
//
// On this chain targetOverlapRefusal walks each path through a tree and, at the
// target's own node, merges its 32 carriers with those of every target already
// placed below it (none is disjoint, since all share one carrier): depth² cheap
// steps. targetOverlapRefusalPairwise, the oracle above, compares every two
// targets' paths and carrier lists: depth² costly steps. The bound is relative to
// one oracle run on the same chain, so a busy runner and the CI legs' race and
// atomic-coverage instrumentation slow both sides alike: a wall-clock bound alone
// failed at 5.3 s and 5.7 s on hosted CI. Measured outside CI, the check takes 0.03
// of the oracle's time plain, 0.07 with -race and 0.22 with -race and atomic
// coverage; a check that degrades to a pairwise scan takes about 1. The bound is
// 0.5. The absolute ceiling is only a backstop.
func TestTargetOverlapSharedChainIsBounded(t *testing.T) {
	const depth, maxShare = 1000, 0.5
	var targets []runTarget
	for d := depth; d > 0; d-- {
		set := make([]string, 0, 32)
		for i := 0; i < 31; i++ {
			set = append(set, fmt.Sprint("d", d, "-", i))
		}
		set = append(set, "common")
		targets = append(targets, shared(set[0], set, "acme/web", "/home/agent"+strings.Repeat("/c", d)))
	}
	start := time.Now()
	if got := targetOverlapRefusalPairwise(targets); got != nil {
		t.Fatalf("the oracle refused: %+v", got.body)
	}
	oracle := max(time.Since(start), time.Microsecond)
	// The best of three runs of the check: a load spike can only slow a run.
	best := time.Hour
	for range 3 {
		start = time.Now()
		if got := targetOverlapRefusal(targets); got != nil {
			t.Fatalf("refused: %+v", got.body)
		}
		best = min(best, time.Since(start))
	}
	share := float64(best) / float64(oracle)
	t.Logf("a chain of %d shared targets took %v at best, %.2f of the pairwise oracle's %v", depth, best, share, oracle)
	if share > maxShare {
		t.Errorf("a chain of %d shared targets took %.2f of the pairwise oracle's time, want at most %.1f", depth, share, maxShare)
	}
	if best > 30*raceSlowdown*time.Second {
		t.Errorf("a chain of %d shared targets took %v", depth, best)
	}
}
