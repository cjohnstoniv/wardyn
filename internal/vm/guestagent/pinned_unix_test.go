// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func putBytes(s string) func(*os.File) error {
	return func(f *os.File) error { _, err := f.WriteString(s); return err }
}

// searchableRoot is a temp root others may search, as a Mac's / is: t.TempDir is 0700.
func searchableRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func emptyDir(t *testing.T, dir string) {
	t.Helper()
	if es, err := os.ReadDir(dir); err != nil || len(es) != 0 {
		t.Errorf("%s = %v, %v; want empty", dir, es, err)
	}
}

func TestWritePinnedMakesParentsAndWritesWithTheMode(t *testing.T) {
	root := t.TempDir()
	if err := writePinned(root, "/Users/agent/.wardyn/ca.pem", 0o644, putBytes("CA")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "Users/agent/.wardyn/ca.pem")
	if b, _ := os.ReadFile(dst); string(b) != "CA" {
		t.Errorf("content = %q", b)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v; want 0644", fi, err)
	}
	if fi, err := os.Stat(filepath.Dir(dst)); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("made parent = %v, %v; want 0755", fi, err)
	}
	if err := writePinned(root, "/Users/agent/.wardyn/ca.pem", 0o600, putBytes("NEW")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "NEW" {
		t.Errorf("rewrite = %q", b)
	}
	if es, _ := os.ReadDir(filepath.Dir(dst)); len(es) != 1 {
		t.Errorf("a temp file was left: %v", es)
	}
}

func TestWritePinnedRefusesALinkedParent(t *testing.T) {
	for name, link := range map[string]string{"the last parent": "Users/agent/.wardyn", "an ancestor": "Users/agent"} {
		t.Run(name, func(t *testing.T) {
			root, elsewhere := t.TempDir(), t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, filepath.Dir(link)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
			err := writePinned(root, "/Users/agent/.wardyn/ca.pem", 0o644, putBytes("CA"))
			if !errors.Is(err, ErrUnsafeParent) {
				t.Fatalf("err = %v, want ErrUnsafeParent", err)
			}
			emptyDir(t, elsewhere)
		})
	}
}

func TestWritePinnedRefusesADanglingLinkAndAFileAsAParent(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(filepath.Join(elsewhere, "gone"), filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	if err := writePinned(root, "/d/f", 0o644, putBytes("x")); !errors.Is(err, ErrUnsafeParent) {
		t.Errorf("dangling link: %v, want ErrUnsafeParent", err)
	}
	emptyDir(t, elsewhere)
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writePinned(root, "/file/f", 0o644, putBytes("x")); !errors.Is(err, ErrUnsafeParent) {
		t.Errorf("file as a parent: %v, want ErrUnsafeParent", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "file")); string(b) != "keep" {
		t.Errorf("the file = %q", b)
	}
}

func TestWritePinnedReplacesALinkAtTheFileNameWithoutFollowingIt(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, "f")); err != nil {
		t.Fatal(err)
	}
	if err := writePinned(root, "/f", 0o644, putBytes("new")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("the write followed the link: victim = %q", b)
	}
	if fi, err := os.Lstat(filepath.Join(root, "f")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("f = %v, %v; want the regular file", fi, err)
	}
}

func TestWritePinnedFailureLeavesNoTempFile(t *testing.T) {
	root := t.TempDir()
	if err := writePinned(root, "/d/f", 0o644, func(*os.File) error { return errors.New("no") }); err == nil {
		t.Fatal("a failed fill was accepted")
	}
	emptyDir(t, filepath.Join(root, "d"))
}

func TestWritePinnedRefusesUncleanPaths(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"rel/f", "/a/../f", "/a//f", "/"} {
		if err := writePinned(root, p, 0o644, putBytes("x")); err == nil {
			t.Errorf("%q was accepted", p)
		}
	}
}

func TestResolveSystemLinks(t *testing.T) {
	for in, want := range map[string]string{
		"/etc/codex/requirements.toml": "/private/etc/codex/requirements.toml",
		"/var/run/wardyn/x":            "/private/var/run/wardyn/x",
		"/tmp/x":                       "/private/tmp/x",
		"/Library/Application Support": "/Library/Application Support",
		"/Users/agent/.wardyn/ca.pem":  "/Users/agent/.wardyn/ca.pem",
		"/etcetera/x":                  "/etcetera/x",
		"/private/etc/zshenv":          "/private/etc/zshenv",
	} {
		if got := resolveSystemLinks(in); got != want {
			t.Errorf("resolveSystemLinks(%q) = %q, want %q", in, got, want)
		}
	}
}

