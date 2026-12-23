// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package cliprofile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPendingSetupIsKeptUntilItIsCleared(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wardyn") // not made yet: the first setup on a computer writes it
	if err := ClearPendingSetup(dir); err != nil {
		t.Fatalf("clearing none = %v", err)
	}
	want := PendingSetup{Org: "https://org.example", Pool: "Laptop", Default: true}
	if err := WritePendingSetup(dir, want); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadPendingSetup(dir); err != nil || got == nil || *got != want {
		t.Fatalf("ReadPendingSetup = %+v, %v; want %+v", got, err, want)
	}
	if st, err := os.Stat(filepath.Join(dir, pendingName)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("pending setup file: %v, %v; want mode 0600", st, err)
	}
	if err := ClearPendingSetup(dir); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadPendingSetup(dir); err != nil || got != nil {
		t.Fatalf("after clearing = %+v, %v; want none", got, err)
	}
	path := filepath.Join(dir, pendingName)
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPendingSetup(dir); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "Remove it to go on, then give --pool and --default again") {
		t.Fatalf("an invalid file = %v; want its path and the way out", err)
	}
}
