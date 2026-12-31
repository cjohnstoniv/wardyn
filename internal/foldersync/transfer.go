// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package foldersync

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"
)

// uploadTempPrefix starts the name of a file push is still sending, beside the file it will replace.
const uploadTempPrefix = ".wardyn-sync-up-"

const reasonUploadTemp = "a name sync keeps for its own uploads"

func isUploadTemp(name string) bool {
	id, ok := strings.CutPrefix(name, uploadTempPrefix)
	return ok && isStateTempID(id)
}

// removeCutUploads removes the temp files earlier pushes of this state left in the sandbox when their
// connection was lost. Only recorded ones: a file that merely has such a name is never removed.
func (sy *Syncer) removeCutUploads() {
	sy.State.CutUploads = slices.DeleteFunc(sy.State.CutUploads, func(rel string) bool {
		err := sy.Client.Remove(path.Join(sy.Opts.Remote, rel))
		return err == nil || errors.Is(err, fs.ErrNotExist)
	})
}

// push sends the laptop's rel through a temp file beside it in the sandbox, renamed over the
// sandbox's copy only once the whole file is there, at the size the walk listed and unchanged while it
// was read. A push that fails or is cut off leaves the sandbox's copy as it was. So does one that finds
// the sandbox's copy is no longer was, the one the walk listed (nil: none): the agent wrote it since, and
// the path is listed as a conflict for the next pass to decide.
func (sy *Syncer) push(ctx context.Context, rel string, l syncFile, was os.FileInfo, rep *Report) error {
	f, err := openIn(sy.Root, rel, os.O_RDONLY, 0)
	if err != nil {
		rep.refuse(rel, "unreadable: "+err.Error())
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		rep.refuse(rel, "changed while syncing")
		return nil
	}
	if lstat, err := lstatIn(sy.Root, rel); err != nil || !os.SameFile(lstat, fi) {
		rep.refuse(rel, "symlink")
		return nil
	}
	dst := path.Join(sy.Opts.Remote, rel)
	if err := sy.Client.MkdirAll(path.Dir(dst)); err != nil {
		return sy.pathFailed(ctx, rep, rel, "create the directory in the sandbox", err)
	}
	if ok, err := sy.asWalked(ctx, rel, was, rep); !ok {
		return err
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	tmp := path.Join(path.Dir(dst), uploadTempPrefix+hex.EncodeToString(id[:]))
	cut := func() { sy.State.CutUploads = append(sy.State.CutUploads, path.Join(path.Dir(rel), path.Base(tmp))) }
	out, err := sy.Client.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		if Abort(ctx, err) {
			cut() // the file may be there: only the reply was lost
		}
		return sy.pathFailed(ctx, rep, rel, "write in the sandbox", err)
	}
	placed := false
	defer func() {
		if !placed && sy.Client.Remove(tmp) != nil {
			cut()
		}
	}()
	_ = sy.Client.Chmod(tmp, l.mode.Perm())
	n, err := io.Copy(out, io.LimitReader(f, l.side.Size))
	rep.BytesOut += n
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return sy.pathFailed(ctx, rep, rel, "write in the sandbox", err)
	}
	if after, err := f.Stat(); err != nil || n != l.side.Size || n != after.Size() || localSide(after) != localSide(fi) {
		rep.refuse(rel, "changed while syncing")
		return nil
	}
	mt := time.Unix(0, l.side.MTime)
	_ = sy.Client.Chtimes(tmp, mt, mt)
	// Read before the rename: read after it, an edit the agent makes at once would be recorded as the file sent.
	sent, err := sy.Client.Stat(tmp)
	if err != nil {
		return sy.pathFailed(ctx, rep, rel, "stat in the sandbox", err)
	}
	if ok, err := sy.asWalked(ctx, rel, was, rep); !ok {
		return err
	}
	if err := sy.Client.PosixRename(tmp, dst); err != nil {
		return sy.pathFailed(ctx, rep, rel, "replace in the sandbox", err)
	}
	placed = true
	sy.State.Files[rel] = FileSeen{Local: l.side, Remote: remoteSide(sent), Sent: true}
	rep.Pushed = append(rep.Pushed, rel)
	return nil
}

// asWalked reports whether the sandbox's rel is still was, the entry the walk listed (nil: none). When it
// is not, rel is listed as a conflict, or refused if something other than a file is there now.
func (sy *Syncer) asWalked(ctx context.Context, rel string, was os.FileInfo, rep *Report) (bool, error) {
	fi, err := sy.Client.Lstat(path.Join(sy.Opts.Remote, rel))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil // nothing there to lose
	case err != nil:
		return false, sy.pathFailed(ctx, rep, rel, "stat in the sandbox", err)
	case !fi.Mode().IsRegular():
		rep.refuse(rel, "a sandbox entry that is not a regular file is in the way")
		return false, nil
	case was != nil && remoteSide(fi) == remoteSide(was):
		return true, nil
	}
	if !slices.Contains(rep.Conflicts, rel) {
		rep.Conflicts = append(rep.Conflicts, rel)
	}
	if sy.Opts.RunnerPass && sy.Opts.Pull {
		rep.unsynced(rel)
		rep.notPreserved("keep the sandbox copy of " + rel + ": it changed during the pass")
	}
	return false, nil
}