// In a parent the agent user can write, the walk never changes the mode of a directory it opens: it cannot tell
// the one it made from one put in the slot between the make and the open. A directory already there keeps its mode.
func TestWritePinnedLeavesModesAloneInAParentOnlyRootChanges(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	for _, trusted := range []bool{true, false} {
		root := t.TempDir()
		odd := filepath.Join(root, "home", "odd")
		if err := os.MkdirAll(odd, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(odd, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, "home"), 0o755); err != nil {
			t.Fatal(err)
		}
		uid := uint32(os.Getuid())
		if !trusted {
			uid++ // the test user is the agent: the parents are not root's
		}
		setVar(t, &trustedOwnerUID, uid)
		for _, p := range []string{"/home/a/b/f", "/home/odd/c/f"} {
			if err := writePinned(root, p, 0o644, putBytes("x")); err != nil {
				t.Fatal(err)
			}
		}
		// Mkdirat's 0755 under umask 077 is 0700; 0755 is set only below a parent only root can change.
		for d, want := range map[string]os.FileMode{"home/a": 0o700, "home/a/b": 0o700, "home/odd/c": 0o700} {
			if trusted && strings.HasPrefix(d, "home/a") {
				want = 0o755
			}
			if fi, err := os.Stat(filepath.Join(root, d)); err != nil || fi.Mode().Perm() != want {
				t.Errorf("trusted=%v: made %s = %v, %v; want %v", trusted, d, fi, err, want)
			}
		}
		if fi, _ := os.Stat(odd); fi.Mode().Perm() != 0o777 {
			t.Errorf("trusted=%v: the existing directory = %v, want 0777 unchanged", trusted, fi.Mode())
		}
	}
}

// The run's CA lands root's in the trust directory: every directory from the anchor down to it is root's (here the
// test user, root's stand-in) and writable by no one else, the ones made and the trust directory itself 0755, and
// the file the mode asked for.
func TestWriteTrustedOwnerAndModeOfEveryAncestor(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	uid := uint32(os.Getuid())
	setVar(t, &trustedOwnerUID, uid)
	root := searchableRoot(t)
	for _, name := range []string{"ca.pem", "ca-bundle.pem"} {
		if err := writeTrusted(root, MacTrustDir, name, 0o644, nil, putBytes(name)); err != nil {
			t.Fatal(err)
		}
	}
	for d := MacTrustDir; d != "/"; d = filepath.Dir(d) {
		fi, err := os.Lstat(filepath.Join(root, d))
		if err != nil {
			t.Fatal(err)
		}
		if st := fi.Sys().(*syscall.Stat_t); !fi.IsDir() || st.Uid != uid || fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v uid %d, want a 0755 directory of uid %d", d, fi.Mode(), st.Uid, uid)
		}
	}
	for _, name := range []string{"ca.pem", "ca-bundle.pem"} {
		p := filepath.Join(root, MacTrustDir, name)
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); string(b) != name || fi.Mode().Perm() != 0o644 || fi.Sys().(*syscall.Stat_t).Uid != uid {
			t.Errorf("%s = %q, %v", p, b, fi.Mode())
		}
	}
}

// rootOnlyDir's value list: only a root-owned directory no group and no other can write passes; wheel's and
// admin's write and a sticky world-writable directory, which checkDir allows, are refused.
func TestRootOnlyDirValueList(t *testing.T) {
	uid := uint32(os.Getuid())
	setVar(t, &trustedOwnerUID, uid)
	setVar(t, &trustedGroupGIDs, []uint32{0, 80, uint32(os.Getgid())}) // the directory's group is a "trusted" one
	for _, tc := range []struct {
		name  string
		mode  os.FileMode
		owner uint32
		ok    bool
	}{
		{"root's 0755", 0o755, uid, true},
		{"root's 0700", 0o700, uid, true},
		{"group-writable", 0o775, uid, false},
		{"world-writable", 0o757, uid, false},
		{"sticky world-writable", os.ModeSticky | 0o777, uid, false},
		{"another user's 0755", 0o755, uid + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setVar(t, &trustedOwnerUID, tc.owner)
			d := filepath.Join(t.TempDir(), "d")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(d, tc.mode); err != nil {
				t.Fatal(err)
			}
			fd, err := syscall.Open(d, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(fd)
			if tc.name == "sticky world-writable" && checkDir(fd, "test", d, nil) != nil {
				t.Fatal("the fixture is not the sticky directory checkDir allows")
			}
			err = rootOnlyDir(fd, "test", d)
			if tc.ok != (err == nil) || (err != nil && !errors.Is(err, ErrUnsafeParent)) {
				t.Fatalf("rootOnlyDir = %v, want ok %v", err, tc.ok)
			}
		})
	}
}

