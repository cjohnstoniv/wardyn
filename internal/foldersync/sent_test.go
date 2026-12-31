// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package foldersync

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// A file this sync only pulled is the sandbox's: deleting or renaming the laptop's copy leaves it there.
func TestSync_DeletingOrRenamingAPulledCopyKeepsTheSandboxOriginal(t *testing.T) {
	for _, rename := range []bool{false, true} {
		sy, box, root := pipeSyncer(t, true)
		putSyncFile(t, filepath.Join(root, "keep.txt"), "k", 0o644) // an all-empty tree deletes nothing
		putSyncFile(t, filepath.Join(box, "result.txt"), "the agent's", 0o644)
		pass(t, sy)
		var err error
		if rename {
			err = os.Rename(filepath.Join(root, "result.txt"), filepath.Join(root, "mine.txt"))
		} else {
			err = os.Remove(filepath.Join(root, "result.txt"))
		}
		if err != nil {
			t.Fatal(err)
		}
		rep := pass(t, sy)
		if got := getSyncFile(t, filepath.Join(box, "result.txt")); got != "the agent's" || len(rep.DeletedRemote)+len(rep.Renamed) != 0 {
			t.Errorf("rename=%v: sandbox original = %q, deleted %v, renamed %v", rename, got, rep.DeletedRemote, rep.Renamed)
		}
	}
}

// A push that cannot finish leaves the sandbox's complete copy, and no temp file, behind.
func TestSync_AFailedPushKeepsTheSandboxCopy(t *testing.T) {
	sy, box, root := pipeSyncer(t, false)
	p := filepath.Join(root, "a.txt")
	putSyncFile(t, p, "first version", 0o644)
	pass(t, sy)
	before := sy.State.Files["a.txt"]
	was, err := sy.Client.Lstat(filepath.Join(box, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}

	// The laptop's file is shorter than the walk listed: it shrank while syncing.
	putSyncFile(t, p, "short", 0o644)
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	walked := syncFile{localSide(fi), fi.Mode()}
	walked.side.Size += 100
	rep := NewReport()
	if err := sy.push(context.Background(), "a.txt", walked, was, rep); err != nil {
		t.Fatal(err)
	}
	if got := getSyncFile(t, filepath.Join(box, "a.txt")); got != "first version" || sy.State.Files["a.txt"] != before {
		t.Errorf("sandbox = %q, record = %+v: a short read must change neither", got, sy.State.Files["a.txt"])
	}
	if len(rep.Pushed) != 0 || len(rep.Refused) != 1 {
		t.Errorf("pushed %v, refused %v", rep.Pushed, rep.Refused)
	}
	if left, _ := filepath.Glob(filepath.Join(box, uploadTempPrefix+"*")); len(left) != 0 {
		t.Errorf("left in the sandbox: %v", left)
	}
}

// A sandbox edit made after the walk and before the upload is kept and listed, never replaced.
func TestSync_ASandboxEditBeforeAPushIsAConflict(t *testing.T) {
	for _, fresh := range []bool{false, true} { // the walk listed the sandbox's file, or found none
		sy, box, root := pipeSyncer(t, false)
		p, b := filepath.Join(root, "a.txt"), filepath.Join(box, "a.txt")
		putSyncFile(t, p, "laptop edit", 0o644)
		var was os.FileInfo
		if !fresh {
			putSyncFile(t, b, "base", 0o644)
			var err error
			if was, err = sy.Client.Lstat(b); err != nil {
				t.Fatal(err)
			}
		}
		putSyncFile(t, b, "the agent's edit", 0o644)
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		rep := NewReport()
		if err := sy.push(context.Background(), "a.txt", syncFile{localSide(fi), fi.Mode()}, was, rep); err != nil {
			t.Fatal(err)
		}
		if got := getSyncFile(t, b); got != "the agent's edit" || !slices.Equal(rep.Conflicts, []string{"a.txt"}) || len(rep.Pushed) != 0 || rep.BytesOut != 0 {
			t.Errorf("fresh=%v: sandbox = %q, report = %+v", fresh, got, rep)
		}
	}
}

// editOnWrite runs edit just before the client's first write to a file.
type editOnWrite struct {
	net.Conn
	done atomic.Bool
	edit func()
}

func (c *editOnWrite) Write(b []byte) (int, error) {
	const writeRequest = 6 // SSH_FXP_WRITE, after the packet's four-byte length
	if len(b) > 4 && b[4] == writeRequest && c.done.CompareAndSwap(false, true) {
		c.edit()
	}
	return c.Conn.Write(b)
}

// A sandbox edit made while the upload is under way is kept and listed too, and the upload is removed.
func TestSync_ASandboxEditDuringAPushIsAConflict(t *testing.T) {
	sy, box, root := pipeSyncer(t, false)
	putSyncFile(t, filepath.Join(root, "a.txt"), "first", 0o644)
	pass(t, sy)
	near, far := net.Pipe()
	srv, err := sftp.NewServer(far)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	c := &editOnWrite{Conn: near, edit: func() { putSyncFile(t, filepath.Join(box, "a.txt"), "the agent's longer edit", 0o644) }}
	if sy.Client, err = sftp.NewClientPipe(c, c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sy.Client.Close() })
	putSyncFile(t, filepath.Join(root, "a.txt"), "laptop second version", 0o644)
	rep := pass(t, sy)
	left, _ := filepath.Glob(filepath.Join(box, uploadTempPrefix+"*"))
	if got := getSyncFile(t, filepath.Join(box, "a.txt")); got != "the agent's longer edit" || !slices.Equal(rep.Conflicts, []string{"a.txt"}) || len(rep.Pushed)+len(left) != 0 {
		t.Errorf("sandbox = %q, uploads left %v, report = %+v", got, left, rep)
	}
}

