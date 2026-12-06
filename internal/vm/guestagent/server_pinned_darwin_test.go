// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// pinnedServer is a Server whose Root holds the system roots, with the trust directory's parent a link to a
// directory elsewhere when linked. The test user stands in for root.
func pinnedServer(t *testing.T, linked bool) (s *Server, elsewhere string) {
	t.Helper()
	setVar(t, &trustedOwnerUID, uint32(os.Getuid()))
	s = &Server{Root: searchableRoot(t)}
	if err := os.MkdirAll(s.path("/etc/ssl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(MacSystemRoots), []byte("SYSTEM ROOTS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	elsewhere = t.TempDir()
	if linked {
		if err := os.MkdirAll(s.path(filepath.Dir(filepath.Dir(MacTrustDir))), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, s.path(filepath.Dir(MacTrustDir))); err != nil {
			t.Fatal(err)
		}
	}
	return s, elsewhere
}

func TestDarwinWriteFileWritesThroughThePinnedPath(t *testing.T) {
	s, _ := pinnedServer(t, false)
	f := File{Path: MacClaudeCodeManagedSettingsPath, Mode: 0o644, Content: []byte(`{"a":1}`)}
	if err := s.writeFile(f); err != nil {
		t.Fatal(err)
	}
	dst := s.path(f.Path)
	if b, _ := os.ReadFile(dst); string(b) != `{"a":1}` {
		t.Errorf("content = %q", b)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v; want 0644", fi, err)
	}
}

func TestDarwinWriteFileRefusesALinkedParent(t *testing.T) {
	s, elsewhere := pinnedServer(t, true)
	err := s.writeFile(File{Path: MacCABundlePath, Mode: 0o644, Content: []byte("CA")})
	if !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("err = %v, want ErrUnsafeParent", err)
	}
	emptyDir(t, elsewhere)

	// A managed directory that is itself a link to somewhere else.
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(s.path(MacClaudeCodeManagedDir)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, s.path(MacClaudeCodeManagedDir)); err != nil {
		t.Fatal(err)
	}
	err = s.writeFile(File{Path: MacClaudeCodeManagedSettingsPath, Mode: 0o644, Content: []byte("{}")})
	if !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("managed dir link: err = %v, want ErrUnsafeParent", err)
	}
	emptyDir(t, other)
}

func TestDarwinBuildCABundleRefusesALinkedParent(t *testing.T) {
	s, elsewhere := pinnedServer(t, true)
	err := s.buildCA([]File{{Path: MacCABundlePath, Content: []byte("CA\n")}})
	if !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("err = %v, want ErrUnsafeParent", err)
	}
	emptyDir(t, elsewhere)
}

func TestDarwinBuildCABundleWritesRootsThenTheRunCA(t *testing.T) {
	s, _ := pinnedServer(t, false)
	if err := s.buildCA([]File{{Path: MacCABundlePath, Content: []byte("CA\n")}}); err != nil {
		t.Fatal(err)
	}
	dst := s.path(MacCAFullPath)
	if b, _ := os.ReadFile(dst); string(b) != "SYSTEM ROOTS\nCA\n" {
		t.Errorf("bundle = %q", b)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v; want 0644", fi, err)
	}
	if es, _ := os.ReadDir(filepath.Dir(dst)); len(es) != 1 {
		t.Errorf("a temp file was left: %v", es)
	}
}

func TestDarwinWriteFileReplacesALinkAtTheFileName(t *testing.T) {
	s, _ := pinnedServer(t, false)
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := s.path(MacCodexRequirementsPath)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, dst); err != nil {
		t.Fatal(err)
	}
	if err := s.writeFile(File{Path: MacCodexRequirementsPath, Mode: 0o644, Content: []byte("new")}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("the write followed the link: victim = %q", b)
	}
	if b, _ := os.ReadFile(dst); string(b) != "new" {
		t.Errorf("file = %q", b)
	}
}

