// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package foldersync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// maxConflictCopies is how many conflict copy names one file may take in its directory.
const maxConflictCopies = 9

// unsynced counts rel among the sandbox's changes not brought back, once.
func (r *Report) unsynced(rel string) {
	k := rel + "\x00unsynced"
	if r.seenSet[k] {
		return
	}
	r.seenSet[k] = true
	r.Unsynced++
	r.UnsyncedPaths = append(r.UnsyncedPaths, rel)
}

// notPreserved marks the report not preserved, keeping the first reason.
func (r *Report) notPreserved(why string) {
	if r.NotPreserved == "" {
		r.NotPreserved = why
	}
}

// keptFailed is pathFailed for a change the laptop must keep. On a runner pass, a failure also
// counts rel as not brought back and marks the report not preserved, whether or not it ends the
// pass: one that does not keeps its refusal, so an older server still shows it, and one that does
// is still returned, for the pass to cut. `wardyn sync` keeps pathFailed alone.
func (sy *Syncer) keptFailed(ctx context.Context, rep *Report, rel, what string, err error) error {
	aerr := sy.pathFailed(ctx, rep, rel, what, err)
	if sy.Opts.RunnerPass {
		rep.unsynced(rel)
		rep.notPreserved(what + " " + rel + ": " + err.Error())
	}
	return aerr
}

// conflictNames are the names a sandbox copy of rel may take on the laptop, in order:
// "<base> (sandbox conflict <tag>)<ext>", then "... <tag> 2)<ext>" up to maxConflictCopies.
func conflictNames(rel, tag string) []string {
	dir, name := path.Split(rel)
	ext := path.Ext(name)
	if ext == name {
		ext = ""
	}
	base := strings.TrimSuffix(name, ext)
	names := make([]string, 0, maxConflictCopies)
	for i := 1; i <= maxConflictCopies; i++ {
		n := ""
		if i > 1 {
			n = fmt.Sprintf(" %d", i)
		}
		names = append(names, dir+base+" (sandbox conflict "+tag+n+")"+ext)
	}
	return names
}

// conflict is a runner pass's file that both sides changed, or that a pass after a recovered
// record finds on both. Two copies holding the same bytes are in step: once the laptop's file and
// its directories are synced they are recorded (recordKept), and nothing is copied or pushed.
// Otherwise the laptop's copy wins, but only once the sandbox's is kept on the laptop as a conflict
// copy. A pass that does not pull touches neither side; a pass
// back that cannot keep the copy touches neither side and counts the file as not brought back.
func (sy *Syncer) conflict(ctx context.Context, rel string, l syncFile, r os.FileInfo, rep *Report, pulled *int64) error {
	rsum, tmpName, tmp, ok, err := sy.sandboxSum(ctx, rel, l.side.Size, r, rep, pulled)
	if tmp != nil {
		defer removeIn(sy.Root, tmpName) // after an install it names nothing
		defer tmp.Close()
	}
	if !ok {
		rep.Conflicts = append(rep.Conflicts, rel)
		rep.unsynced(rel)
		rep.notPreserved("keep the sandbox copy of " + rel + ": not kept")
		return err
	}
	if rsum != nil {
		// The bytes compared are the bytes synced: an earlier write may be visible but not on the disk.
		kept, err := sy.recordKept(rel, remoteSide(r), func(f *os.File, fi os.FileInfo) bool {
			sum, ok := sumOf(f, fi.Size())
			return ok && fi.Size() == r.Size() && bytes.Equal(sum, rsum)
		})
		if err != nil {
			return sy.keptFailed(ctx, rep, rel, "keep the local file", err)
		}
		if kept {
			sy.listFirstPart(rep, rel)
			if tmp != nil { // nothing was brought back: the budget is for the files still owed
				*pulled -= r.Size()
				rep.BytesIn -= r.Size()
			}
			return nil
		}
	}
	rep.Conflicts = append(rep.Conflicts, rel)
	if !sy.Opts.Pull {
		return nil
	}
	kept, err := sy.keepConflict(ctx, rel, r, tmpName, tmp, rep, pulled)
	if !kept {
		rep.unsynced(rel)
		if sy.Opts.RunnerPass {
			rep.notPreserved("keep the sandbox copy of " + rel + ": not kept")
		}
		return err
	}
	return sy.push(ctx, rel, l, r, rep)
}

// listedConflict is a conflict a pass only lists. A runner pass back keeps the sandbox's copy as a
// conflict copy (keepConflict); one it cannot keep is not brought back and not preserved.
func (sy *Syncer) listedConflict(ctx context.Context, rel string, r os.FileInfo, rep *Report, pulled *int64) error {
	rep.Conflicts = append(rep.Conflicts, rel)
	if !sy.Opts.RunnerPass || !sy.Opts.Pull {
		return nil
	}
	kept, err := sy.keepConflict(ctx, rel, r, "", nil, rep, pulled)
	if !kept {
		rep.unsynced(rel)
		rep.notPreserved("keep the sandbox copy of " + rel + ": not kept")
	}
	return err
}

