// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
)

// twinOf is an id that shares id's folder key, its first 12 hex digits, and is not id.
func twinOf(id uuid.UUID) uuid.UUID {
	twin := uuid.MustParse(id.String()[:24] + "000000000000")
	if twin == id {
		twin = uuid.MustParse(id.String()[:24] + "111111111111")
	}
	return twin
}

// writeFile makes dir (and its parents) and writes the named file in it.
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ReadKeptRecord returns a record that names a machine by its canonical id, and tells a folder or file that does
// not show which machine it is (a link, a wrong type, bad JSON, no or a bad id) from one that is missing.
func TestReadKeptRecordShowsWhichMachine(t *testing.T) {
	A := uuid.New()
	t.Run("a valid record", func(t *testing.T) {
		dir := t.TempDir()
		if err := macvm.WriteKept(dir, macvm.KeptRecord{ID: A.String(), OwnerHash: "h", RunnerID: "r"}); err != nil {
			t.Fatal(err)
		}
		rec, err := macvm.ReadKeptRecord(dir)
		if err != nil || rec.ID != A.String() || rec.OwnerHash != "h" || rec.RunnerID != "r" {
			t.Fatalf("ReadKeptRecord = %+v, %v", rec, err)
		}
	})
	invalid := map[string]func(t *testing.T, dir string){
		"an empty object":       func(t *testing.T, dir string) { writeFile(t, dir, macvm.KeptFile, `{}`) },
		"an empty id":           func(t *testing.T, dir string) { writeFile(t, dir, macvm.KeptFile, `{"id":""}`) },
		"an id that is no UUID": func(t *testing.T, dir string) { writeFile(t, dir, macvm.KeptFile, `{"id":"not-a-uuid"}`) },
		"an id in upper case": func(t *testing.T, dir string) {
			writeFile(t, dir, macvm.KeptFile, `{"id":"`+strings.ToUpper(A.String())+`"}`)
		},
		"a record that is no JSON": func(t *testing.T, dir string) { writeFile(t, dir, macvm.KeptFile, `{`) },
		"a record that is a link": func(t *testing.T, dir string) {
			target := filepath.Join(t.TempDir(), "record.json")
			writeFile(t, filepath.Dir(target), filepath.Base(target), `{"id":"`+A.String()+`"}`)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, macvm.KeptFile)); err != nil {
				t.Fatal(err)
			}
		},
		"a record that is a directory": func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, macvm.KeptFile), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"a folder that is a link": func(t *testing.T, dir string) {
			real := filepath.Join(t.TempDir(), "m")
			writeFile(t, real, macvm.KeptFile, `{"id":"`+A.String()+`"}`)
			if err := os.Symlink(real, dir); err != nil {
				t.Fatal(err)
			}
		},
		"a folder that is a file": func(t *testing.T, dir string) {
			writeFile(t, filepath.Dir(dir), filepath.Base(dir), `{"id":"`+A.String()+`"}`)
		},
	}
	for name, setup := range invalid {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "kept")
			setup(t, dir)
			_, err := macvm.ReadKeptRecord(dir)
			if !errors.Is(err, macvm.ErrKeptRecordInvalid) || errors.Is(err, macvm.ErrKeptIDMismatch) {
				t.Fatalf("ReadKeptRecord = %v; want ErrKeptRecordInvalid and not ErrKeptIDMismatch", err)
			}
		})
	}
	t.Run("a folder with no record", func(t *testing.T) {
		if _, err := macvm.ReadKeptRecord(t.TempDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadKeptRecord = %v; want os.ErrNotExist", err)
		}
	})
	t.Run("no folder", func(t *testing.T) {
		if _, err := macvm.ReadKeptRecord(filepath.Join(t.TempDir(), "gone")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadKeptRecord = %v; want os.ErrNotExist", err)
		}
	})
}

// KeptCopyOwner names the machine a copy beside a kept folder belongs to by the copy's own record, and refuses
// to say for a copy with no record, a bad one, one of another folder's machines, or a link.
func TestKeptCopyOwnerNamesItsMachineByItsRecord(t *testing.T) {
	A := uuid.New()
	B := twinOf(A)
	C := uuid.New() // another folder key
	if macvm.RunKey(C.String()) == macvm.RunKey(A.String()) {
		t.Fatal("C shares A's key")
	}
	for _, infix := range []string{".update.old-x", ".update"} {
		copyDir := func(t *testing.T) string {
			return filepath.Join(t.TempDir(), macvm.RunKey(A.String())+infix)
		}
		for name, want := range map[string]uuid.UUID{A.String(): A, B.String(): B} {
			t.Run(infix+" naming "+name, func(t *testing.T) {
				dir := copyDir(t)
				writeFile(t, dir, macvm.KeptFile, `{"id":"`+name+`"}`)
				if got, err := macvm.KeptCopyOwner(dir); err != nil || got != want {
					t.Fatalf("KeptCopyOwner = %v, %v; want %v", got, err, want)
				}
			})
		}
		unknown := map[string]func(t *testing.T, dir string){
			"another folder's machine": func(t *testing.T, dir string) { writeFile(t, dir, macvm.KeptFile, `{"id":"`+C.String()+`"}`) },
			"no record":                func(t *testing.T, dir string) { writeFile(t, dir, "disk.img", "x") },
			"a record that is no JSON": func(t *testing.T, dir string) { writeFile(t, dir, macvm.KeptFile, `{`) },
			"a link to a record": func(t *testing.T, dir string) {
				real := filepath.Join(t.TempDir(), "m")
				writeFile(t, real, macvm.KeptFile, `{"id":"`+A.String()+`"}`)
				if err := os.Symlink(real, dir); err != nil {
					t.Fatal(err)
				}
			},
		}
		for name, setup := range unknown {
			t.Run(infix+" with "+name, func(t *testing.T) {
				dir := copyDir(t)
				setup(t, dir)
				if got, err := macvm.KeptCopyOwner(dir); !errors.Is(err, macvm.ErrKeptOwnerUnknown) || got != uuid.Nil {
					t.Fatalf("KeptCopyOwner = %v, %v; want ErrKeptOwnerUnknown", got, err)
				}
			})
		}
	}
}