// Anything on the way to the trust directory that is not only root's refuses the write, which leaves nothing: a
// directory of another user's, one a group can write even if it is wheel or admin, a sticky world-writable one,
// and a link.
func TestWriteTrustedRefusesAnUnsafeAncestor(t *testing.T) {
	uid := uint32(os.Getuid())
	for name, setup := range map[string]func(t *testing.T, root string){
		"another user's": func(t *testing.T, root string) {
			setVar(t, &trustedOwnerUID, uid+1) // the test user is the agent now
		},
		"admin-group-writable": func(t *testing.T, root string) {
			setVar(t, &trustedGroupGIDs, []uint32{0, 80, uint32(os.Getgid())})
			if err := os.MkdirAll(filepath.Join(root, "private/var"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(root, "private/var"), 0o775); err != nil {
				t.Fatal(err)
			}
		},
		"sticky world-writable": func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "private/var"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(root, "private/var"), os.ModeSticky|0o777); err != nil {
				t.Fatal(err)
			}
		},
		"a link": func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "private/var"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), filepath.Join(root, "private/var/wardyn")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			setVar(t, &trustedOwnerUID, uid)
			root := searchableRoot(t)
			setup(t, root)
			err := writeTrusted(root, MacTrustDir, "ca.pem", 0o644, nil, putBytes("CA"))
			if !errors.Is(err, ErrUnsafeParent) {
				t.Fatalf("err = %v, want ErrUnsafeParent", err)
			}
			if _, err := os.Lstat(filepath.Join(root, MacCABundlePath)); err == nil {
				t.Fatal("the CA was written")
			}
		})
	}
}

