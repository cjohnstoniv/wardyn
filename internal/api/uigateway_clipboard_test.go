// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/headerfold"
	"github.com/cjohnstoniv/wardyn/internal/rfbfilter"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func wsFrame(payload []byte, masked bool) []byte {
	b1 := byte(0)
	if masked {
		b1 = 0x80
	}
	out := []byte{0x82}
	if n := len(payload); n < 126 {
		out = append(out, b1|byte(n))
	} else {
		out = binary.BigEndian.AppendUint16(append(out, b1|126), uint16(n))
	}
	if !masked {
		return append(out, payload...)
	}
	key := []byte{1, 2, 3, 4}
	out = append(out, key...)
	for i, c := range payload {
		out = append(out, c^key[i&3])
	}
	return out
}

func readWSFrame(r *bufio.Reader) ([]byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	n := int(h[1] & 0x7f)
	if n == 126 {
		var l [2]byte
		if _, err := io.ReadFull(r, l[:]); err != nil {
			return nil, err
		}
		n = int(binary.BigEndian.Uint16(l[:]))
	}
	var key [4]byte
	if h[1]&0x80 != 0 {
		if _, err := io.ReadFull(r, key[:]); err != nil {
			return nil, err
		}
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return nil, err
	}
	if h[1]&0x80 != 0 {
		for i := range p {
			p[i] ^= key[i&3]
		}
	}
	return p, nil
}

func rfbCut(typ byte, text string) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{typ, 0, 0, 0}, uint32(len(text))), text...)
}

func rfbServerInit() []byte {
	b := binary.BigEndian.AppendUint16(nil, 1280)
	b = binary.BigEndian.AppendUint16(b, 800)
	b = append(b, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0)
	return append(binary.BigEndian.AppendUint32(b, 4), "desk"...)
}

const (
	copySentinel  = "SENTINEL-copy-out-41c2"
	pasteSentinel = "SENTINEL-paste-in-93d0"
)

// rfbDesktopBackend is a desktop in miniature: websockify's 101, an RFB 3.8 handshake, then one
// ServerCutText and a Bell. It reports the upgrade request's extension offer and what the relay
// let through as the browser's paste. The offer is every value under any spelling of
// Sec-WebSocket-Extensions, so one the relay let through in another spelling still shows.
func rfbDesktopBackend(t *testing.T, extensionOffered chan<- string, pasted chan<- []byte, answerExtension bool) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var offers []string
		for k, vs := range r.Header {
			if headerfold.Fold(k) == headerfold.Fold("Sec-WebSocket-Extensions") {
				offers = append(offers, vs...)
			}
		}
		extensionOffered <- strings.Join(offers, ", ")
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("backend hijack: %v", err)
			return
		}
		defer conn.Close()
		// A long header that quotes a status line: a recording of this desktop starts at its frames all the same.
		head := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nX-Note: " +
			strings.Repeat("HTTP/1.1 101 ", 1600) + "\r\n"
		if answerExtension {
			head += "Sec-WebSocket-Extensions: permessage-deflate\r\n"
		}
		if _, err := io.WriteString(conn, head+"\r\n"); err != nil {
			return
		}
		br := bufio.NewReader(conn)
		for _, msg := range [][]byte{[]byte("RFB 003.008\n"), {1, 1}, {0, 0, 0, 0}} {
			if _, err := conn.Write(wsFrame(msg, false)); err != nil {
				return
			}
			if _, err := readWSFrame(br); err != nil {
				return
			}
		}
		_, _ = conn.Write(append(append(wsFrame(rfbServerInit(), false), wsFrame(rfbCut(3, copySentinel), false)...), wsFrame([]byte{2}, false)...))
		p, err := readWSFrame(br)
		if err == nil {
			pasted <- p
		}
	})
}

type desktopSession struct {
	br   *bufio.Reader
	conn net.Conn
	resp *http.Response
}