// A copy found already in place, with no record of it, is not counted as newly kept: a runner whose state
// cannot be saved would otherwise report progress on every retry.
func TestPass_AConflictCopyAlreadyInPlaceIsNoProgress(t *testing.T) {
	sy, box, root := runnerSyncer(t, true)
	sentThenSandboxChanged(t, sy, box, root, true)
	if rep := pass(t, sy); len(rep.Kept) != 1 {
		t.Fatalf("first pass kept %v", rep.Kept)
	}
	sy.State.Kept = nil
	if rep := pass(t, sy); len(rep.Kept) != 0 || rep.Unsynced != 0 {
		t.Errorf("second pass kept %v, unsynced %d", rep.Kept, rep.Unsynced)
	}
}

// An upload cut off by a lost connection is recorded, and the next pass removes that file alone. A file that
// only has such a name is refused on both sides and never removed, however old.
func TestSync_OnlyARecordedCutUploadIsRemoved(t *testing.T) {
	sy, box, root := pipeSyncer(t, true)
	cut, other := uploadTempPrefix+strings.Repeat("a", 16), uploadTempPrefix+strings.Repeat("b", 16)
	at := time.Now().Add(-1000 * time.Hour)
	for _, p := range []string{filepath.Join(box, cut), filepath.Join(box, other), filepath.Join(root, other)} {
		putSyncFile(t, p, "part", 0o644)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	sy.State.CutUploads = []string{cut}
	rep := pass(t, sy)
	if len(rep.Pulled)+len(rep.Pushed) != 0 || len(rep.Refused) != 1 || len(sy.State.CutUploads) != 0 {
		t.Errorf("report = %+v, still recorded %v", rep, sy.State.CutUploads)
	}
	if _, err := os.Stat(filepath.Join(box, cut)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the cut upload is still there: %v", err)
	}
	if got := getSyncFile(t, filepath.Join(box, other)); got != "part" {
		t.Errorf("a file with no record = %q", got)
	}
}

// A connection lost during an upload leaves the sandbox's copy whole and records the temp file.
func TestSync_ALostConnectionDuringAPushKeepsTheSandboxCopy(t *testing.T) {
	sy, box, root := pipeSyncer(t, false)
	p := filepath.Join(root, "a.txt")
	putSyncFile(t, p, "first version", 0o644)
	pass(t, sy)
	// A connection that ends both ways at once, as a lost SSH one does.
	near, far := net.Pipe()
	srv, err := sftp.NewServer(far)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	if sy.Client, err = sftp.NewClientPipe(near, near); err != nil {
		t.Fatal(err)
	}
	putSyncFile(t, p, strings.Repeat("x", 64<<20), 0o644)
	stop := make(chan struct{})
	go func() {
		defer close(stop)
		for range 2000 {
			left, _ := filepath.Glob(filepath.Join(box, uploadTempPrefix+"*"))
			if len(left) == 1 {
				if fi, err := os.Stat(left[0]); err == nil && fi.Size() > 0 { // mid-write: the open was answered
					_ = near.Close()
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()
	_, err = sy.Pass(context.Background())
	<-stop
	if err == nil {
		t.Fatal("the pass ended without its connection's error")
	}
	if got := getSyncFile(t, filepath.Join(box, "a.txt")); got != "first version" {
		t.Errorf("the sandbox's copy is %d bytes, want the first version", len(got))
	}
	st, err := LoadState(sy.StateFile, root, box)
	if err != nil || len(st.CutUploads) != 1 {
		t.Errorf("recorded %v, %v; want the cut upload", st.CutUploads, err)
	}
}

// editAfterRename runs edit once the server has answered a rename, before the client sees the answer.
type editAfterRename struct {
	net.Conn
	renamed atomic.Bool
	edit    func()
}

func (c *editAfterRename) Write(b []byte) (int, error) {
	const renameRequest = 18 // SSH_FXP_RENAME, after the packet's four-byte length
	if bytes.Contains(b, []byte("posix-rename@openssh.com")) || len(b) > 4 && b[4] == renameRequest {
		c.renamed.Store(true)
	}
	return c.Conn.Write(b)
}

func (c *editAfterRename) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.renamed.CompareAndSwap(true, false) {
		c.edit()
	}
	return n, err
}

// An edit the agent makes right after the sync replaced or renamed a file is not recorded as the file sent,
// so deleting the laptop's copy does not delete it.
func TestSync_AnEditRightAfterAPushOrRenameIsNotTakenAsSent(t *testing.T) {
	for name, change := range map[string]func(root string) string{
		"push": func(root string) string {
			putSyncFile(t, filepath.Join(root, "a.txt"), "sent again", 0o644)
			return "a.txt"
		},
		"rename": func(root string) string {
			if err := os.Rename(filepath.Join(root, "a.txt"), filepath.Join(root, "b.txt")); err != nil {
				t.Fatal(err)
			}
			return "b.txt"
		},
	} {
		t.Run(name, func(t *testing.T) {
			sy, box, root := pipeSyncer(t, true)
			putSyncFile(t, filepath.Join(root, "a.txt"), "sent", 0o644)
			putSyncFile(t, filepath.Join(root, "keep.txt"), "k", 0o644)
			pass(t, sy)
			near, far := net.Pipe()
			srv, err := sftp.NewServer(far)
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = srv.Serve() }()
			file, edited := change(root), false
			c := &editAfterRename{Conn: near, edit: func() {
				edited = true
				putSyncFile(t, filepath.Join(box, file), "the agent's longer edit", 0o644)
			}}
			if sy.Client, err = sftp.NewClientPipe(c, c); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sy.Client.Close() })
			if rep := pass(t, sy); !edited || len(rep.Pushed)+len(rep.Renamed) != 1 {
				t.Fatalf("edited %v, pushed %v, renamed %v; want the edit to follow one change", edited, rep.Pushed, rep.Renamed)
			}
			if err := os.Remove(filepath.Join(root, file)); err != nil {
				t.Fatal(err)
			}
			pass(t, sy)
			if got := getSyncFile(t, filepath.Join(box, file)); got != "the agent's longer edit" {
				t.Errorf("sandbox = %q, want the agent's edit", got)
			}
		})
	}
}

// countReads counts the bytes the client reads from the sandbox's server.
type countReads struct {
	net.Conn
	n atomic.Int64
}

func (c *countReads) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.n.Add(int64(n))
	return n, err
}

