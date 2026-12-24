// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package recording provides storage and HTTP serving of asciicast session
// recordings produced by wardyn-rec. Store is intentionally minimal so the
// fs-backed implementation can later be replaced by object storage without
// touching callers.
//
// Security constraints:
//   - All path construction goes through safeRunPath, which rejects any runID
//     containing path separators or dot-sequences (path-traversal prevention).
//   - Reads open through os.OpenRoot and Root.Open because shared-mount writers can create symlinks;
//     lexical validation alone cannot keep reads inside the recording directory.
//   - OpenCast returns (nil, ErrNotFound) for absent recordings so callers can
//     distinguish "never recorded" from storage errors.
package recording

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sys/unix"
)

// ErrNotFound is returned by OpenCast when no recording exists for the run.
var ErrNotFound = errors.New("recording: not found")

// ErrErased refuses access to a run whose recordings were durably erased.
var ErrErased = errors.New("recording: erased")

// ErrReadBusy refuses an open of a cast while the store's read slots are all held. It is a wait, not
// a fault: the replay handler answers it 503 with a Retry-After.
var ErrReadBusy = errors.New("recording: too many casts are open for reading")

// Store is the recording persistence contract.
//
// SaveCast persists the asciicast bytestream from r under runID, replacing
// any prior recording; safe for concurrent saves of different runIDs.
//
// SaveCastNamed persists under a composite key "<runID>~<suffix>" (e.g. an
// interactive attach session id) so it does not clobber the batch run's cast
// (keyed by bare runID). Same path guardrails as runID; an empty suffix is
// equivalent to SaveCast.
//
// OpenCast returns a ReadCloser (caller closes it) or ErrNotFound. The key is
// either a bare runID or a "<runID>~<suffix>" composite. A store that buffers a
// cast may answer ErrReadBusy instead of opening one more.
//
// StatAndTail reports a key's size and its last tailBytes without returning
// the whole payload; tailBytes clamps to size when the cast is smaller.
// ErrNotFound on the same terms as OpenCast.
//
// Save, open and stat return ErrErased after a run is erased. A key belongs to
// the run before its first "~", including keys passed directly to SaveCast.
// Already-open readers may retain bytes; erasure does not revoke them.
type Store interface {
	SaveCast(ctx context.Context, runID string, r io.Reader) error
	SaveCastNamed(ctx context.Context, runID, suffix string, r io.Reader) error
	OpenCast(ctx context.Context, key string) (io.ReadCloser, error)
	StatAndTail(ctx context.Context, key string, tailBytes int64) (size int64, tail []byte, err error)
}

// castSep separates the run id from a session suffix. Chosen as '~': it is
// filesystem-safe, not a path separator, and rejected by safeRunPath's
// traversal checks like any other key character.
const castSep = "~"

// CastKey builds the composite cast key for a run + optional session suffix.
// An empty suffix yields the bare runID (the batch-run cast key).
func CastKey(runID, suffix string) string {
	if suffix == "" {
		return runID
	}
	return runID + castSep + suffix
}

// validSuffix rejects a suffix that could misaddress a cast: one containing
// castSep would let a composite key collide with a different run/suffix pair.
// Shared by every Store's SaveCastNamed so acceptance is identical no matter
// which backend WARDYN_RECORDING_STORE selects.
func validSuffix(suffix string) error {
	if strings.ContainsAny(suffix, "/\\\x00"+castSep) || strings.Contains(suffix, "..") {
		return errors.New("recording: invalid session suffix")
	}
	return nil
}

// FSStore is a filesystem-backed Store. Each recording is stored as
// <root>/<runID>.cast. The root directory is created on first use.
type FSStore struct {
	root string
}

// NewFSStore returns an FSStore that persists casts under root. The directory
// is created with mode 0o750 if it does not exist.
func NewFSStore(root string) (*FSStore, error) {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	return &FSStore{root: root}, nil
}

