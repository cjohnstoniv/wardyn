// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestTailUploader_ShortRunMarksPartOneFinal: a short run's one upload goes to the bare URL
// and names itself the cast's last.
func TestTailUploader_ShortRunMarksPartOneFinal(t *testing.T) {
	ps := newPartServer(t)
	cast := filepath.Join(t.TempDir(), "r.cast")
	writeCast(t, cast, tailHeader+eventLines(2))
	tu := &tailUploader{cast: cast, url: ps.srv.URL + "/rec", part: 1, due: time.Now().Add(time.Hour)}
	if err := tu.flush(true); err != nil {
		t.Fatal(err)
	}
	if got, want := ps.finalMarks(), []string{"1"}; !slices.Equal(got, want) {
		t.Fatalf("final marks = %q, want %q", got, want)
	}
}

// TestTailUploader_LastPartCarriesItsOwnNumber: earlier parts of a multi-part run carry no mark;
// the last carries its own part number.
func TestTailUploader_LastPartCarriesItsOwnNumber(t *testing.T) {
	ev := `[0.5,"o","event"]` + "\n"
	shrinkParts(t, int64(len(tailHeader)+2*len(ev)))
	ps := newPartServer(t)
	cast := filepath.Join(t.TempDir(), "r.cast")
	writeCast(t, cast, tailHeader+eventLines(5))
	tu := &tailUploader{cast: cast, url: ps.srv.URL + "/rec", part: 1, due: time.Now().Add(time.Hour)}
	if err := tu.flush(true); err != nil {
		t.Fatal(err)
	}
	ups := ps.uploads()
	if got, want := ps.finalMarks(), []string{"", "", "3"}; len(ups) != 3 || !slices.Equal(got, want) {
		t.Fatalf("uploads = %d, final marks = %q, want 3 and %q", len(ups), got, want)
	}
	if ups[2].path != "/rec/parts/3" {
		t.Errorf("last part path = %q, want /rec/parts/3", ups[2].path)
	}
}

// TestTailUploader_NothingPendingAfterPartsSendsHeaderOnlyFinalPart: a final flush with every
// byte already sent still sends one more part, the header line alone, so the mark rides a real upload.
func TestTailUploader_NothingPendingAfterPartsSendsHeaderOnlyFinalPart(t *testing.T) {
	ps := newPartServer(t)
	cast := filepath.Join(t.TempDir(), "r.cast")
	writeCast(t, cast, tailHeader+eventLines(2))
	tu := &tailUploader{cast: cast, url: ps.srv.URL + "/rec", part: 1, due: time.Now()}
	if err := tu.flush(false); err != nil { // part 1
		t.Fatal(err)
	}
	writeCast(t, cast, eventLines(1))
	tu.due = time.Now()
	if err := tu.flush(false); err != nil { // part 2
		t.Fatal(err)
	}
	if err := tu.flush(true); err != nil { // nothing pending: part 3
		t.Fatal(err)
	}
	ups := ps.uploads()
	if len(ups) != 3 || ups[2].path != "/rec/parts/3" || ups[2].body != tailHeader {
		t.Fatalf("uploads = %+v, want part 3 holding only the header line", ups)
	}
	if got, want := ps.finalMarks(), []string{"", "", "3"}; !slices.Equal(got, want) {
		t.Fatalf("final marks = %q, want %q", got, want)
	}
	file, _ := os.ReadFile(cast)
	if got := joinParts(t, ups); got != string(file) {
		t.Fatalf("joined parts =\n%q\nwant the cast file\n%q", got, file)
	}
}

// TestUploadLogAndCastFallbackMarkPartOneFinal: the one-PUT plain log and the header-less cast
// fallback are part 1 and carry 1; a mid-run putCast (0) carries none.
func TestUploadLogAndCastFallbackMarkPartOneFinal(t *testing.T) {
	ps := newPartServer(t)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "r.log")
	if err := os.WriteFile(logPath, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := uploadLog(logPath, ps.srv.URL+"/rec", ""); err != nil {
		t.Fatal(err)
	}
	castPath := filepath.Join(dir, "r.cast")
	if err := os.WriteFile(castPath, []byte(`{"version":2`), 0o600); err != nil { // no complete header line
		t.Fatal(err)
	}
	if err := uploadCast(castPath, ps.srv.URL+"/rec", ""); err != nil {
		t.Fatal(err)
	}
	if err := putCast([]byte("{}\n"), ps.srv.URL+"/rec", "", 0); err != nil {
		t.Fatal(err)
	}
	if got, want := ps.finalMarks(), []string{"1", "1", ""}; !slices.Equal(got, want) {
		t.Fatalf("final marks = %q, want %q", got, want)
	}
}