// openDesktop runs the browser's half: the upgrade (offering compression, as browsers do) and the
// RFB handshake. It stops at the first normal-phase frame for the test to read.
func openDesktop(t *testing.T, h *uiHarness, app string) desktopSession {
	t.Helper()
	ds := upgradeApp(t, h, app)
	if ds.resp.StatusCode != http.StatusSwitchingProtocols {
		return ds
	}
	for _, reply := range [][]byte{[]byte("RFB 003.008\n"), {1}, {1}} {
		if _, err := readWSFrame(ds.br); err != nil {
			t.Fatalf("handshake read: %v", err)
		}
		if _, err := ds.conn.Write(wsFrame(reply, true)); err != nil {
			t.Fatalf("handshake write: %v", err)
		}
	}
	if init, err := readWSFrame(ds.br); err != nil || !bytes.Equal(init, rfbServerInit()) {
		t.Fatalf("ServerInit through the relay: %x %v", init, err)
	}
	return ds
}

// desktopHarness is the UI harness with the run declaring the noVNC desktop beside its editor.
func desktopHarness(t *testing.T, backend http.Handler, desktop *types.DesktopControls) *uiHarness {
	t.Helper()
	h := newUIHarness(t, backend)
	h.store.putEffectivePolicy(h.run.ID, types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		UIApps:              []types.UIApp{{Name: "code", Port: uiTestPort, Path: "/ide"}, {Name: "novnc", Port: uiTestPort}},
		Desktop:             desktop,
	})
	return h
}

// upgradeApp sends the browser's WebSocket upgrade for app (offering compression, as browsers do).
func upgradeApp(t *testing.T, h *uiHarness, app string) desktopSession {
	t.Helper()
	return upgradeAppWith(t, h, app, h.openAppSession(app))
}