// SaveCastNamed writes the asciicast stream to <root>/<runID>~<suffix>.cast
// atomically. An empty suffix is equivalent to SaveCast. Both runID and the
// composite key are checked by safeRunPath, failing closed on any
// path-traversal attempt in either component.
func (s *FSStore) SaveCastNamed(ctx context.Context, runID, suffix string, r io.Reader) error {
	if err := validSuffix(suffix); err != nil {
		return err
	}
	return s.SaveCast(ctx, CastKey(runID, suffix), r)
}

// SaveCast writes the asciicast stream to <root>/<runID>.cast atomically (write
// to a temp file then rename). Fails closed on any path-traversal attempt.
func (s *FSStore) SaveCast(ctx context.Context, key string, r io.Reader) error {
	return s.saveFile(ctx, key, ".cast", r, false)
}

// SaveRecordingFile preserves wardyn-rec's shared-volume .cast/.log filename
// and existing-file permissions/ownership while applying the same run fence as
// SaveCast. Its final local copy retains the fallback's in-place overwrite.
func (s *FSStore) SaveRecordingFile(ctx context.Context, name string, r io.Reader) error {
	ext := filepath.Ext(name)
	if ext != ".cast" && ext != ".log" {
		return errors.New("recording: expected a .cast or .log filename")
	}
	return s.saveFile(ctx, strings.TrimSuffix(name, ext), ext, r, true)
}

// tmpCastPrefix starts every staging file saveFile writes before its rename.
const tmpCastPrefix = ".tmp-cast-"

// stagingName is a fresh staging file name carrying key's run id, so erasing the run can find the file
// a failed save left behind. A run id too long for a file name (the 255-byte limit) is left out.
func stagingName(key string) string {
	run, _, _ := strings.Cut(key, castSep)
	if len(run) > 150 {
		return tmpCastPrefix + uuid.NewString()
	}
	return tmpCastPrefix + run + castSep + uuid.NewString()
}

func (s *FSStore) saveFile(ctx context.Context, key, ext string, r io.Reader, inPlace bool) error {
	if _, err := safeRunPath(s.root, key); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer root.Close()
	tmpName := stagingName(key)
	tmp, err := createStaging(ctx, root, key, tmpName)
	if err != nil {
		return err
	}
	defer root.Remove(tmpName)
	defer tmp.Close()
	// No size cap here, unlike the database store: the masked-log cut the upload handler applies
	// (maskCutMarker) is what bounds a plain log, and a cast the handler never cuts is stored whole.
	size, err := io.Copy(tmp, contextReader{ctx, r})
	if err != nil {
		return err
	}
	lock, err := lockFSRun(ctx, root, key)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := checkFSErased(root, key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A save with a guard (WithSaveGuard) asks it under the run's lock, around the write.
	guard := saveGuardOf(ctx)
	if guard != nil {
		write, err := guard.Admit(ctx, nil, func() (bool, error) { return sameFile(root, key+ext, tmp) })
		if err != nil || !write {
			return err
		}
	}
	placed := func() {}
	if guard != nil {
		placed = guard.Placed
	}
	if rep := saveReportOf(ctx); rep != nil {
		replaced := replacedFile(root, key+ext, tmp, size)
		next := placed
		placed = func() { *rep = replaced; next() }
	}
	if err := placeStaged(ctx, root, key+ext, tmpName, tmp, inPlace, placed); err != nil {
		return err
	}
	if guard != nil {
		return guard.Written(ctx, nil)
	}
	return nil
}

// FenceRun — see RunFence.
func (s *FSStore) FenceRun(ctx context.Context, runID string, fn func(pgx.Tx) error) error {
	if _, err := safeRunPath(s.root, runID); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer root.Close()
	lock, err := lockFSRun(ctx, root, runID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRunLock, err)
	}
	defer lock.Close()
	return fn(nil)
}