// trustServer is newDarwinServer under a temp Root holding the system roots, the test user standing in for root
// and for the agent account.
func trustServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	s, _, _ := newDarwinServer(t)
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	setVar(t, &trustedOwnerUID, uid)
	s.Root = searchableRoot(t)
	s.Cred = &syscall.Credential{Uid: uid, Gid: gid}
	if err := os.MkdirAll(s.path("/etc/ssl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(MacSystemRoots), []byte("SYSTEM ROOTS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return s, h
}

// A runner that predates the trust directory (rollback) sends its exact Init, with the CA at ~/.wardyn/ca.pem: the
// guest writes it in the trust directory, builds the bundle there and names both in the CA variables, and leaves
// no CA in the agent's home.
func TestDarwinInitTakesAnOlderRunnersCA(t *testing.T) {
	s, h := trustServer(t)
	if w := postInit(h, rc13CAInit("CA\n")); w.Code != 200 {
		t.Fatalf("init = %d %s", w.Code, w.Body)
	}
	for _, kv := range []string{"SSL_CERT_FILE=" + MacCAFullPath, "NODE_EXTRA_CA_CERTS=" + MacCABundlePath} {
		if !slices.Contains(s.env, kv) {
			t.Errorf("exec env lacks %s: %v", kv, s.env)
		}
	}
	if b, _ := os.ReadFile(s.path(MacCAFullPath)); string(b) != "SYSTEM ROOTS\nCA\n" {
		t.Errorf("bundle = %q", b)
	}
	if _, err := os.Lstat(s.path(MacLegacyCABundlePath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the CA was written in the agent's home: %v", err)
	}
}

// An Init whose CA cannot be read one way is refused before anything is written: no marker, no file.
func TestDarwinInitRefusesConflictingCAs(t *testing.T) {
	s, h := trustServer(t)
	in := rc13CAInit("A\n")
	in.Files = append(in.Files, File{Path: MacCABundlePath, Mode: 0o644, Content: []byte("B\n")})
	if w := postInit(h, in); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("init = %d %s, want 422", w.Code, w.Body)
	}
	if _, err := os.Lstat(filepath.Join(s.MarkerDir, initMarkerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused Init wrote its marker: %v", err)
	}
	for _, p := range []string{MacClaudeCodeManagedSettingsPath, MacCABundlePath, MacLegacyCABundlePath} {
		if _, err := os.Lstat(s.path(p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was written: %v", p, err)
		}
	}
}

// A system directory on the way to the trust directory the agent cannot search refuses the Init before anything:
// no marker, no file, and the directory is left as it was. Here it is 0705 and its group is one of the agent's, so
// the agent is held to the group's bits even though others may search it.
func TestDarwinInitRefusesAnUnsearchableSystemDir(t *testing.T) {
	s, h := trustServer(t)
	if err := os.MkdirAll(s.path("/private/var"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(s.path("/private/var"), 0o705); err != nil {
		t.Fatal(err)
	}
	g := dirGID(t, s.path("/private/var"))
	s.Cred = &syscall.Credential{Uid: uint32(os.Getuid()) + 1, Gid: g + 1, Groups: []uint32{g}}
	w := postInit(h, Init{Files: []File{
		{Path: MacClaudeCodeManagedSettingsPath, Mode: 0o644, Content: []byte("{}")},
		{Path: MacCABundlePath, Mode: 0o644, Content: []byte("CA\n")},
	}})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), ErrTrustUnreachable.Error()) {
		t.Fatalf("init = %d %s, want 422 naming the unsearchable directory", w.Code, w.Body)
	}
	if _, err := os.Lstat(filepath.Join(s.MarkerDir, initMarkerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused Init wrote its marker: %v", err)
	}
	for _, p := range []string{MacClaudeCodeManagedSettingsPath, MacCABundlePath, MacTrustDir} {
		if _, err := os.Lstat(s.path(p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was written: %v", p, err)
		}
	}
	if fi, err := os.Lstat(s.path("/private/var")); err != nil || fi.Mode().Perm() != 0o705 {
		t.Errorf("/private/var: %v, %v; want it left 0705", fi, err)
	}
}

// A file the runner puts in the trust directory is root's and 0644 whatever it asks: agent_owned and its mode are
// ignored there, so the agent can read the CA and never change it.
func TestDarwinInitTrustFileIgnoresAgentOwnedAndMode(t *testing.T) {
	s, h := trustServer(t)
	uid := uint32(os.Getuid())
	s.Cred = &syscall.Credential{Uid: uid + 1, Gid: s.Cred.Gid} // a chown to the agent would fail, or show
	if w := postInit(h, Init{Files: []File{{Path: MacCABundlePath, Mode: 0o666, AgentOwned: true, Content: []byte("CA\n")}}}); w.Code != 200 {
		t.Fatalf("init = %d %s", w.Code, w.Body)
	}
	fi, err := os.Lstat(s.path(MacCABundlePath))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(s.path(MacCABundlePath)); string(b) != "CA\n" || fi.Mode().Perm() != 0o644 || fi.Sys().(*syscall.Stat_t).Uid != uid {
		t.Fatalf("%s = %q, %v uid %d; want root's (uid %d) 0644", MacCABundlePath, b, fi.Mode(), fi.Sys().(*syscall.Stat_t).Uid, uid)
	}
}

// An Init with the run's CA: the CA and its bundle are root's in the trust directory, which the agent cannot
// change; the agent account's execs name them there; ~/.wardyn is the agent's; and Ready says so to the runner.
func TestDarwinInitPutsTheCAInTheTrustDir(t *testing.T) {
	s, _, _ := newDarwinServer(t)
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	setVar(t, &trustedOwnerUID, uid)
	s.Root = searchableRoot(t)
	s.Cred = &syscall.Credential{Uid: uid, Gid: gid}
	if err := os.MkdirAll(s.path("/etc/ssl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(MacSystemRoots), []byte("SYSTEM ROOTS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, httptest.NewRequest("GET", "/v1/ready", nil))
	var ready Ready
	if err := json.Unmarshal(rw.Body.Bytes(), &ready); err != nil || !ready.TrustDir {
		t.Fatalf("Ready = %s (%v), want trust_dir", rw.Body, err)
	}
	if w := postInit(h, Init{Files: []File{{Path: MacCABundlePath, Mode: 0o644, Content: []byte("CA\n")}}}); w.Code != 200 {
		t.Fatalf("init = %d %s", w.Code, w.Body)
	}
	for _, kv := range []string{"SSL_CERT_FILE=" + MacCAFullPath, "GIT_SSL_CAINFO=" + MacCAFullPath, "NODE_EXTRA_CA_CERTS=" + MacCABundlePath} {
		if !slices.Contains(s.env, kv) {
			t.Errorf("exec env lacks %s: %v", kv, s.env)
		}
	}
	for _, p := range []string{MacCABundlePath, MacCAFullPath} {
		fi, err := os.Lstat(s.path(p))
		if err != nil || fi.Mode().Perm() != 0o644 || fi.Sys().(*syscall.Stat_t).Uid != uid {
			t.Errorf("%s: %v, %v", p, fi, err)
		}
	}
	for d := MacTrustDir; d != "/"; d = filepath.Dir(d) {
		if fi, err := os.Lstat(s.path(d)); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, %v; want a 0755 directory", d, fi, err)
		}
	}
	if fi, err := os.Lstat(s.path(MacAgentHome + "/.wardyn")); err != nil || fi.Mode().Perm() != 0o700 || fi.Sys().(*syscall.Stat_t).Uid != uid {
		t.Errorf("~/.wardyn: %v, %v; want the agent's 0700 folder", fi, err)
	}
}