// pull writes a sandbox file onto the laptop: never through a symlink, never
// over anything but the regular file the walk listed, and never with an exec
// bit. The bytes counted against the budget are the bytes read and kept, not the
// size the sandbox listed.
func (sy *Syncer) pull(ctx context.Context, rel string, r os.FileInfo, walked *syncFile, rep *Report, pulled *int64) error {
	if syncNamesIgnoreFile(rel) {
		rep.refuse(rel, "ignore file")
		return nil
	}
	if err := syncCheckLocal(sy.Root, rel); err != nil {
		rep.refuse(rel, err.Error())
		return nil
	}
	if fi, err := lstatIn(sy.Root, rel); err == nil {
		switch {
		case walked == nil:
			rep.refuse(rel, "a local entry by another spelling is in the way")
			return nil
		case !fi.Mode().IsRegular():
			rep.refuse(rel, "a local entry that is not a regular file is in the way")
			return nil
		}
	}
	mode := fs.FileMode(0o644)
	if walked != nil {
		mode = walked.mode.Perm() &^ 0o111
	}
	var (
		tmpName string
		tmp     *os.File
		now     os.FileInfo
		err     error
	)
	for try := 1; ; try++ {
		if tmpName, tmp, now, err = sy.fetchListed(ctx, rel, rel, r, mode, rep, pulled); tmp != nil || now == nil {
			break
		}
		if try == pullTries || rep.discarded > sy.Opts.MaxPullBytes || !now.Mode().IsRegular() {
			sy.refuseChanged(rep, rel, "changed while syncing")
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pullRetryWait):
		}
		r = now
	}
	if tmp == nil {
		return err
	}
	r = now // the listing the bytes match, which a read of a grown file may have moved on from r
	defer removeIn(sy.Root, tmpName)
	defer tmp.Close()
	// Synced before the re-check, so a save made while the bytes reach the disk is still seen.
	if err := syncTemp(tmp); err != nil {
		return sy.keptFailed(ctx, rep, rel, "replace the local file", err)
	}
	if !sy.unchangedLocally(rel, walked) {
		return sy.listedConflict(ctx, rel, r, rep, pulled)
	}
	tfi, err := tmp.Stat()
	if err != nil {
		return sy.keptFailed(ctx, rep, rel, "replace the local file", err)
	}
	if err := sy.installPulled(tmp, tmpName, rel, walked, localSide(tfi)); errors.Is(err, errSavedLocally) {
		return sy.listedConflict(ctx, rel, r, rep, pulled)
	} else if err != nil {
		return sy.keptFailed(ctx, rep, rel, "replace the local file", err)
	}
	// Recorded only if the file in place is still the one installed: a save just after it wins.
	kept, err := sy.recordKept(rel, remoteSide(r), func(_ *os.File, fi os.FileInfo) bool { return localSide(fi) == localSide(tfi) })
	if err != nil {
		return sy.keptFailed(ctx, rep, rel, "keep the local file", err)
	}
	if !kept {
		return sy.listedConflict(ctx, rel, r, rep, pulled)
	}
	sy.listFirstPart(rep, rel)
	rep.Pulled = append(rep.Pulled, rel)
	return nil
}

// unchangedLocally re-checks the target just before it is replaced: it must
// still be the file the walk saw, or still absent. A developer's save made
// after the walk wins.
func (sy *Syncer) unchangedLocally(rel string, walked *syncFile) bool {
	fi, err := lstatIn(sy.Root, rel)
	if walked == nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return err == nil && fi.Mode().IsRegular() && localSide(fi) == walked.side
}

// pullTries is how often a pull reads a file the sandbox keeps changing, pullRetryWait apart.
const (
	pullTries     = 3
	pullRetryWait = 200 * time.Millisecond
)

// refuseChanged lists rel, not brought back whole because the sandbox changed it while it was read.
func (sy *Syncer) refuseChanged(rep *Report, rel, reason string) {
	rep.refuse(rel, reason)
	if sy.Opts.RunnerPass {
		rep.unsynced(rel)
		rep.notPreserved("bring back " + rel + ": it changed while it was read")
	}
}

// listFirstPart lists rel, whose bytes are now on the laptop, if the sandbox had appended to it by the time they
// were read. A write a local save stopped brought nothing back, and is not listed here.
func (sy *Syncer) listFirstPart(rep *Report, rel string) {
	if rep.growing[rel] {
		sy.refuseChanged(rep, rel, "still growing: only its first part was brought back")
	}
}