// placeStaged puts the staged file tmp in name's place: renamed over it, or copied into it in place. It calls placed
// (SaveGuard.Placed) once name holds all of the staged bytes, whatever it returns after that: an in-place copy that
// fails part way leaves name truncated or partial, and does not call it.
func placeStaged(ctx context.Context, root *os.Root, name, tmpName string, tmp *os.File, inPlace bool, placed func()) error {
	if inPlace {
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return copyRecordingFile(ctx, root, name, tmp, placed)
	}
	// The 204 acknowledges a recording, so make it durable: the bytes before the rename, the
	// directory entry after it, or a host crash can leave the acknowledged cast empty or missing.
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmpName, name); err != nil {
		return err
	}
	placed()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	// The cast is stored once the rename returns. Some filesystems (FUSE, 9p, older CIFS) cannot fsync
	// a directory and answer EINVAL or ENOTSUP; that must not turn a stored cast into an error.
	return syncDirTolerant(dir)
}

// sameFile reports whether root's file name holds exactly what staged does; false when there is no such file.
func sameFile(root *os.Root, name string, staged *os.File) (bool, error) {
	cur, err := root.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer cur.Close()
	ci, err := cur.Stat()
	if err != nil {
		return false, err
	}
	si, err := staged.Stat()
	if err != nil || ci.Size() != si.Size() {
		return false, err
	}
	a, b := make([]byte, 32<<10), make([]byte, 32<<10)
	for off := int64(0); off < si.Size(); off += int64(len(a)) {
		n := min(int64(len(a)), si.Size()-off)
		if _, err := cur.ReadAt(a[:n], off); err != nil {
			return false, err
		}
		if _, err := staged.ReadAt(b[:n], off); err != nil {
			return false, err
		}
		if !bytes.Equal(a[:n], b[:n]) {
			return false, nil
		}
	}
	return true, nil
}

// replacedFile is what placing staged, size bytes, as root's name replaces (SaveReport): nothing when there is no such
// entry or it is a file holding exactly staged's bytes. The bytes are compared only when the lengths are equal. For an
// entry other than a regular file (a link, say) no length is read (PrevBytes -1). It fails no save, since the save
// never read name before: an entry whose type cannot be read is not reported, and the rename decides; bytes that
// cannot be compared are reported replaced, since they cannot be shown to be the same.
func replacedFile(root *os.Root, name string, staged *os.File, size int64) SaveReport {
	cur, err := root.Lstat(name)
	if err != nil {
		return SaveReport{}
	}
	if !cur.Mode().IsRegular() {
		return SaveReport{Replaced: true, PrevBytes: -1, Bytes: size}
	}
	if cur.Size() == size {
		if same, err := sameFile(root, name, staged); err == nil && same {
			return SaveReport{}
		}
	}
	return SaveReport{Replaced: true, PrevBytes: cur.Size(), Bytes: size}
}

// createStaging makes saveFile's staging file under key's run lock, after the erasure check, and
// releases the lock before the body streams into it. A save that comes after an erasure then names no
// new file of the run and reads none of its body, so a crash mid-upload cannot leave one; an erasure that
// comes after the file is made finds it by name and removes it (removeRunFiles).
func createStaging(ctx context.Context, root *os.Root, key, name string) (*os.File, error) {
	lock, err := lockFSRun(ctx, root, key)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := checkFSErased(root, key); err != nil {
		return nil, err
	}
	return root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
}

// syncDir is the directory fsync saveFile makes after its rename; a variable so a test can answer
// the way a filesystem that cannot sync a directory does.
var syncDir = func(dir *os.File) error { return dir.Sync() }

// syncDirTolerant is syncDir where a filesystem that cannot fsync a directory (FUSE, 9p, older CIFS)
// answers EINVAL or ENOTSUP: the change is made, so that is not a failure. Saves, erasure markers
// and deletes all take the same durability trade on such a filesystem.
func syncDirTolerant(dir *os.File) error {
	if err := syncDir(dir); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return nil
}

