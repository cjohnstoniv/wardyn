// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

import (
	"errors"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

// A list page that shows it is not whole fails the save, the create-only check and the inventory, and the save writes
// nothing. Mutation: accept the page, and each reader acts on part of a listing.
func TestList_AnIncompletePageFailsEveryReader(t *testing.T) {
	for name, spoil := range map[string]func(skip int, page map[string]any) int{
		"a 206 answer": func(int, map[string]any) int { return http.StatusPartialContent },
		"no value array": func(_ int, page map[string]any) int {
			delete(page, "value")
			return http.StatusOK
		},
		"a 404 after the first page": func(skip int, _ map[string]any) int {
			if skip > 0 {
				return http.StatusNotFound
			}
			return http.StatusOK
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeKV(t)
			s := newFakeStore(t, f)
			ctx := t.Context()
			ref := ""
			for _, v := range []string{"a", "b"} {
				w, err := s.PutVersion(ctx, "", "k", ref, []byte(v), false)
				if err != nil {
					t.Fatal(err)
				}
				ref = w.Ref
			}
			if _, err := s.PutVersion(ctx, "", "other", "", []byte("c"), false); err != nil {
				t.Fatal(err)
			}
			sn, _, _, err := s.parse("", "k", ref)
			if err != nil {
				t.Fatal(err)
			}
			withLock(f, func() { f.pageSize, f.spoilPage = 1, spoil })
			puts := countCalls(f, http.MethodPut, "")
			_, putErr := s.PutVersion(ctx, "", "k", ref, []byte("d"), false)
			_, walkErr := s.Walk(ctx)
			for reader, err := range map[string]error{"PutVersion": putErr, "refuseExisting": s.refuseExisting(ctx, sn), "Walk": walkErr} {
				if !errors.Is(err, secretstore.ErrUnavailable) {
					t.Errorf("%s = %v; want an incomplete listing, unavailable", reader, err)
				}
			}
			if n := countCalls(f, http.MethodPut, ""); n != puts {
				t.Errorf("%d writes after the incomplete listing; want none", n-puts)
			}
		})
	}
}

// The rollover counts distinct versions across pages: 40 held under a cap of 41 appends, 41 takes a new name, and an id
// listed twice counts once.
func TestPutVersion_CountsDistinctVersionsAcrossPages(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f, func(c *Config) { c.MaxVersions = 41 })
	ref := ""
	put := func() (sameName bool) {
		t.Helper()
		w, err := s.PutVersion(t.Context(), "", "k", ref, []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		sameName = secretstore.RefObject(w.Ref) == secretstore.RefObject(ref)
		ref = w.Ref
		return sameName
	}
	for range 40 {
		put()
	}
	withLock(f, func() { f.listTwice = true })
	if !put() {
		t.Fatal("the save over 40 versions took a new name; want it appended")
	}
	if put() {
		t.Fatal("the save over 41 versions was appended; want a new name")
	}
}

// A version a whole-looking page leaves out cannot be detected: at a cap of 1 it delays the rollover by a save, and the
// row still reads exactly what that save wrote.
func TestPutVersion_AnUndetectableOmissionOnlyDelaysTheRollover(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f, func(c *Config) { c.MaxVersions = 1 })
	ctx := t.Context()
	w1, err := s.PutVersion(ctx, "", "k", "", []byte("a"), false)
	if err != nil {
		t.Fatal(err)
	}
	_, v1 := secretstore.SplitVersion(w1.Ref)
	withLock(f, func() { f.hideVersions = map[string]bool{v1: true} })
	w2, err := s.PutVersion(ctx, "", "k", w1.Ref, []byte("b"), false)
	if err != nil || secretstore.RefObject(w2.Ref) != secretstore.RefObject(w1.Ref) {
		t.Fatalf("PutVersion = (%+v, %v); want it appended", w2, err)
	}
	if v, err := s.Get(ctx, "", "k", w2.Ref); err != nil || string(v) != "b" {
		t.Fatalf("Get = (%q, %v); want the new value", v, err)
	}
	w3, err := s.PutVersion(ctx, "", "k", w2.Ref, []byte("c"), false)
	if err != nil || secretstore.RefObject(w3.Ref) == secretstore.RefObject(w2.Ref) {
		t.Fatalf("PutVersion = (%+v, %v); want a new name", w3, err)
	}
}