// fetch is fetchListed for a caller that records r: a file that did not stay as listed is refused.
func (sy *Syncer) fetch(ctx context.Context, rel, dst string, r os.FileInfo, mode fs.FileMode, rep *Report, pulled *int64) (string, *os.File, error) {
	tmpName, tmp, now, err := sy.fetchListed(ctx, rel, dst, r, mode, rep, pulled)
	if tmp == nil && now != nil {
		sy.refuseChanged(rep, rel, "changed while syncing")
	}
	return tmpName, tmp, err
}

// fetchListed copies the sandbox's rel into a new temp file beside dst, with mode and the sandbox's
// mtime, within the pull budget. The reads that are thrown away have as much again. A nil file is a refusal
// (in rep), the returned error, or a file that shrank or changed since r listed it, returned as now.
// With a file, now is the listing to record it by: the one after the read when it has the size read, else r.
func (sy *Syncer) fetchListed(ctx context.Context, rel, dst string, r os.FileInfo, mode fs.FileMode, rep *Report, pulled *int64) (_ string, _ *os.File, now os.FileInfo, _ error) {
	allowed := sy.pullAllowed(*pulled)
	switch {
	case r.Size() > MaxPullFile:
		rep.refuse(rel, fmt.Sprintf("too large (over %d bytes)", MaxPullFile))
		return "", nil, nil, nil
	case r.Size() > allowed || rep.discarded > sy.Opts.MaxPullBytes:
		rep.refuse(rel, "over --max-pull-bytes for this pass")
		return "", nil, nil, nil
	}
	if err := mkdirAllIn(sy.Root, path.Dir(dst), 0o755); err != nil { // the install syncs every directory above dst
		return "", nil, nil, sy.keptFailed(ctx, rep, rel, "create the local directory", err)
	}
	src, err := sy.Client.Open(path.Join(sy.Opts.Remote, rel))
	if err != nil {
		return "", nil, nil, sy.keptFailed(ctx, rep, rel, "read in the sandbox", err)
	}
	defer src.Close()
	tmpName, tmp, err := sy.localTemp(dst)
	if err != nil {
		return "", nil, nil, sy.keptFailed(ctx, rep, rel, "create a local temp file", err)
	}
	n, err := copyToLaptop(tmp, io.LimitReader(src, allowed+1))
	rep.BytesIn += n
	var serr error
	if err == nil && n <= allowed {
		now, serr = sy.Client.Lstat(path.Join(sy.Opts.Remote, rel))
	}
	switch {
	case err != nil:
		err = sy.keptFailed(ctx, rep, rel, "copy into the laptop", err) // the read or the write
	case n > allowed:
		rep.refuse(rel, "larger than listed and over the pull limit")
	case serr != nil:
		err = sy.keptFailed(ctx, rep, rel, "stat in the sandbox", serr)
	case !now.Mode().IsRegular() || (n != r.Size() || remoteSide(now) != remoteSide(r)) && !sy.grewOnly(rel, tmp, n, r, now):
		// Short or rewritten since it was listed: the bytes may be part of a file. A cancel cuts the check's own
		// read, which says nothing about the file.
		if cerr := ctx.Err(); cerr != nil {
			now, err = nil, sy.keptFailed(ctx, rep, rel, "check the copy of", cerr)
		}
	default:
		if err = tmp.Chmod(mode); err != nil {
			now, err = nil, sy.keptFailed(ctx, rep, rel, "set the local mode", err)
			break
		}
		rep.growing[rel] = n < now.Size() // listed by listFirstPart once these bytes are on the laptop
		if n != now.Size() {
			now = r
		}
		_ = chtimesIn(sy.Root, tmpName, now.ModTime(), now.ModTime())
		*pulled += n
		return tmpName, tmp, now, nil
	}
	_ = tmp.Close()
	_ = removeIn(sy.Root, tmpName)
	rep.discarded += n
	return "", nil, now, err
}

// grewOnly reports whether rel, listed as r and now as now, was only appended to, as a log is: the n
// bytes read into tmp are at least those listed and are still its first n. No bytes at all is no such
// part: an empty file is never installed for one that has since been written.
func (sy *Syncer) grewOnly(rel string, tmp *os.File, n int64, r, now os.FileInfo) bool {
	if n == 0 || n < r.Size() || now.Size() <= r.Size() || now.Size() < n {
		return false
	}
	sum, ok := sumOf(tmp, n)
	return ok && bytes.Equal(sum, sy.remoteSum(rel, n))
}

// pullAllowed is the most bytes one more file may bring back in a pass that already pulled so many.
func (sy *Syncer) pullAllowed(pulled int64) int64 {
	return min(int64(MaxPullFile), sy.Opts.MaxPullBytes-pulled)
}

// localTemp creates an exclusive 0600 temp file beside rel.
func (sy *Syncer) localTemp(rel string) (string, *os.File, error) {
	return createTemp(sy.Root, path.Dir(rel), ".wardyn-sync-", "")
}