func copyRecordingFile(ctx context.Context, root *os.Root, name string, src *os.File, placed func()) error {
	// Replacing the inode would bypass write access and change owner/mode/ACL.
	// Only the prepared private file is copied while holding the erasure lock.
	dst, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o666)
	if err != nil {
		return err
	}
	defer dst.Close()
	info, err := dst.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.Join(err, errors.New("recording: not a regular file"))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := dst.Truncate(0); err != nil {
		return err
	}
	if _, err := copyInPlace(dst, contextReader{ctx, src}); err != nil {
		return err
	}
	placed()
	// The caller acknowledges the recording once this returns, so the bytes are durable first, as in the rename path.
	return errors.Join(syncFile(dst), dst.Close())
}

// copyInPlace is copyRecordingFile's copy into the file; a variable so a test can fail it part way.
var copyInPlace = io.Copy

// syncFile is the file fsync copyRecordingFile makes before it returns; a variable so a test can see it ran.
var syncFile = func(f *os.File) error { return f.Sync() }

// Sweep unlinks every cast (and wardyn-rec's .log fallback, and orphaned atomic-write temp file) directly
// under root whose mtime is older than olderThan, returning the count
// removed, then the lock files of runs with nothing left (sweepLocks), which are not counted. Deliberately not on the Store interface: retention is an
// fs-storage concern, so callers type-assert for it.
//
// Age is measured on ModTime, not birth time: the recordings directory is
// also mounted into agent containers for wardyn-rec's -out-dir fallback, so a
// cast may still be appended to and mtime keeps advancing — do not "improve"
// this to birth time.
func (s *FSStore) Sweep(olderThan time.Duration) (int, error) {
	// Bounded, as PGStore.Sweep is: the caller sweeps synchronously, so a run lock held for good must not
	// stall it. Timing out skips the rest of this sweep; the next one retries.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	ents, err := os.ReadDir(s.root)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-olderThan)
	removed := 0
	var errs []error
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || strings.HasSuffix(name, ".lock") || (!strings.HasSuffix(name, ".cast") && !strings.HasSuffix(name, ".log") && !strings.HasPrefix(name, tmpCastPrefix)) {
			continue
		}
		// A stat error means the entry vanished under us.
		info, ierr := e.Info()
		if ierr != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		sweepAfterStat(name)
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		gone, rerr := sweepExpired(ctx, root, name, cutoff)
		if rerr != nil {
			errs = append(errs, rerr)
			continue
		}
		if gone {
			removed++
		}
	}
	return removed, errors.Join(append(errs, sweepLocks(ctx, root, cutoff))...)
}

// sweepLocks unlinks the lock files older than cutoff of runs that have no file left here. It holds the lock it
// unlinks, and lockFSRun looks at the name again after it wins one, so a save that was waiting makes a new lock file.
func sweepLocks(ctx context.Context, root *os.Root, cutoff time.Time) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	ents, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, e := range ents {
		if ext := filepath.Ext(e.Name()); ext == ".cast" || ext == ".log" {
			kept[castRun(strings.TrimSuffix(e.Name(), ext))] = true
		}
	}
	var errs []error
	for _, e := range ents {
		run, isLock := strings.CutSuffix(e.Name(), ".lock")
		if !isLock || kept[run] || validKey(run) != nil {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() != 0 || !info.ModTime().Before(cutoff) {
			continue
		}
		lock, err := lockFSRun(ctx, root, run)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		removeRunLock(root, run)
		_ = lock.Close()
	}
	return errors.Join(errs...)
}

// sweepAfterStat runs between Sweep's first stat of name and its removal; a variable so a test can
// replace the cast in that window.
var sweepAfterStat = func(string) {}

// sweepExpired removes name if it is still older than cutoff. A cast or log is judged again under its
// run's lock: a save replaces it (rename) or rewrites it (in place) under that lock, so the first stat
// may be of the file the save has since replaced. A staging file is written outside the lock; one this
// old is a save that died, and removing it is all there is to do.
func sweepExpired(ctx context.Context, root *os.Root, name string, cutoff time.Time) (bool, error) {
	if !strings.HasPrefix(name, tmpCastPrefix) {
		lock, err := lockFSRun(ctx, root, strings.TrimSuffix(name, filepath.Ext(name)))
		if err != nil {
			return false, err
		}
		defer lock.Close()
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) || (err == nil && !info.ModTime().Before(cutoff)) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	if err := root.Remove(name); err != nil {
		return false, err
	}
	return true, nil
}

