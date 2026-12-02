// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type javaDirState struct {
	mode  os.FileMode
	mtime time.Time
	uid   int
}

func javaTreeState(t *testing.T, root string) map[string]javaDirState {
	t.Helper()
	out := map[string]javaDirState{}
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil {
			out[p] = javaDirState{info.Mode(), info.ModTime(), fileUID(info)}
		}
		return nil
	})
	return out
}

func TestMacJavaWorkDir(t *testing.T) {
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	mode := func(p string) os.FileMode {
		st, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return st.Mode()
	}
	t.Run("fresh", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "Library", "java-trust")
		if err := macJavaWorkDir(root, uid, gid); err != nil {
			t.Fatal(err)
		}
		if m := mode(root); m.Perm() != 0o755 || !m.IsDir() {
			t.Errorf("root dir mode %v", m)
		}
		a := filepath.Join(root, "agent")
		if m := mode(a); m.Perm() != 0o700 || !m.IsDir() {
			t.Errorf("agent dir mode %v", m)
		}
		if st, _ := os.Stat(a); fileUID(st) != int(uid) {
			t.Errorf("agent dir owner %d, want %d", fileUID(st), uid)
		}
	})
	t.Run("an existing agent directory is reused and narrowed", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "java-trust")
		if err := os.MkdirAll(filepath.Join(root, "agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, "agent"), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := macJavaWorkDir(root, uid, gid); err != nil {
			t.Fatal(err)
		}
		if m := mode(filepath.Join(root, "agent")); m.Perm() != 0o700 {
			t.Errorf("agent mode %v, want 0700", m)
		}
	})
	t.Run("an aliased ancestor is refused and nothing outside changes", func(t *testing.T) {
		base := t.TempDir()
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(filepath.Join(outside, "java-trust", "agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(base, "alias")); err != nil {
			t.Fatal(err)
		}
		before := javaTreeState(t, outside)
		err := macJavaWorkDir(filepath.Join(base, "alias", "java-trust"), uid, gid)
		if !errors.Is(err, ErrUnsafeParent) {
			t.Errorf("err = %v, want ErrUnsafeParent", err)
		}
		after := javaTreeState(t, outside)
		for p, b := range before {
			if a := after[p]; a != b {
				t.Errorf("%s changed: %+v -> %+v", p, b, a)
			}
		}
	})
	t.Run("agent as a link is refused", func(t *testing.T) {
		base := t.TempDir()
		outside := filepath.Join(base, "outside")
		root := filepath.Join(base, "java-trust")
		for _, d := range []string{outside, root} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(outside, filepath.Join(root, "agent")); err != nil {
			t.Fatal(err)
		}
		before := javaTreeState(t, outside)
		if err := macJavaWorkDir(root, uid, gid); err == nil {
			t.Error("a link at agent was accepted")
		}
		if after := javaTreeState(t, outside); after[outside] != before[outside] {
			t.Errorf("the outside directory changed: %+v -> %+v", before[outside], after[outside])
		}
	})
	t.Run("an unsafe ancestor is refused", func(t *testing.T) {
		base := t.TempDir()
		if err := os.Mkdir(filepath.Join(base, "open"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(base, "open"), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := macJavaWorkDir(filepath.Join(base, "open", "java-trust"), uid, gid); !errors.Is(err, ErrUnsafeParent) {
			t.Errorf("err = %v, want ErrUnsafeParent", err)
		}
	})
	t.Run("no pathname ownership or mode call", func(t *testing.T) {
		f, err := parser.ParseFile(token.NewFileSet(), "macos_javatrust.go", nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "os" {
					switch sel.Sel.Name {
					case "Chown", "Lchown", "Chmod":
						t.Errorf("os.%s is called", sel.Sel.Name)
					}
				}
			}
			return true
		})
	})
}

// macJavaCheck reads and creates nothing: a missing path is "nothing to clean", and everything macJavaWorkDir refuses
// (a linked or unsafe ancestor, agent as a link, another owner's agent directory) is refused here too.
func TestMacJavaCheck(t *testing.T) {
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	t.Run("missing", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "Library", "java-trust")
		if ok, err := macJavaCheck(root, uid); ok || err != nil {
			t.Errorf("missing: %v %v, want false, nil", ok, err)
		}
		if pathExists(filepath.Join(base, "Library")) {
			t.Error("the check created a directory")
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if ok, err := macJavaCheck(root, uid); ok || err != nil {
			t.Errorf("no agent directory: %v %v, want false, nil", ok, err)
		}
		if pathExists(filepath.Join(root, "agent")) {
			t.Error("the check created agent")
		}
	})
	t.Run("present", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "java-trust")
		if err := macJavaWorkDir(root, uid, gid); err != nil {
			t.Fatal(err)
		}
		if ok, err := macJavaCheck(root, uid); !ok || err != nil {
			t.Errorf("present: %v %v", ok, err)
		}
		if ok, err := macJavaCheck(root, uid+1); ok || !errors.Is(err, ErrUnsafeParent) {
			t.Errorf("another owner's agent directory: %v %v, want ErrUnsafeParent", ok, err)
		}
	})
	t.Run("aliased ancestor", func(t *testing.T) {
		base := t.TempDir()
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(filepath.Join(outside, "java-trust", "agent"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(base, "alias")); err != nil {
			t.Fatal(err)
		}
		before := javaTreeState(t, outside)
		if ok, err := macJavaCheck(filepath.Join(base, "alias", "java-trust"), uid); ok || !errors.Is(err, ErrUnsafeParent) {
			t.Errorf("%v %v, want ErrUnsafeParent", ok, err)
		}
		for p, b := range before {
			if a := javaTreeState(t, outside)[p]; a != b {
				t.Errorf("%s changed", p)
			}
		}
	})
	t.Run("agent as a link", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "java-trust")
		if err := os.MkdirAll(filepath.Join(base, "outside"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(base, "outside"), filepath.Join(root, "agent")); err != nil {
			t.Fatal(err)
		}
		if ok, err := macJavaCheck(root, uid); ok || err == nil {
			t.Errorf("a link at agent: %v %v, want an error", ok, err)
		}
	})
}

func pathExists(p string) bool { _, err := os.Lstat(p); return err == nil }