// Two edits of the same size are compared and, when they differ, kept from one read of the sandbox's file,
// so a pass whose transfer limit allows that one read keeps the copy. Equal files cost no pull budget.
func TestPass_ASameSizeConflictIsReadOnce(t *testing.T) {
	const size = 300 << 10
	for _, same := range []bool{false, true} {
		sy, box, root := runnerSyncer(t, true)
		putSyncFile(t, filepath.Join(root, "keep.txt"), "k", 0o644)
		putSyncFile(t, filepath.Join(root, "x.bin"), "base", 0o644)
		pass(t, sy)
		near, far := net.Pipe()
		srv, err := sftp.NewServer(far)
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = srv.Serve() }()
		c := &countReads{Conn: near}
		if sy.Client, err = sftp.NewClientPipe(c, c); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sy.Client.Close() })
		laptop, sandbox := strings.Repeat("l", size), strings.Repeat("s", size)
		if same {
			sandbox = laptop
		}
		later := time.Now().Add(time.Hour)
		for p, body := range map[string]string{filepath.Join(root, "x.bin"): laptop, filepath.Join(box, "x.bin"): sandbox} {
			putSyncFile(t, p, body, 0o644)
			if err := os.Chtimes(p, later, later); err != nil {
				t.Fatal(err)
			}
		}
		c.n.Store(0)
		rep := pass(t, sy)
		if got := c.n.Load(); got < size || got > size*3/2 {
			t.Errorf("same %v: read %d bytes from the sandbox for one file of %d", same, got, size)
		}
		copyPath := filepath.Join(root, conflictNames("x.bin", testTag)[0])
		if same {
			if _, err := os.Stat(copyPath); !os.IsNotExist(err) || rep.BytesIn != 0 || len(rep.Conflicts) != 0 {
				t.Errorf("equal files: copy %v, %d bytes in, conflicts %v; want none", err, rep.BytesIn, rep.Conflicts)
			}
		} else if getSyncFile(t, copyPath) != sandbox || getSyncFile(t, filepath.Join(box, "x.bin")) != laptop {
			t.Error("the sandbox's edit was not kept beside the laptop's, or the laptop's was not sent")
		}
		if left, _ := filepath.Glob(filepath.Join(root, ".wardyn-sync-*")); len(left) != 0 {
			t.Errorf("same %v: left temp files %v", same, left)
		}
	}
}