// RunDeleter durably fences a run before deleting all of its recordings.
// A successful erase prevents later saves, opens and stat calls across restart.
// A composite runID erases that exact key and its "~" descendants only.
type RunDeleter interface {
	DeleteRun(ctx context.Context, runID string) (int, error)
}

// ErrNoRunDeleter is the refusal of a store that cannot erase a run's recordings (recording_store_cannot_erase): without
// RunDeleter a person's erasure would drop the output derived from a recording before it learned the recording itself
// stays, so a store without it is never used to record.
var ErrNoRunDeleter = errors.New("recording_store_cannot_erase: the recording store cannot erase a run's recordings " +
	"(it does not implement recording.RunDeleter), so recording is refused: a person's erasure could not remove what it recorded")

// RequireRunDeleter answers ErrNoRunDeleter, naming the store's type, for a store that is not a RunDeleter.
func RequireRunDeleter(s Store) error {
	if _, ok := s.(RunDeleter); ok {
		return nil
	}
	return fmt.Errorf("%w; store type %T", ErrNoRunDeleter, s)
}

var _ RunDeleter = (*FSStore)(nil)

// DeleteRun installs a durable fence and removes the run's bare and suffixed
// casts, plus wardyn-rec's shared-volume .log fallback. Repeating it is safe.
func (s *FSStore) DeleteRun(ctx context.Context, key string) (int, error) {
	if _, err := safeRunPath(s.root, key); err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	lock, err := lockFSRun(ctx, root, key)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	if err := markFSErased(ctx, root, key); err != nil {
		return 0, err
	}
	// A composite key erases its own subtree only, so it leaves other keys' staging files alone.
	var stagedOf func(run string) bool
	if !strings.Contains(key, castSep) {
		stagedOf = func(run string) bool { return run == key }
	}
	n, err := removeRunFiles(ctx, root, func(stem string) bool { return withinRun(stem, key) }, stagedOf)
	if stagedOf != nil {
		removeRunLock(root, key)
	}
	return n, err
}

// RunsDeleter is RunDeleter for many bare run ids at once: one directory scan instead of one per
// run, which is what a person's erasure over thousands of runs needs.
type RunsDeleter interface {
	DeleteRuns(ctx context.Context, runIDs []string) (int, error)
}

var _ RunsDeleter = (*FSStore)(nil)