// An existing 0700 trust directory, or 0700 /private/var/wardyn above it, is root's and passes the root-only rule,
// but the agent could not read the CA through it: both are Wardyn's and are opened up to 0755 at every write.
func TestWriteTrustedOpensUpAnExisting0700WardynDir(t *testing.T) {
	setVar(t, &trustedOwnerUID, uint32(os.Getuid()))
	for _, d := range []string{MacTrustDir, filepath.Dir(MacTrustDir)} {
		t.Run(d, func(t *testing.T) {
			root := searchableRoot(t)
			if err := os.MkdirAll(filepath.Join(root, MacTrustDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(root, d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := writeTrusted(root, MacTrustDir, "ca.pem", 0o644, nil, putBytes("CA")); err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Lstat(filepath.Join(root, d)); err != nil || fi.Mode().Perm() != 0o755 {
				t.Fatalf("%s: %v, %v; want 0755", d, fi, err)
			}
		})
	}
}

// A system directory above the trust directory (/, /private, /private/var) the agent cannot search is refused by
// name, before anything is made or written, and never opened up: trustReachable (Init's check) and the write agree.
func TestTrustRefusesAnUnsearchableSystemDir(t *testing.T) {
	setVar(t, &trustedOwnerUID, uint32(os.Getuid()))
	for _, d := range []string{"/", "/private", "/private/var"} {
		t.Run(d, func(t *testing.T) {
			root := searchableRoot(t)
			if err := os.MkdirAll(filepath.Join(root, "private/var"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(root, d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := trustReachable(root, MacTrustDir, nil); !errors.Is(err, ErrTrustUnreachable) {
				t.Fatalf("trustReachable = %v, want ErrTrustUnreachable", err)
			}
			if err := writeTrusted(root, MacTrustDir, "ca.pem", 0o644, nil, putBytes("CA")); !errors.Is(err, ErrTrustUnreachable) {
				t.Fatalf("writeTrusted = %v, want ErrTrustUnreachable", err)
			}
			if _, err := os.Lstat(filepath.Join(root, "private/var/wardyn")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("/private/var/wardyn was made: %v", err)
			}
			if fi, err := os.Lstat(filepath.Join(root, d)); err != nil || fi.Mode().Perm() != 0o700 {
				t.Errorf("%s: %v, %v; want it left 0700", d, fi, err)
			}
		})
	}
	if err := trustReachable(searchableRoot(t), MacTrustDir, nil); err != nil {
		t.Fatalf("trustReachable on a fresh root = %v, want nil (a missing directory is made later)", err)
	}
}

// dirGID is the group the kernel gave d.
func dirGID(t *testing.T, d string) uint32 {
	t.Helper()
	fi, err := os.Lstat(d)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Gid
}

// agentCanSearch takes the class the kernel takes, not just others' bits: the owner's if the agent owns the
// directory, else the group's if its group is one of the agent's (primary or supplementary), else others'.
func TestAgentCanSearchTakesTheAgentsClass(t *testing.T) {
	uid := uint32(os.Getuid())
	for _, tc := range []struct {
		name  string
		mode  os.FileMode
		agent func(gid uint32) *syscall.Credential
		ok    bool
	}{
		{"0705, a supplementary group's", 0o705, func(g uint32) *syscall.Credential {
			return &syscall.Credential{Uid: uid + 1, Gid: g + 1, Groups: []uint32{g}}
		}, false},
		{"0705, the primary group's", 0o705, func(g uint32) *syscall.Credential { return &syscall.Credential{Uid: uid + 1, Gid: g} }, false},
		{"0705, another's group", 0o705, func(g uint32) *syscall.Credential { return &syscall.Credential{Uid: uid + 1, Gid: g + 1} }, true},
		{"0750, the group's", 0o750, func(g uint32) *syscall.Credential {
			return &syscall.Credential{Uid: uid + 1, Gid: g + 1, Groups: []uint32{g}}
		}, true},
		{"0750, another's group", 0o750, func(g uint32) *syscall.Credential { return &syscall.Credential{Uid: uid + 1, Gid: g + 1} }, false},
		{"0655, its owner", 0o655, func(g uint32) *syscall.Credential { return &syscall.Credential{Uid: uid, Gid: g} }, false},
		{"0705, no agent", 0o705, func(uint32) *syscall.Credential { return nil }, true},
		{"0750, no agent", 0o750, func(uint32) *syscall.Credential { return nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := filepath.Join(t.TempDir(), "d")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			agent := tc.agent(dirGID(t, d))
			if err := os.Chmod(d, tc.mode); err != nil {
				t.Fatal(err)
			}
			fd, err := syscall.Open(d, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(fd)
			err = agentCanSearch(fd, d, agent)
			if tc.ok != (err == nil) || (err != nil && !errors.Is(err, ErrTrustUnreachable)) {
				t.Fatalf("agentCanSearch = %v, want ok %v", err, tc.ok)
			}
		})
	}
}

// A root-owned /private/var whose group is one of the agent's, 0705: others may search it but the agent, taken as
// its group, may not. Init's check and the write refuse it, and nothing is made.
func TestTrustRefusesASystemDirClosedToTheAgentsGroup(t *testing.T) {
	setVar(t, &trustedOwnerUID, uint32(os.Getuid()))
	root := searchableRoot(t)
	v := filepath.Join(root, "private/var")
	if err := os.MkdirAll(v, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(v, 0o705); err != nil {
		t.Fatal(err)
	}
	g := dirGID(t, v)
	agent := &syscall.Credential{Uid: uint32(os.Getuid()) + 1, Gid: g + 1, Groups: []uint32{g + 2, g}} // the lookup's answer
	if err := trustReachable(root, MacTrustDir, agent); !errors.Is(err, ErrTrustUnreachable) {
		t.Fatalf("trustReachable = %v, want ErrTrustUnreachable", err)
	}
	if err := writeTrusted(root, MacTrustDir, "ca.pem", 0o644, agent, putBytes("CA")); !errors.Is(err, ErrTrustUnreachable) {
		t.Fatalf("writeTrusted = %v, want ErrTrustUnreachable", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "private/var/wardyn")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("/private/var/wardyn was made: %v", err)
	}
	if err := trustReachable(root, MacTrustDir, nil); err != nil {
		t.Fatalf("trustReachable for others = %v, want nil: the refusal is the group's", err)
	}
}

// ~/.wardyn becomes the agent's plain folder at every Init, 0700, and an older guest agent's root CA files in it go;
// the agent's own files stay. A link there is refused and changes nothing.
func TestAgentWardynDirIsTheAgents(t *testing.T) {
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	setVar(t, &trustedOwnerUID, uid)
	root := t.TempDir()
	dir := filepath.Join(root, "Users/agent/.wardyn")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"ca.pem", "ca-bundle.pem", "agent-config.json"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := agentWardynDir(root, MacAgentHome, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); !fi.IsDir() || st.Uid != uid || st.Gid != gid || fi.Mode().Perm() != 0o700 {
		t.Errorf("~/.wardyn: %v uid %d gid %d, want 0700 of %d:%d", fi.Mode(), st.Uid, st.Gid, uid, gid)
	}
	es, _ := os.ReadDir(dir)
	if len(es) != 1 || es[0].Name() != "agent-config.json" {
		t.Errorf("~/.wardyn holds %v, want only the agent's agent-config.json", es)
	}

	fresh := t.TempDir()
	if err := agentWardynDir(fresh, MacAgentHome, uid, gid); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(fresh, "Users/agent/.wardyn")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("a missing ~/.wardyn: %v, %v; want made 0700", fi, err)
	}

	linked := t.TempDir()
	elsewhere := t.TempDir()
	if err := os.MkdirAll(filepath.Join(linked, "Users/agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(linked, "Users/agent/.wardyn")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := agentWardynDir(linked, MacAgentHome, uid, gid); !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("a linked ~/.wardyn: err = %v, want ErrUnsafeParent", err)
	}
	if fi, _ := os.Stat(elsewhere); fi.Mode().Perm() != 0o755 {
		t.Errorf("the link's target was changed: %v", fi.Mode())
	}
}