// sandboxSum is the sha256 of the sandbox's rel when both sides list the same size, else nil. The file is
// read from the sandbox at most once in a pass: a copy an earlier pass kept is summed where it is, and a
// pass that pulls fetches the file into a temp, returned for keepConflict to install if the sides differ.
// Only a file over the pull budget is summed as it streams: it cannot be kept in this pass anyway.
// ok is false for a fetch that failed, with its refusal in rep or its error.
func (sy *Syncer) sandboxSum(ctx context.Context, rel string, lsize int64, r os.FileInfo, rep *Report, pulled *int64) (sum []byte, tmpName string, tmp *os.File, ok bool, err error) {
	if lsize != r.Size() {
		return nil, "", nil, true, nil
	}
	if name, ok := sy.keptCopy(rel, r); ok {
		sum, _ := fileSum(sy.Root, name)
		return sum, "", nil, true, nil
	}
	if !sy.Opts.Pull || r.Size() > sy.pullAllowed(*pulled) {
		return sy.remoteSum(rel, r.Size()), "", nil, true, nil
	}
	tmpName, tmp, err = sy.fetch(ctx, rel, rel, r, 0o644, rep, pulled)
	if tmp == nil {
		return nil, "", nil, false, err
	}
	if fi, serr := tmp.Stat(); serr == nil && fi.Size() == r.Size() {
		if got, ok := sumOf(tmp, fi.Size()); ok {
			sum = got
		}
	}
	return sum, tmpName, tmp, true, nil
}

// remoteSum is the sha256 of the sandbox's rel, nil unless all size bytes were read.
func (sy *Syncer) remoteSum(rel string, size int64) []byte {
	f, err := sy.Client.Open(path.Join(sy.Opts.Remote, rel))
	if err != nil {
		return nil
	}
	defer f.Close()
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, size)); err != nil || n != size {
		return nil
	}
	return h.Sum(nil)
}

// keptCopy is the conflict copy an earlier pass kept of the sandbox's rel as r lists it, if it is still
// the file that pass installed.
func (sy *Syncer) keptCopy(rel string, r os.FileInfo) (string, bool) {
	k, ok := sy.State.Kept[rel]
	if !ok || k.Remote != remoteSide(r) {
		return "", false
	}
	fi, err := lstatIn(sy.Root, k.Name)
	return k.Name, err == nil && fi.Mode().IsRegular() && localSide(fi) == k.Local
}

// keepConflict keeps the sandbox's rel at the first free conflict copy name, durably, never
// replacing a file; a name already holding the same bytes counts as kept. It reports whether the
// copy is kept and proven durable. tmp is the file already fetched (sandboxSum), or nil to fetch it here. A
// copy an earlier pass kept is not fetched again, so retries spend the pull budget on the files still owed.
func (sy *Syncer) keepConflict(ctx context.Context, rel string, r os.FileInfo, tmpName string, tmp *os.File, rep *Report, pulled *int64) (bool, error) {
	if _, ok := sy.keptCopy(rel, r); ok {
		return true, nil
	}
	names := conflictNames(rel, sy.Opts.RunTag)
	for _, n := range names {
		if syncNamesIgnoreFile(n) || sy.ig.orgDenied(n, false) || (sy.Opts.Credential != nil && sy.Opts.Credential(n)) {
			rep.refuse(rel, "the conflict copy's name is not allowed")
			return false, nil
		}
	}
	if err := syncCheckLocal(sy.Root, names[0]); err != nil {
		rep.refuse(rel, "keep the sandbox copy: "+err.Error())
		return false, nil
	}
	if tmp == nil {
		var err error
		if tmpName, tmp, err = sy.fetch(ctx, rel, names[0], r, 0o644, rep, pulled); tmp == nil {
			return false, err
		}
	}
	// The sides are read before the install checks or places the bytes, so an edit of the copy after that shows.
	tfi, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		_ = removeIn(sy.Root, tmpName)
		return false, sy.keptFailed(ctx, rep, rel, "keep the sandbox copy", err)
	}
	taken := map[string]Side{}
	for _, n := range names {
		if fi, err := lstatIn(sy.Root, n); err == nil {
			taken[n] = localSide(fi)
		}
	}
	name, err := installDurable(sy.Root, sy.dirs, tmp, tmpName, InstallNew, names...)
	if err != nil {
		if errors.Is(err, errNamesTaken) {
			rep.refuse(rel, fmt.Sprintf("all %d conflict copy names are taken", maxConflictCopies))
			return false, nil
		}
		return false, sy.keptFailed(ctx, rep, rel, "keep the sandbox copy", err)
	}
	side, existed := taken[name]
	if !existed {
		side = localSide(tfi)
	}
	// The caller may now replace the sandbox's file: only with its bytes still in the copy.
	if fi, err := lstatIn(sy.Root, name); err != nil || !fi.Mode().IsRegular() || localSide(fi) != side {
		rep.refuse(rel, "the conflict copy changed while it was being kept")
		return false, nil
	}
	if sy.State.Kept == nil {
		sy.State.Kept = map[string]KeptCopy{}
	}
	sy.State.Kept[rel] = KeptCopy{Remote: remoteSide(r), Name: name, Local: side}
	sy.listFirstPart(rep, rel)
	if !existed { // a copy already there is no progress, or a retry could count it forever
		rep.Kept = append(rep.Kept, rel)
	}
	return true, nil
}