// DeleteRuns fences every run, one at a time under its own lock, then removes all their casts and
// staging files in a single scan. After a run's fence is durable no writer can commit another file
// for it (saveFile checks the fence under that lock), so the scan needs no lock of its own.
func (s *FSStore) DeleteRuns(ctx context.Context, runIDs []string) (int, error) {
	if len(runIDs) == 0 {
		return 0, nil
	}
	set := make(map[string]struct{}, len(runIDs))
	for _, id := range runIDs {
		if strings.Contains(id, castSep) {
			return 0, fmt.Errorf("recording: DeleteRuns takes bare run ids, got %q", id)
		}
		if _, err := safeRunPath(s.root, id); err != nil {
			return 0, err
		}
		set[id] = struct{}{}
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	for id := range set {
		if err := fenceFSRun(ctx, root, id); err != nil {
			return 0, err
		}
	}
	inSet := func(run string) bool { _, ok := set[run]; return ok }
	n, err := removeRunFiles(ctx, root, func(stem string) bool {
		run, _, _ := strings.Cut(stem, castSep)
		return inSet(run)
	}, inSet)
	for id := range set {
		removeRunLock(root, id)
	}
	return n, err
}

// removeRunLock unlinks the lock file of run. An erasure calls it without the lock once its fence is durable, so another
// caller can then hold the run's lock on a new file; a save or read checks the fence under the lock and stops, and a
// start's fence, the sweep or a repeated erasure finds none of the run's files to order. A wardyn-rec from an older image
// does not look at the name again after it wins the lock, so the sweep unlinks only a lock past the retention age. The
// file holds no bytes, so an error leaves it where it was.
func removeRunLock(root *os.Root, run string) {
	_ = root.Remove(run + ".lock")
}

// fenceFSRun installs run's erasure fence under its lock and releases the lock.
func fenceFSRun(ctx context.Context, root *os.Root, run string) error {
	lock, err := lockFSRun(ctx, root, run)
	if err != nil {
		return err
	}
	defer lock.Close()
	return markFSErased(ctx, root, run)
}

// removeRunFiles removes the .cast and .log files whose stem inRun accepts, counting them, and the
// staging files of the runs stagedOf accepts (nil accepts none), which are not counted. A save that
// failed before its rename leaves its staging file holding the run's bytes, so erasure takes it too.
func removeRunFiles(ctx context.Context, root *os.Root, inRun func(stem string) bool, stagedOf func(run string) bool) (int, error) {
	dir, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	ents, err := dir.ReadDir(-1)
	if err != nil {
		return 0, err
	}
	removed := 0
	var errs []error
	for _, e := range ents {
		name := e.Name()
		counted := true
		switch ext := filepath.Ext(name); {
		case e.IsDir():
			continue
		case strings.HasPrefix(name, tmpCastPrefix):
			run, _, ok := strings.Cut(strings.TrimPrefix(name, tmpCastPrefix), castSep)
			if !ok || stagedOf == nil || !stagedOf(run) {
				continue
			}
			counted = false
		case (ext != ".cast" && ext != ".log") || !inRun(strings.TrimSuffix(name, ext)):
			continue
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if err := root.Remove(name); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		if counted {
			removed++
		}
	}
	return removed, errors.Join(append(errs, syncDirTolerant(dir))...)
}

// OpenCast opens <root>/<runID>.cast for reading. Returns ErrNotFound when the
// file does not exist.
func (s *FSStore) OpenCast(ctx context.Context, key string) (io.ReadCloser, error) {
	f, lock, err := s.openCast(ctx, key)
	if lock != nil {
		_ = lock.Close()
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (s *FSStore) openCast(ctx context.Context, key string) (*os.File, *os.File, error) {
	if _, err := safeRunPath(s.root, key); err != nil {
		return nil, nil, err
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	lock, err := lockFSRun(ctx, root, key)
	if err != nil {
		return nil, nil, err
	}
	if err := checkFSErased(root, key); err != nil {
		return nil, lock, err
	}
	if err := ctx.Err(); err != nil {
		return nil, lock, err
	}
	// A shared-mount FIFO must not pin the run lock while erasure waits.
	f, err := root.OpenFile(key+".cast", os.O_RDONLY|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, lock, ErrNotFound
	}
	if err != nil {
		return nil, lock, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, lock, errors.Join(err, errors.New("recording: not a regular file"))
	}
	return f, lock, nil
}

// StatAndTail reports the cast's size and reads its last tailBytes without
// copying the rest of the file. tailBytes clamps down to size when the cast
// is smaller.
func (s *FSStore) StatAndTail(ctx context.Context, key string, tailBytes int64) (int64, []byte, error) {
	f, lock, err := s.openCast(ctx, key)
	if lock != nil {
		defer lock.Close()
	}
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, nil, err
	}
	size := info.Size()
	start := size - tailBytes
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return size, nil, err
	}
	// LimitReader, not a bare ReadAll: the file may still be written to
	// elsewhere between the Stat above and this read.
	tail, err := io.ReadAll(io.LimitReader(f, size-start))
	if err != nil {
		return size, nil, err
	}
	return size, tail, nil
}

// statHeadTail is StatAndTail plus the cast's header line, all read through one open file. A save replaces the
// file by rename, so one handle is one revision: the three never come from two saves. The header is read as
// replay reads it (up to its newline), but no more than maxJoinHeaderBytes of it is read; a header longer than
// that comes back nil.
func (s *FSStore) statHeadTail(ctx context.Context, key string, tailBytes int64) (int64, []byte, []byte, error) {
	f, lock, err := s.openCast(ctx, key)
	if lock != nil {
		defer lock.Close()
	}
	if err != nil {
		return 0, nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, nil, nil, err
	}
	size := info.Size()
	// Section readers bound every read to the size stated above, as StatAndTail's LimitReader does.
	header, err := readJoinHeader(io.NewSectionReader(f, 0, size))
	if err != nil {
		return 0, nil, nil, err
	}
	start := max(size-tailBytes, 0)
	tail, err := io.ReadAll(io.NewSectionReader(f, start, size-start))
	if err != nil {
		return 0, nil, nil, err
	}
	return size, header, tail, nil
}

// readJoinHeader reads r's first line, newline included, from at most maxJoinHeaderBytes+1 bytes. A line longer
// than maxJoinHeaderBytes comes back nil; a short r with no newline comes back whole, as joinedHeader reads it.
func readJoinHeader(r io.Reader) ([]byte, error) {
	head, err := io.ReadAll(io.LimitReader(r, maxJoinHeaderBytes+1))
	if err != nil {
		return nil, err
	}
	if i := bytes.IndexByte(head, '\n'); i >= 0 {
		head = head[:i+1]
	}
	if len(head) > maxJoinHeaderBytes {
		return nil, nil
	}
	return head, nil
}

// maxCastKeyBytes bounds a whole cast key, suffixes included. FSStore names
// its files "<key>.cast" and "<run>.lock" and a file name holds 255 bytes, so
// 250 is the longest key that store can name at all; PGStore takes the same
// bound so both keep the same recordings. The longest key the product writes
// is a run id with an SSH session suffix, 77 bytes. Every "~" in a key is one
// more ancestor for the erasure check to look up (fenceKeys), so the bound on
// bytes is also the bound on that work.
const maxCastKeyBytes = 250

// validKey rejects a cast key (bare runID or "<runID>~<suffix>" composite)
// that no Store should accept. Shared by every implementation: divergence
// here means switching WARDYN_RECORDING_STORE silently changes which
// recordings exist.
func validKey(key string) error {
	if key == "" {
		return errors.New("recording: empty run id")
	}
	if len(key) > maxCastKeyBytes {
		return errors.New("recording: invalid run id (too long)")
	}
	if strings.ContainsAny(key, "/\\\x00") {
		return errors.New("recording: invalid run id (path separator)")
	}
	if key == ".." || strings.HasPrefix(key, "../") || strings.HasSuffix(key, "/..") || strings.Contains(key, "/../") {
		return errors.New("recording: invalid run id (dot-dot)")
	}
	return nil
}

// safeRunPath builds the .cast file path for runID inside root, rejecting any
// runID with path separators, null bytes, or dot-dot sequences that would
// allow directory traversal outside root.
func safeRunPath(root, runID string) (string, error) {
	if err := validKey(runID); err != nil {
		return "", err
	}
	// Extra guard: filepath.Clean must not escape root.
	joined := filepath.Join(root, runID+".cast")
	cleanRoot := filepath.Clean(root)
	if !strings.HasPrefix(joined, cleanRoot+string(filepath.Separator)) &&
		joined != cleanRoot {
		return "", errors.New("recording: path traversal rejected")
	}
	return joined, nil
}

func castRun(key string) string {
	run, _, _ := strings.Cut(key, castSep)
	return run
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func withinRun(key, run string) bool { return key == run || strings.HasPrefix(key, run+castSep) }

// Composite erasures retain their original narrow scope. A descendant checks
// each ancestor while sharing the first-prefix lock with every erase of it.
func fenceKeys(key string) []string {
	keys := []string{key}
	for i, c := range key {
		if c == '~' {
			keys = append(keys, key[:i])
		}
	}
	return keys
}