// A conflict copy changed while it was being installed does not count as kept: the sandbox's file stays,
// and so does the changed copy. The next pass keeps the sandbox's bytes under another name.
func TestPass_AConflictCopyEditedDuringItsInstallIsNotTakenAsKept(t *testing.T) {
	unixDirSync(t)
	sy, box, root := runnerSyncer(t, true)
	bothChanged(t, sy, box, root)
	copyPath := filepath.Join(root, copyName(1))
	edited := false
	onSync(t, func(*os.File) error { return nil }, func(*os.File) error {
		if _, err := os.Stat(copyPath); err == nil && !edited {
			edited = true
			putSyncFile(t, copyPath, "another tool's bytes", 0o644)
		}
		return nil
	})
	rep := pass(t, sy)
	if got := getSyncFile(t, filepath.Join(box, "x.txt")); !edited || got != "sandbox edit!" || rep.Unsynced != 1 || len(rep.Pushed)+len(rep.Kept) != 0 {
		t.Errorf("edited %v, sandbox = %q, report = %+v; want the sandbox's file untouched and still owed", edited, got, rep)
	}
	pass(t, sy)
	for p, want := range map[string]string{
		filepath.Join(box, "x.txt"): "laptop edit", copyPath: "another tool's bytes", filepath.Join(root, copyName(2)): "sandbox edit!",
	} {
		if got := getSyncFile(t, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}

// Conflict copies an earlier pass kept do not spend the next pass's pull budget, so a pass over the
// budget moves on to the copies still owed.
func TestPass_KeptConflictCopiesAreNotFetchedAgain(t *testing.T) {
	sy, box, root := runnerSyncer(t, true)
	putSyncFile(t, filepath.Join(root, "keep.txt"), "k", 0o644)
	names := []string{"a.txt", "b.txt", "c.txt"}
	for _, n := range names {
		putSyncFile(t, filepath.Join(root, n), "base", 0o644)
	}
	pass(t, sy)
	later := time.Now().Add(time.Hour)
	for _, n := range names {
		if err := os.Remove(filepath.Join(root, n)); err != nil {
			t.Fatal(err)
		}
		putSyncFile(t, filepath.Join(box, n), "0123456789", 0o644)
		if err := os.Chtimes(filepath.Join(box, n), later, later); err != nil {
			t.Fatal(err)
		}
	}
	sy.Opts.MaxPullBytes = 20 // two of the three
	// The laptop's rules leave the copies out, as the docs suggest, so none is sent back.
	putSyncFile(t, filepath.Join(root, ".wardynignore"), "* (sandbox conflict *)*\n", 0o644)

	if rep := pass(t, sy); !slices.Equal(rep.Kept, []string{"a.txt", "b.txt"}) || rep.Unsynced != 1 {
		t.Fatalf("first pass kept %v, unsynced %d; want a.txt and b.txt, and 1", rep.Kept, rep.Unsynced)
	}
	st, err := LoadState(sy.StateFile, root, box)
	if err != nil {
		t.Fatal(err)
	}
	sy.State = st
	rep := pass(t, sy)
	if !slices.Equal(rep.Kept, []string{"c.txt"}) || rep.Unsynced != 0 || rep.BytesIn != 10 {
		t.Errorf("second pass kept %v, unsynced %d, read %d bytes; want c.txt alone", rep.Kept, rep.Unsynced, rep.BytesIn)
	}
	// A copy the person deleted is fetched again.
	if err := os.Remove(filepath.Join(root, conflictNames("a.txt", testTag)[0])); err != nil {
		t.Fatal(err)
	}
	if rep := pass(t, sy); !slices.Equal(rep.Kept, []string{"a.txt"}) {
		t.Errorf("after deleting a.txt's copy, kept %v", rep.Kept)
	}
}

// Each pair of directories keeps its own state, and an earlier release's per-run state is taken over by
// the pair it is for alone.
func TestAdoptState_TakesOverOnlyItsOwnPair(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	top, err := StateRoot()
	if err != nil {
		t.Fatal(err)
	}
	old, _ := statePath("run-1")
	st := &State{Local: "/front", Remote: "/home/agent/front", Files: map[string]FileSeen{"a": {}}}
	if err := st.SaveUnder(old, top); err != nil {
		t.Fatal(err)
	}
	load := func(local, remote string) *State {
		t.Helper()
		file, err := StatePath("run-1", local, remote)
		if err != nil {
			t.Fatal(err)
		}
		if err := AdoptState(file, local, remote, "run-1", "RUN-1"); err != nil {
			t.Fatal(err)
		}
		got, err := LoadState(file, local, remote)
		if err != nil {
			t.Fatal(err)
		}
		if err := got.SaveUnder(file, top); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := load("/back", "/home/agent/back"); len(got.Files) != 0 {
		t.Errorf("another pair took the state: %+v", got)
	}
	for range 2 { // taken over, then its own
		if got := load("/front", "/home/agent/front"); len(got.Files) != 1 {
			t.Errorf("the pair lost its state: %+v", got)
		}
	}
	if err := os.WriteFile(old, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, _ := StatePath("run-1", "/new", "/home/agent/new")
	if err := AdoptState(file, "/new", "/home/agent/new", "run-1"); err == nil {
		t.Error("an unreadable earlier state was ignored")
	}
}

// editOnOpen runs edit just before each of the client's file opens, with the count of opens so far.
type editOnOpen struct {
	net.Conn
	opens atomic.Int32
	edit  func(n int32)
}

func (c *editOnOpen) Write(b []byte) (int, error) {
	const openRequest = 3 // SSH_FXP_OPEN, after the packet's four-byte length
	if len(b) > 4 && b[4] == openRequest {
		c.edit(c.opens.Add(1))
	}
	return c.Conn.Write(b)
}

// A sandbox file that reads shorter than listed is read again, one that was only appended to is installed,
// and one rewritten under every read never is. A read that is thrown away leaves the pass budget whole.
func TestSync_AFileChangingDuringAPull(t *testing.T) {
	const full = "the whole rewritten file"
	line := "log line\n"
	for _, tc := range []struct {
		name   string
		budget int64                // 0: the default
		listed string               // the sandbox's content as the walk lists it
		edit   func(n int32) string // the sandbox's content as open n finds it; "": left as it is
		want   string               // the laptop's content after the pass
		opens  int32                // the opens expected; 0: not checked
	}{
		{"settles", 0, full + " (walked)", func(n int32) string {
			return map[int32]string{1: "the", 2: full}[n]
		}, full, 0},
		{"settles with budget for one read", int64(len(full)) + 10, full + " (walked)", func(n int32) string {
			return map[int32]string{1: full[:len(full)-1], 2: full}[n]
		}, full, 0},
		{"only appended to", 0, line, func(n int32) string { return strings.Repeat(line, int(n)+1) }, line + line, 0},
		{"keeps changing", 0, full + " (walked)", func(n int32) string {
			return strings.Repeat(string(rune('a'+n)), 10+int(n))
		}, "first", 0},
		{"keeps changing past the budget for discarded reads", 40, full + " (walked)", func(n int32) string {
			return strings.Repeat(string(rune('a'+n)), 31-int(n))
		}, "first", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sy, box, root := pipeSyncer(t, true)
			putSyncFile(t, filepath.Join(root, "a.txt"), "first", 0o644)
			pass(t, sy)
			if tc.budget != 0 {
				sy.Opts.MaxPullBytes = tc.budget
			}
			near, far := net.Pipe()
			srv, err := sftp.NewServer(far)
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = srv.Serve() }()
			b := filepath.Join(box, "a.txt")
			putSyncFile(t, b, tc.listed, 0o644)
			c := &editOnOpen{Conn: near, edit: func(n int32) {
				if body := tc.edit(n); body != "" {
					putSyncFile(t, b, body, 0o644)
				}
			}}
			if sy.Client, err = sftp.NewClientPipe(c, c); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sy.Client.Close() })
			rep := pass(t, sy)
			if got := getSyncFile(t, filepath.Join(root, "a.txt")); got != tc.want {
				t.Errorf("laptop = %q, want %q (report %+v)", got, tc.want, rep)
			}
			if pulled := tc.want != "first"; pulled != slices.Equal(rep.Pulled, []string{"a.txt"}) || pulled != (len(rep.Refused) == 0) {
				t.Errorf("report = %+v", rep)
			}
			if got := c.opens.Load(); tc.opens != 0 && got != tc.opens {
				t.Errorf("%d opens, want %d", got, tc.opens)
			}
			// What was recorded is what was installed: a sandbox no one edited again has nothing more to bring.
			if strings.HasPrefix(tc.name, "settles") {
				if again := pass(t, sy); !again.Empty() {
					t.Errorf("a second pass = %+v", again)
				}
			}
		})
	}
}

