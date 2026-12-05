// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

// A derivation the guest agent refuses for good (tools mode, or a place a base item may not write) ends the
// same way every time until the base's install list or the guest agent changes, so it is kept: derivedFailedFile,
// in the VM directory, holds per base the refused item and the guest's words, and the base is not derived again
// while the file's key still names its current list and guest agent version. A Standard's tools update that
// leaves the agent as it was does not change the key (the Standard's stamp does change). The file is read by
// every process (the serve's, and `macos-vm status`'s own), and survives a restart of runnerd.

// derivedFailedFile is the terminal derivation refusals, per base name.
const derivedFailedFile = "derive-failed.json"

// derivedFailure is one base's terminal refusal. Key is refusalKey (name, the list's digest and the guest agent's
// version): another list or agent is another key, which gets one fresh attempt. Item and Reason are each scrubbed
// and bounded; the caps carry text, scrubbed and bounded once more as a whole.
type derivedFailure struct {
	Key    string `json:"key"`
	Item   string `json:"item,omitempty"`
	Reason string `json:"reason"`
}

// text is the failure in the caps' Reason: the refused item, then the guest's words.
func (f derivedFailure) text() string {
	if f.Item == "" {
		return f.Reason
	}
	return f.Item + ": " + f.Reason
}

// refusalKey names what a guest refusal depends on: the base, its install list and the guest agent whose tools
// mode refuses (Standard's agent, which a derived base's clone keeps).
func refusalKey(name, digest, agentVersion string) string {
	return name + " " + digest + " " + agentVersion
}

// derivedRefusals mark a helper error as the guest's refusal of the install list itself, which no retry changes.
var derivedRefusals = []string{guestagent.ErrToolsRefused.Error(), guestagent.ErrItemDest.Error()}

var (
	// derivedItemRe reads the item out of installItems' error: "base item <name> (<kind>): <cause>".
	derivedItemRe = regexp.MustCompile(`base item (\S+) \((\w+)\): (.*)$`)
	// derivedStageRe is the item stage directory's error, which belongs to no one item.
	derivedStageRe = regexp.MustCompile(`the base items' stage directory: (.*)$`)
	// derivedStatusRe is the guest client's status prefix ahead of the guest's own words.
	derivedStatusRe = regexp.MustCompile(`^guestagent: \d{3} [A-Za-z ]+: `)
)

// terminalFailure reads the helper's error line, as prepareFailure returns it, and says whether it is the
// guest's refusal of an item, with which item and in what words.
func terminalFailure(msg string) (item, reason string, ok bool) {
	if !containsAny(msg, derivedRefusals) {
		return "", "", false
	}
	cause := msg
	if m := derivedItemRe.FindStringSubmatch(msg); m != nil {
		item, cause = m[2]+" item "+m[1], m[3]
	} else if m := derivedStageRe.FindStringSubmatch(msg); m != nil {
		item, cause = "the items' stage directory", m[1]
	}
	cause = derivedStatusRe.ReplaceAllString(strings.TrimSpace(cause), "")
	if q, err := strconv.Unquote(cause); err == nil {
		cause = q
	}
	return item, cause, true
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// failureSince is the helper's last own error line in the log at path after byte off, "" when there is none.
// A log shorter than off was rotated, and is read from its start.
func failureSince(path string, off int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() < off {
		off = 0
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return ""
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, prepareLogLineMax)
	var last string
	for sc.Scan() {
		if l, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), helperFailurePrefix); ok {
			last = l
		}
	}
	return last
}

// readDerivedFailures is the kept refusals; a missing or unreadable file holds none.
func (m *macOSVMs) readDerivedFailures() map[string]derivedFailure {
	out := map[string]derivedFailure{}
	if b, err := os.ReadFile(filepath.Join(m.layout.Root, derivedFailedFile)); err == nil {
		if json.Unmarshal(b, &out) != nil || out == nil {
			return map[string]derivedFailure{}
		}
	}
	return out
}

// derivedFailureFor is the kept refusal of the base named name when it is of key, the base's current one.
func (m *macOSVMs) derivedFailureFor(name, key string) (derivedFailure, bool) {
	f, ok := m.readDerivedFailures()[name]
	return f, ok && f.Key == key
}

// keepDerivedFailure writes the refusal of the base named name, owner-only and atomically.
func (m *macOSVMs) keepDerivedFailure(name string, f derivedFailure) error {
	all := m.readDerivedFailures()
	all[name] = f
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(m.layout.Root, derivedFailedFile+".*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp.Name(), 0o600)
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), filepath.Join(m.layout.Root, derivedFailedFile))
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}