// upgradeAppWith is upgradeApp on a session already opened.
func upgradeAppWith(t *testing.T, h *uiHarness, app string, cookie *http.Cookie) desktopSession {
	t.Helper()
	gw := httptest.NewServer(h.gateway)
	t.Cleanup(gw.Close)
	conn, err := net.Dial("tcp", gw.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	req, _ := http.NewRequest(http.MethodGet, gw.URL+uiRunPrefix+h.run.ID.String()+"/"+app+"/websockify", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Extensions", "permessage-deflate; client_max_window_bits")
	req.Header["Sec_WebSocket_Extensions"] = []string{"permessage-deflate"}
	req.Header["Sec.WebSocket.Extensions"] = []string{"permessage-deflate"}
	req.AddCookie(cookie)
	if err := req.Write(conn); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	return desktopSession{br: br, conn: conn, resp: resp}
}

func clipboardRows(t *testing.T, h *uiHarness, n int) []types.AuditEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows := append(h.audit.auditRows("ui.clipboard.transfer", "denied"), h.audit.auditRows("ui.clipboard.transfer", "success")...)
		if len(rows) >= n || time.Now().After(deadline) {
			return rows
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func digest(s string) string { d := sha256.Sum256([]byte(s)); return hex.EncodeToString(d[:]) }

// The relay under the default rules: the desktop's copy never reaches the browser, the browser's
// paste reaches the desktop, the extension offer never reaches the sandbox, and both transfers are
// audited by direction and size with neither text, nor a digest of it, in any audit row.
func TestUIGateway_ClipboardDefaultsBlockCopyOutAndAuditBoth(t *testing.T) {
	offered, pasted := make(chan string, 1), make(chan []byte, 1)
	h := desktopHarness(t, rfbDesktopBackend(t, offered, pasted, false), nil)
	var sinkMu sync.Mutex
	var sunk []byte
	h.srv.uiDesktopSink = func(uiSession) rfbfilter.Sink {
		return func(_ bool, b []byte) { sinkMu.Lock(); sunk = append(sunk, b...); sinkMu.Unlock() }
	}
	ds := openDesktop(t, h, "novnc")
	if got := <-offered; got != "" {
		t.Fatalf("the sandbox saw a WebSocket extension offer %q", got)
	}
	if next, err := readWSFrame(ds.br); err != nil || !bytes.Equal(next, []byte{2}) {
		t.Fatalf("after ServerInit the browser got %q (err %v), want only the Bell: the copy out must be dropped", next, err)
	}
	paste := rfbCut(6, pasteSentinel)
	if _, err := ds.conn.Write(wsFrame(paste, true)); err != nil {
		t.Fatalf("paste write: %v", err)
	}
	select {
	case got := <-pasted:
		if !bytes.Equal(got, paste) {
			t.Fatalf("the desktop got %x, want the paste %x", got, paste)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an allowed paste never reached the desktop")
	}
	sinkMu.Lock()
	// The sink has the bytes as the browser got them: unmasked server frames carry the Bell, and
	// a dropped copy out never reaches it.
	if bytes.Contains(sunk, []byte(copySentinel)) || !bytes.Contains(sunk, wsFrame([]byte{2}, false)) {
		t.Errorf("the post-filter sink saw the blocked copy out, or missed the Bell: %q", sunk)
	}
	sinkMu.Unlock()
	rows := clipboardRows(t, h, 2)
	want := map[string]struct {
		outcome string
		bytes   int
	}{
		"copy_out": {"denied", len(copySentinel)},
		"paste_in": {"success", len(pasteSentinel)},
	}
	if len(rows) != 2 {
		t.Fatalf("ui.clipboard.transfer rows = %d, want 2", len(rows))
	}
	for _, row := range rows {
		var d struct {
			Direction string `json:"direction"`
			Bytes     int    `json:"bytes"`
		}
		_ = json.Unmarshal(row.Data, &d)
		w := want[d.Direction]
		if row.Outcome != w.outcome || d.Bytes != w.bytes || row.Target != d.Direction {
			t.Errorf("ui.clipboard.transfer row %s/%s %s, want %+v", row.Outcome, row.Target, row.Data, w)
		}
		if strings.Contains(string(row.Data), "sha256") {
			t.Errorf("a ui.clipboard.transfer row carries a digest of the text: %s", row.Data)
		}
	}
	all, _ := json.Marshal(h.audit.snapshot())
	if bytes.Contains(all, []byte(copySentinel)) || bytes.Contains(all, []byte(pasteSentinel)) {
		t.Fatal("clipboard content reached an audit row")
	}
}

// The knob is what the relay reads: a run whose policy opens copy out gets the desktop's copy.
func TestUIGateway_ClipboardFollowsTheRunsDesktopRules(t *testing.T) {
	offered, pasted := make(chan string, 1), make(chan []byte, 1)
	h := desktopHarness(t, rfbDesktopBackend(t, offered, pasted, false),
		&types.DesktopControls{CopyOut: types.TransferAllowed, PasteIn: types.TransferBlocked})
	ds := openDesktop(t, h, "novnc")
	<-offered
	if next, err := readWSFrame(ds.br); err != nil || !strings.Contains(string(next), copySentinel) {
		t.Fatalf("an opened copy out did not reach the browser: %q %v", next, err)
	}
	if rows := clipboardRows(t, h, 1); len(rows) != 1 || rows[0].Outcome != "success" {
		t.Fatalf("ui.clipboard.transfer rows = %+v", rows)
	}
}

// A sandbox that answers with an extension the relay never offered is refused before any byte flows.
func TestUIGateway_ClipboardRefusesANegotiatedExtension(t *testing.T) {
	offered, pasted := make(chan string, 1), make(chan []byte, 1)
	h := desktopHarness(t, rfbDesktopBackend(t, offered, pasted, true), nil)
	ds := upgradeApp(t, h, "novnc")
	<-offered
	if ds.resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("upgrade answered with an extension: %d, want 502", ds.resp.StatusCode)
	}
}

// Only the desktop is filtered: an editor's socket on the same run relays as it came, the
// extension offer and a 0x03 message included, under the defaults that block copy out.
func TestUIGateway_ClipboardLeavesOtherAppsUnfiltered(t *testing.T) {
	offered, pasted := make(chan string, 1), make(chan []byte, 1)
	h := desktopHarness(t, rfbDesktopBackend(t, offered, pasted, false), nil)
	ds := openDesktop(t, h, "code")
	if got := <-offered; got == "" {
		t.Fatal("the relay stripped an editor's extension offer")
	}
	if next, err := readWSFrame(ds.br); err != nil || !strings.Contains(string(next), copySentinel) {
		t.Fatalf("an editor socket was filtered: %q %v", next, err)
	}
	if rows := clipboardRows(t, h, 0); len(rows) != 0 {
		t.Fatalf("an editor socket wrote ui.clipboard.transfer rows: %+v", rows)
	}
}

// The sign-in display is a noVNC desktop in the same sandbox, so its socket gets the same filter and
// frame check as the run's own desktop; an editor's does not.
func TestUIGateway_ClipboardWrapsTheSigninDisplay(t *testing.T) {
	h := desktopHarness(t, http.NotFoundHandler(), nil)
	for app, want := range map[string]bool{"novnc": true, desktopSigninApp: true, "code": false} {
		backend, _ := net.Pipe()
		t.Cleanup(func() { backend.Close() })
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		resp := &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: http.Header{}, Body: backend, Request: req}
		if err := h.srv.uiFilterUpgrade(resp, uiSession{Run: h.run.ID, App: app}); err != nil {
			t.Fatalf("%s: uiFilterUpgrade: %v", app, err)
		}
		if _, filtered := resp.Body.(*rfbfilter.CheckedConn); filtered != want {
			t.Errorf("%s: socket filtered = %v, want %v", app, filtered, want)
		}
	}
}

// A desktop whose server does not open with RFB is closed before a byte reaches the browser, and
// the close is audited by reason only.
func TestUIGateway_ClipboardClosesADesktopThatIsNotRFB(t *testing.T) {
	h := desktopHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_, _ = conn.Write(append(wsFrame([]byte("X"), false), wsFrame(rfbCut(3, copySentinel), false)...))
		_, _ = io.Copy(io.Discard, conn)
	}), nil)
	ds := upgradeApp(t, h, "novnc")
	if ds.resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %d", ds.resp.StatusCode)
	}
	if got, _ := io.ReadAll(ds.br); len(got) != 0 {
		t.Fatalf("a non-RFB desktop reached the browser: %q", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	rows := h.audit.auditRows("ui.clipboard.transfer", "failure")
	for len(rows) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		rows = h.audit.auditRows("ui.clipboard.transfer", "failure")
	}
	if len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"reason":"not_rfb"`) || strings.Contains(string(rows[0].Data), "direction") {
		t.Fatalf("ui.clipboard.transfer failure rows = %+v", rows)
	}
}

// desktopReadStore is the UI harness's store with the envelope read broken on demand: readErr fails
// it, noEnvelope answers a log with no envelope in it.
type desktopReadStore struct {
	*uiMemStore
	mu         sync.Mutex
	readErr    error
	noEnvelope bool
}

func (s *desktopReadStore) set(readErr error, noEnvelope bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readErr, s.noEnvelope = readErr, noEnvelope
}

func (s *desktopReadStore) QueryAuditEvents(ctx context.Context, runID uuid.UUID, limit int) ([]types.AuditEvent, error) {
	s.mu.Lock()
	readErr, none := s.readErr, s.noEnvelope
	s.mu.Unlock()
	if readErr != nil || none {
		return nil, readErr
	}
	return s.uiMemStore.QueryAuditEvents(ctx, runID, limit)
}

// A session opened while the rules could be read, whose desktop socket is upgraded while they
// cannot (the read fails, or the log holds no envelope), is refused with 503: never relayed under
// the defaults, which allow paste in where the run blocks it. No cut text reaches the desktop.
// Once the read answers again, the desktop opens.
func TestUIGateway_ClipboardRefusesWhenTheRulesCannotBeRead(t *testing.T) {
	for _, c := range []struct {
		name       string
		readErr    error
		noEnvelope bool
	}{
		{"the read fails", errors.New("audit store unavailable"), false},
		{"the run has no envelope", nil, true},
	} {
		offered, pasted := make(chan string, 1), make(chan []byte, 1)
		h := desktopHarness(t, rfbDesktopBackend(t, offered, pasted, false),
			&types.DesktopControls{PasteIn: types.TransferBlocked, Upload: types.TransferBlocked})
		st := &desktopReadStore{uiMemStore: h.store}
		h.srv.cfg.Store = st
		cookie := h.openAppSession("novnc")
		st.set(c.readErr, c.noEnvelope)
		ds := upgradeAppWith(t, h, "novnc", cookie)
		<-offered
		body, _ := io.ReadAll(ds.resp.Body)
		if ds.resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), reasonDesktopRulesUnreadable) {
			t.Fatalf("%s: upgrade = %d %s, want 503 %s", c.name, ds.resp.StatusCode, body, reasonDesktopRulesUnreadable)
		}
		_, _ = ds.conn.Write(wsFrame(rfbCut(6, pasteSentinel), true))
		select {
		case got := <-pasted:
			t.Fatalf("%s: the desktop got %q through a refused socket", c.name, got)
		case <-time.After(300 * time.Millisecond):
		}
		st.set(nil, false)
		if ds := openDesktop(t, h, "novnc"); ds.resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("%s, recovered: upgrade = %d, want 101", c.name, ds.resp.StatusCode)
		}
		<-offered
	}
}