// editOnStat runs edit once, just before the client's first lstat after it opened a file.
type editOnStat struct {
	net.Conn
	opened, done atomic.Bool
	edit         func()
}

func (c *editOnStat) Write(b []byte) (int, error) {
	const openRequest, lstatRequest = 3, 7 // SSH_FXP_OPEN and SSH_FXP_LSTAT
	if len(b) > 4 {
		if b[4] == openRequest {
			c.opened.Store(true)
		}
		if b[4] == lstatRequest && c.opened.Load() && c.done.CompareAndSwap(false, true) {
			c.edit()
		}
	}
	return c.Conn.Write(b)
}

// A file appended to after it was read to its end is not counted as brought back whole: what was read is
// installed and the file is listed, and one that read as empty is read again rather than installed.
func TestSync_AFileGrowingAfterItWasRead(t *testing.T) {
	const tail = "the result\n"
	for _, tc := range []struct {
		name, listed, want string
		runner, short      bool
	}{
		{"a part was read", "a log line\n", "a log line\n", false, true},
		{"a part was read, on a runner pass", "a log line\n", "a log line\n", true, true},
		{"nothing was read", "", tail, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sy, box, root := pipeSyncer(t, true)
			sy.Opts.RunnerPass = tc.runner
			putSyncFile(t, filepath.Join(root, "a.txt"), "first", 0o644)
			pass(t, sy)
			near, far := net.Pipe()
			srv, err := sftp.NewServer(far)
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = srv.Serve() }()
			b := filepath.Join(box, "a.txt")
			putSyncFile(t, b, tc.listed, 0o644)
			c := &editOnStat{Conn: near, edit: func() { putSyncFile(t, b, tc.listed+tail, 0o644) }}
			if sy.Client, err = sftp.NewClientPipe(c, c); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sy.Client.Close() })
			rep := pass(t, sy)
			if got := getSyncFile(t, filepath.Join(root, "a.txt")); got != tc.want {
				t.Errorf("laptop = %q, want %q (report %+v)", got, tc.want, rep)
			}
			if listed := len(rep.Refused) == 1; listed != tc.short {
				t.Errorf("refused = %+v, want listed %v", rep.Refused, tc.short)
			}
			if owed := rep.Unsynced == 1 && rep.NotPreserved != ""; owed != (tc.short && tc.runner) {
				t.Errorf("unsynced %d, not preserved %q", rep.Unsynced, rep.NotPreserved)
			}
			pass(t, sy)
			if got := getSyncFile(t, filepath.Join(root, "a.txt")); got != tc.listed+tail {
				t.Errorf("laptop after the next pass = %q, want %q", got, tc.listed+tail)
			}
		})
	}
}

