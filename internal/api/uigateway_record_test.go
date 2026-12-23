// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/rfbfilter"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func desktopFrame(payload string) []byte {
	return append([]byte{0x82, byte(len(payload))}, payload...)
}

// desktopHello is an RFB server's handshake (security None, a 1x1 desktop with no name).
const desktopHello = "RFB 003.008\n\x01\x01\x00\x00\x00\x00" + "\x00\x01\x00\x01\x20\x18\x00\x01" + "\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"

// desktopBell is an RFB Bell; desktopCut is a ServerCutText holding "pw".
const (
	desktopBell = "\x02"
	desktopCut  = "\x03\x00\x00\x00\x00\x00\x00\x02pw"
)

// upgradedDesktop is conn past its upgrade, read as uiFilterUpgrade reads it: into its recorder.
func upgradedDesktop(conn net.Conn) io.Reader {
	return recording.ReadSide(conn, conn.(*recordedConn).rec, func() {})
}

// TestDesktopRecording_PauseGapRow: a screen_actions run's desktop connection is recorded from the
// sandbox side; a pause keeps no frames and writes the gap to the audit log, pause and resume rows
// with its start, end, length and reason; the close stores the playback with that gap.
func TestDesktopRecording_PauseGapRow(t *testing.T) {
	audit := &recRecorder{}
	store := fsRecordingStore(t)
	now := time.Date(2026, 10, 20, 10, 42, 18, 0, time.UTC)
	srv := New(Config{Audit: audit, AdminToken: adminToken, RecordingStore: store})
	srv.cfg.Now = func() time.Time { now = now.Add(time.Second); return now }
	run := types.AgentRun{ID: uuid.New(), RecordingLevel: types.RecordingScreenActions}
	sess := uiSession{Run: run.ID, App: desktopApp, Principal: "alice"}

	sandbox, relay := net.Pipe()
	conn := srv.recordDesktopConn(run, sess, relay, nil)
	if conn == relay {
		t.Fatal("a screen_actions desktop connection was not recorded")
	}
	stream := upgradedDesktop(conn)
	sent := make(chan []byte, 4)
	go func() {
		for b := range sent {
			_, _ = sandbox.Write(b)
		}
		_ = sandbox.Close()
	}()
	read := func(n int) {
		buf := make([]byte, n)
		if _, err := io.ReadFull(stream, buf); err != nil {
			t.Fatal(err)
		}
	}
	sent <- desktopFrame(desktopHello)
	read(2 + len(desktopHello))
	if !srv.PauseDesktopRecording(context.Background(), run, "you took over to sign in", "signin-1") {
		t.Fatal("pause refused")
	}
	sent <- desktopFrame(desktopBell)
	read(3)
	if !srv.ResumeDesktopRecording(context.Background(), run, "signin-1") {
		t.Fatal("resume refused")
	}
	sent <- desktopFrame(desktopBell + desktopCut)
	read(3 + len(desktopCut))
	close(sent)
	_ = conn.Close()

	var pause, resume, write map[string]any
	for _, ev := range audit.snapshot() {
		switch ev.Action {
		case "desktop.recording.pause":
			pause = auditData(t, ev)
		case "desktop.recording.resume":
			resume = auditData(t, ev)
		case "desktop.recording.write":
			write = auditData(t, ev)
		}
	}
	if pause == nil || pause["reason"] != "you took over to sign in" || pause["gap_start"] == nil {
		t.Fatalf("pause row = %v", pause)
	}
	if resume == nil || resume["gap_start"] != pause["gap_start"] || resume["gap_end"] == nil || resume["gap_ms"] == nil ||
		resume["reason"] != "you took over to sign in" {
		t.Fatalf("resume row = %v", resume)
	}
	if write == nil || write["format"] != "novnc-playback" || write["clipboard_omitted"] != float64(1) {
		t.Fatalf("write row = %v", write)
	}
	rc, err := store.OpenCast(context.Background(), write["key"].(string))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	var pb recording.RFBPlayback
	if err := json.NewDecoder(rc).Decode(&pb); err != nil {
		t.Fatal(err)
	}
	if len(pb.Frames) != 2 || pb.ClipboardOmitted != 1 || len(pb.Gaps) != 1 || pb.Gaps[0].Reason != "you took over to sign in" || pb.Gaps[0].EndMS == 0 {
		t.Fatalf("stored playback = %+v", pb)
	}
}

