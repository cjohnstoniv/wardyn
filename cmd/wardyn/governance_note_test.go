// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestNoteHeldChanges: `governance set --reason/--ticket` writes the note on each held change, sends
// nothing when neither flag is set, and says so when nothing was held.
func TestNoteHeldChanges(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.Method+" "+r.URL.Path] = string(body)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(sdk.GovernanceChange{})
	}))
	defer srv.Close()
	c := sdk.New(srv.URL, "tok")
	a, b := uuid.New(), uuid.New()
	held := []sdk.GovernanceChange{{ID: a}, {ID: b}}

	run := func(held []sdk.GovernanceChange, reason, ticket string) (string, error) {
		cmd := &cobra.Command{}
		stderr := &strings.Builder{}
		cmd.SetErr(stderr)
		cmd.SetContext(t.Context())
		err := noteHeldChanges(cmd, c, held, reason, ticket)
		return stderr.String(), err
	}

	if _, err := run(held, "", ""); err != nil || len(got) != 0 {
		t.Fatalf("no flags: err = %v, requests = %v, want none", err, got)
	}
	if msg, err := run(nil, "why", ""); err != nil || !strings.Contains(msg, "no change was held") || len(got) != 0 {
		t.Fatalf("nothing held: err = %v, stderr = %q, requests = %v", err, msg, got)
	}
	if _, err := run(held, "needed for launch", "INC-9"); err != nil {
		t.Fatalf("held changes: %v", err)
	}
	for _, id := range []uuid.UUID{a, b} {
		body, ok := got["PUT /api/v1/governance/changes/"+id.String()+"/note"]
		if !ok || !strings.Contains(body, `"reason":"needed for launch"`) || !strings.Contains(body, `"ticket":"INC-9"`) {
			t.Errorf("note on %s = %q (sent: %v), want the reason and ticket", id, body, ok)
		}
	}
}

// TestGovernanceSetRefusesABadNoteBeforeTheApply: a --reason or --ticket the server would refuse exits 2
// before any request, so the apply is never made with a note that cannot be written.
func TestGovernanceSetRefusesABadNoteBeforeTheApply(t *testing.T) {
	file := writeGovernanceFile(t, sdk.GovernanceDocument{})
	for _, flags := range [][]string{
		{"--reason", strings.Repeat("x", 501)},
		{"--reason", "two\nlines"},
		{"--ticket", strings.Repeat("t", 129)},
		{"--ticket", "INC-1\nINC-2"},
	} {
		cs := newCmdServer(t, http.StatusOK, nil)
		_, _, err := runGovernance(t, cs.URL, append([]string{"set", file}, flags...)...)
		if err == nil || exitCodeFor(err) != 2 || len(cs.reqs) != 0 {
			t.Errorf("%v: err %v (exit %d), %d requests; want exit 2 and none", flags, err, exitCodeFor(err), len(cs.reqs))
		}
	}
}

// TestGovernanceSetSendsTheTrimmedNote: the note written on a held change is the trimmed reason and ticket the
// local check passed, and a note of whitespace alone sends nothing.
func TestGovernanceSetSendsTheTrimmedNote(t *testing.T) {
	held := func(t *testing.T) (*underGovernanceFake, string, string) {
		f, srv := newUnderGovernanceFake(t)
		doc, _ := getUnder(t, srv.URL)
		doc.Deciders["team"] = []sdk.DeciderRule{{Kinds: []string{"egress_domain"}, Who: []string{"unit_admins", "group:team-leads"}}}
		return f, srv.URL, writeGovernanceFile(t, doc)
	}
	reason := strings.Repeat("r", 500)
	f, url, file := held(t)
	if _, stderr, err := runGovernance(t, url, "set", file, "--under", "platform", "--reason", "  "+reason+"\t ", "--ticket", " INC-9 "); err != nil {
		t.Fatalf("padded note: %v\n%s", err, stderr)
	}
	var sent struct{ Reason, Ticket string }
	if err := json.Unmarshal([]byte(f.noteBody), &sent); err != nil || f.notes != 1 || sent.Reason != reason || sent.Ticket != "INC-9" {
		t.Fatalf("notes %d, sent %q (%v); want one note with the trimmed reason and ticket", f.notes, f.noteBody, err)
	}
	f, url, file = held(t)
	if _, stderr, err := runGovernance(t, url, "set", file, "--under", "platform", "--reason", "   ", "--ticket", " "); err != nil || f.notes != 0 {
		t.Fatalf("whitespace note: %v, %d notes sent\n%s", err, f.notes, stderr)
	}
}
