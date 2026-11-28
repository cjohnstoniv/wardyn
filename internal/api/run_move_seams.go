// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"slices"
	"strings"
)

// harnessResume is the conversation a stopped pause recorded for its run's harness (agent-run --at-pause, which
// also writes it to session.json on the run's work drive, where the revive's launcher reads it). Resumable is true
// only for a harness proven to resume by id with an id recorded.
type harnessResume struct {
	Harness        string
	Resumable      bool
	ConversationID string
	ProjectPath    string
}

// resumableHarnesses are the harnesses whose launcher resumes a recorded conversation by id. Every other harness is
// not resumable until it is proven to be.
var resumableHarnesses = []string{"claude-code", "codex-cli"}

// atPauseOutputMax bounds what parseAtPause reads of agent-run --at-pause's output.
const atPauseOutputMax = 8 << 10

// parseAtPause reads agent-run --at-pause's output: its last line is the session record. Anything else, an image
// without the mode included, is not resumable (ok false).
func parseAtPause(out string) (h harnessResume, ok bool) {
	if len(out) > atPauseOutputMax {
		return harnessResume{}, false
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var rec struct {
		Harness        string `json:"harness"`
		ConversationID string `json:"conversation_id"`
		ProjectPath    string `json:"project_path"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(lines[len(lines)-1])), &rec); err != nil || rec.Harness == "" {
		return harnessResume{}, false
	}
	h = harnessResume{Harness: rec.Harness, ConversationID: rec.ConversationID, ProjectPath: rec.ProjectPath}
	h.Resumable = slices.Contains(resumableHarnesses, h.Harness) && h.ConversationID != ""
	return h, true
}

// harnessAudit is h's value on the run.pause row.
func harnessAudit(h harnessResume, ok bool) map[string]any {
	if !ok {
		return map[string]any{"resumable": false, "at_pause": "unsupported"}
	}
	return map[string]any{"harness": h.Harness, "resumable": h.Resumable, "conversation_id": h.ConversationID,
		"project_path": h.ProjectPath, "at_pause": "ok"}
}