// TestDesktopRecording_StoppedEarlyIsOnTheWriteRow: a recorder that met a server message it cannot follow
// stops keeping frames, and the desktop.recording.write row carries stopped_ms and a Warn is logged, so
// the cast does not read as a complete success. A recording that ran to its end carries no stopped_ms.
func TestDesktopRecording_StoppedEarlyIsOnTheWriteRow(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	write := func(t *testing.T, messages ...string) map[string]any {
		t.Helper()
		audit := &recRecorder{}
		now := time.Now().UTC()
		srv := New(Config{Audit: audit, AdminToken: adminToken, RecordingStore: fsRecordingStore(t)})
		srv.cfg.Now = func() time.Time { now = now.Add(time.Second); return now }
		run := types.AgentRun{ID: uuid.New(), RecordingLevel: types.RecordingScreenActions}
		sandbox, relay := net.Pipe()
		conn := srv.recordDesktopConn(run, uiSession{Run: run.ID, App: desktopApp, Principal: "alice"}, relay, nil)
		go func() {
			for _, b := range append([][]byte{desktopFrame(desktopHello)}, desktopFrames(messages)...) {
				_, _ = sandbox.Write(b)
			}
			_ = sandbox.Close()
		}()
		_, _ = io.Copy(io.Discard, upgradedDesktop(conn))
		_ = conn.Close()
		for _, ev := range audit.snapshot() {
			if ev.Action == "desktop.recording.write" {
				return auditData(t, ev)
			}
		}
		t.Fatal("no desktop.recording.write row")
		return nil
	}

	// Message type 99 is not an RFB server message.
	stopped := write(t, "\x63hunter2", desktopBell)
	if ms, _ := stopped["stopped_ms"].(float64); ms <= 0 {
		t.Fatalf("write row = %v, want stopped_ms > 0", stopped)
	}
	if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "stopped early") || !strings.Contains(got, "stopped_ms=") {
		t.Fatalf("log = %q, want a Warn naming the early stop", got)
	}

	if whole := write(t, desktopBell); whole["stopped_ms"] != nil {
		t.Fatalf("a recording that ran to its end carries stopped_ms: %v", whole)
	}
}

func desktopFrames(messages []string) [][]byte {
	out := make([][]byte, 0, len(messages))
	for _, m := range messages {
		out = append(out, desktopFrame(m))
	}
	return out
}

// TestDesktopRecording_OnlyScreenActionsDesktops: every other connection is relayed untouched,
// including a desktop at terminal, one whose organisation keeps no recordings, and another app. A run
// its runner declined to record is recorded by this relay.
func TestDesktopRecording_OnlyScreenActionsDesktops(t *testing.T) {
	_, relay := net.Pipe()
	screen := types.AgentRun{ID: uuid.New(), RecordingLevel: types.RecordingScreenActions}
	on := New(Config{Audit: &recRecorder{}, AdminToken: adminToken, RecordingStore: fsRecordingStore(t)})
	declined := types.AgentRun{ID: uuid.New(), RecordingLevel: types.RecordingScreenActions, NotRecorded: types.NotRecordedRunnerDeclined}
	if on.recordDesktopConn(declined, uiSession{Run: declined.ID, App: desktopApp}, relay, nil) == relay {
		t.Error("runner declined: the desktop connection was not recorded")
	}
	off := New(Config{Audit: &recRecorder{}, AdminToken: adminToken})
	for _, tc := range []struct {
		name string
		srv  *Server
		run  types.AgentRun
		app  string
	}{
		{"terminal level", on, types.AgentRun{ID: uuid.New()}, desktopApp},
		{"policy off", on, types.AgentRun{ID: uuid.New(), RecordingLevel: types.RecordingOff, NotRecorded: types.NotRecordedPolicyOff}, desktopApp},
		{"store off", off, screen, desktopApp},
		{"another app", on, screen, "code-server"},
	} {
		if got := tc.srv.recordDesktopConn(tc.run, uiSession{Run: tc.run.ID, App: tc.app}, relay, nil); got != relay {
			t.Errorf("%s: the connection was wrapped", tc.name)
		}
	}
}

// TestStopRefusedRecording: every refusal stops a recorded connection's recording, with its fixed words, a pixel
// format's naming the format, or with none for a refusal before the desktop's first message; an unrecorded
// connection (no recorder) is left alone.
func TestStopRefusedRecording(t *testing.T) {
	stopRefusedRecording(nil, &rfbfilter.Refusal{Kind: "a message from the browser that it cannot follow", Err: errors.New("rfb relay: client message type 7")})
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{&rfbfilter.Refusal{Kind: "a message from the desktop that it cannot follow", Err: errors.New("rfb relay: rectangle encoding 5")},
			"Wardyn refused a message from the desktop that it cannot follow"},
		{&rfbfilter.PixelFormatError{Pixels: [13]byte{8, 8, 0, 1, 0, 7, 0, 7, 0, 3, 5, 2, 0}}, desktopStopPixels +
			"8 bits per pixel, depth 8, little-endian true colour, maxima of 7, 7 and 3 and shifts of 5, 2 and 0 for red, green and blue"},
		{rfbfilter.ErrNotRFB, ""},
	} {
		rec := recording.NewRFBFrameRecorder(time.Now)
		if stopRefusedRecording(rec, tc.err); rec.StopReason() != tc.reason || rec.StoppedMS() == 0 {
			t.Fatalf("%v: stop mark at %d ms for %q, want one for %q", tc.err, rec.StoppedMS(), rec.StopReason(), tc.reason)
		}
	}
}
