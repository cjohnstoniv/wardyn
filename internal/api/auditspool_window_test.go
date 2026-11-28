// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestAuditSpoolLongLineReadStopsAtItsOwnNewline: a line longer than the read window is read on only to its own
// newline, so a pass that meets it costs that one line, not the whole backlog behind it, while the drain holds the
// spool's lock. A long torn tail at EOF is still taken whole.
func TestAuditSpoolLongLineReadStopsAtItsOwnNewline(t *testing.T) {
	huge := newTestEvent("egress.deny")
	huge.Data = json.RawMessage(`{"blob":"` + string(bytes.Repeat([]byte("a"), spoolReadWindow+4096)) + `"}`)
	hugeLine, err := json.Marshal(huge)
	if err != nil {
		t.Fatalf("marshal oversized event: %v", err)
	}
	if int64(len(hugeLine)) <= spoolReadWindow {
		t.Fatalf("the oversized line is %d bytes against a %d-byte window; this test no longer reaches the branch it pins",
			len(hugeLine), spoolReadWindow)
	}

	read := func(t *testing.T, file []byte) (lines [][]byte, chunkLen, size int64) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "audit-spool.jsonl")
		if err := os.WriteFile(path, file, 0o600); err != nil {
			t.Fatalf("seed spool: %v", err)
		}
		sp, err := NewAuditSpool(path)
		if err != nil {
			t.Fatalf("NewAuditSpool: %v", err)
		}
		sp.mu.Lock()
		defer sp.mu.Unlock()
		lines, _, chunkLen, err = sp.readWindow(int64(len(file)))
		if err != nil {
			t.Fatalf("readWindow: %v", err)
		}
		return lines, chunkLen, int64(len(file))
	}

	t.Run("a backlog behind the long line is left for the next pass", func(t *testing.T) {
		var file bytes.Buffer
		file.Write(hugeLine)
		file.WriteByte('\n')
		ordinary, err := json.Marshal(newTestEvent("run.kill"))
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		for file.Len() < len(hugeLine)+1+4<<20 {
			file.Write(ordinary)
			file.WriteByte('\n')
		}
		lines, chunkLen, size := read(t, file.Bytes())
		if len(lines) != 1 || chunkLen != int64(len(hugeLine))+1 {
			t.Fatalf("read %d lines, %d of %d bytes; want the one long line and its newline, %d bytes",
				len(lines), chunkLen, size, len(hugeLine)+1)
		}
	})

	t.Run("a long torn tail is kept whole", func(t *testing.T) {
		lines, chunkLen, _ := read(t, hugeLine)
		if len(lines) != 1 || chunkLen != int64(len(hugeLine)) {
			t.Fatalf("read %d lines, %d bytes; want the one torn line, %d bytes", len(lines), chunkLen, len(hugeLine))
		}
	})
}