// A cancel while a copy that grew is being checked ends as a cancel, not as a changed file.
func TestFetch_ACancelDuringTheCopysCheckIsNotAChange(t *testing.T) {
	sy, box, _ := pipeSyncer(t, true)
	near, far := net.Pipe()
	srv, err := sftp.NewServer(far)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	b := filepath.Join(box, "a.txt")
	putSyncFile(t, b, "a log line\n", 0o644)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &editOnStat{Conn: near, edit: func() {
		cancel()
		putSyncFile(t, b, "another log line\n", 0o644)
	}}
	if sy.Client, err = sftp.NewClientPipe(c, c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sy.Client.Close() })
	listed, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	rep := NewReport()
	var pulled int64
	_, tmp, err := sy.fetch(ctx, "a.txt", "a.txt", listed, 0o644, rep, &pulled)
	if tmp != nil || !errors.Is(err, context.Canceled) || len(rep.Refused) != 0 {
		t.Errorf("tmp %v, err %v, refused %+v: want the cancel and nothing listed", tmp, err, rep.Refused)
	}
}

// A local save that stops the write of a growing file leaves it a conflict: no part of it was brought back.
func TestSync_ALocalSaveOfAGrowingFileIsOnlyAConflict(t *testing.T) {
	sy, box, root := pipeSyncer(t, true)
	a := filepath.Join(root, "a.txt")
	putSyncFile(t, a, "first", 0o644)
	pass(t, sy)
	near, far := net.Pipe()
	srv, err := sftp.NewServer(far)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	b := filepath.Join(box, "a.txt")
	putSyncFile(t, b, "a log line\n", 0o644)
	c := &editOnStat{Conn: near, edit: func() {
		putSyncFile(t, b, "a log line\nthe result\n", 0o644)
		putSyncFile(t, a, "a save made here", 0o644)
	}}
	if sy.Client, err = sftp.NewClientPipe(c, c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sy.Client.Close() })
	rep := pass(t, sy)
	if got := getSyncFile(t, a); got != "a save made here" || len(rep.Refused) != 0 || len(rep.Conflicts) != 1 {
		t.Errorf("laptop = %q, report %+v: want the save kept, one conflict and nothing listed as brought back", got, rep)
	}
}
