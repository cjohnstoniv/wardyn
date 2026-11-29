// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// routeTo sends the fixture's dials through fn (mcpFixture.route).
func (f *mcpFixture) routeTo(fn func(target string) string) {
	f.mu.Lock()
	f.route = fn
	f.mu.Unlock()
}

// onPort routes a dial of any target on port to addr: the MCP servers' vetted targets are on 443, the
// control plane's are not.
func onPort(port, addr string) func(string) string {
	return func(target string) string {
		if _, p, err := net.SplitHostPort(target); err == nil && p == port {
			return addr
		}
		return ""
	}
}

// startCountingMismatchPeer is serveH2Frames counting each request it reads (an HTTP/1.1 request, or an HTTP/2
// stream's HEADERS) in reads. It never speaks first, so the sniff sees nothing and the answer is the cause.
func startCountingMismatchPeer(t *testing.T, reads *atomic.Int32) string {
	t.Helper()
	return startTLSPeer(t, noALPNConfig(t), func(tc *tls.Conn) {
		br := bufio.NewReader(tc)
		if !awaitRequest(br) {
			return
		}
		reads.Add(1)
		if _, err := tc.Write([]byte(fieldReportFrames)); err != nil {
			return
		}
		drain(tc, br)
	})
}

// serveDropTheCall answers each HTTP/1.1 request on one connection with 200 and a JSON-RPC result, keeping the
// connection open, until one whose body contains call: it reads that one whole, counts it in calls, and closes
// the connection without answering.
func serveDropTheCall(conn io.ReadWriter, call string, calls *atomic.Int32) {
	br := bufio.NewReader(conn)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), call) {
			calls.Add(1)
			return
		}
		const reply = `{"jsonrpc":"2.0","id":1,"result":{}}`
		if _, err := fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(reply), reply); err != nil {
			return
		}
	}
}

// startPlainPeer is a plain TCP listener handing each connection to serve, closing it afterwards.
func startPlainPeer(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				serve(c)
			}()
		}
	}()
	return ln.Addr().String()
}

// serveRefuseFirstCall writes SETTINGS before reading, as serveSettingsFirst does, and answers each HTTP/2
// request once its body has arrived: the first whose body contains "delete_issue" with RST_STREAM
// REFUSED_STREAM, every other with 200 and a JSON-RPC result. calls counts every delete_issue body it read.
func serveRefuseFirstCall(calls *atomic.Int32) func(*tls.Conn) {
	return func(tc *tls.Conn) {
		if _, err := tc.Write(spaceInPayloadSettings); err != nil {
			return
		}
		pre := make([]byte, len(http2.ClientPreface))
		if _, err := io.ReadFull(tc, pre); err != nil || string(pre) != http2.ClientPreface {
			return
		}
		fr := http2.NewFramer(tc, tc)
		bodies := map[uint32]*bytes.Buffer{}
		var block bytes.Buffer
		enc := hpack.NewEncoder(&block)
		answer := func(id uint32) {
			body := bodies[id].String()
			delete(bodies, id)
			if strings.Contains(body, `"delete_issue"`) && calls.Add(1) == 1 {
				_ = fr.WriteRSTStream(id, http2.ErrCodeRefusedStream)
				return
			}
			block.Reset()
			_ = enc.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
			_ = enc.WriteField(hpack.HeaderField{Name: "content-type", Value: "application/json"})
			_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: block.Bytes(), EndHeaders: true})
			_ = fr.WriteData(id, true, []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
		}
		for {
			f, err := fr.ReadFrame()
			if err != nil {
				return
			}
			switch f := f.(type) {
			case *http2.SettingsFrame:
				if !f.IsAck() {
					_ = fr.WriteSettingsAck()
				}
			case *http2.HeadersFrame:
				bodies[f.StreamID] = &bytes.Buffer{}
				if f.StreamEnded() {
					answer(f.StreamID)
				}
			case *http2.DataFrame:
				if b := bodies[f.StreamID]; b != nil {
					b.Write(f.Data())
					if f.StreamEnded() {
						answer(f.StreamID)
					}
				}
			}
		}
	}
}

// wantRecords checks cp's send records against answered, one post per entry, all for approval id; hit counts
// are not compared (the fixture's hit counter is not these tests' peer).
func wantRecords(t *testing.T, cp *opCP, id uuid.UUID, answered ...bool) {
	t.Helper()
	var got []bool
	for _, r := range cp.records() {
		if r.id != id {
			t.Fatalf("send record %+v names another approval than %s", r, id)
		}
		got = append(got, r.answered)
	}
	if !slices.Equal(got, answered) {
		t.Fatalf("send records answered=%v, want %v", got, answered)
	}
}

// onlyRow returns the id of the one approval row cp raised.
func onlyRow(t *testing.T, cp *opCP) [16]byte {
	t.Helper()
	rows, _ := cp.snapshot()
	if len(rows) != 1 {
		t.Fatalf("rows %+v, want one", rows)
	}
	return rows[0].id
}

// TestMCPApprovedCallIsNotResentOverHTTP2AfterItWasWritten: an approved keyed call whose request was written
// and answered with an HTTP/2 preface is not resent over HTTP/2; its send stays unanswered.
func TestMCPApprovedCallIsNotResentOverHTTP2AfterItWasWritten(t *testing.T) {
	f, cp := newOpFixture(t)
	cp.approve = true
	var reads atomic.Int32
	f.routeTo(onPort("443", startCountingMismatchPeer(t, &reads)))
	rec := f.post(t, mcpToken("codex-cli"), "linear", keyedCall(1, `{"id":"ENG-1"}`, `"step-1"`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "cannot be replayed") || reads.Load() != 1 {
		t.Fatalf("answer %d %q, peer reads %d; want 400 saying the call cannot be replayed, one read", rec.Code, rec.Body.String(), reads.Load())
	}
	findDecision(t, f.buf, ruleSourceUpstreamProtocolMismatch)
	id := onlyRow(t, cp)
	wantRecords(t, cp, id, false)
	again := f.post(t, mcpToken("codex-cli"), "linear", keyedCall(1, `{"id":"ENG-1"}`, `"step-1"`))
	if s := cp.send("step-1"); s.answered {
		t.Fatalf("send %+v, want unanswered", s)
	}
	wantSentText(t, again, cp.send("step-1"))
	if reads.Load() != 1 {
		t.Fatalf("peer reads %d after the repeat, want still 1", reads.Load())
	}
}

// TestMCPApprovedCallIsNotRetriedOnAReusedConnection: an approved call written on a reused connection that
// then drops is not sent again, whatever Idempotency-Key the agent chose.
func TestMCPApprovedCallIsNotRetriedOnAReusedConnection(t *testing.T) {
	f, cp := newOpFixture(t)
	cp.approve = true
	var calls atomic.Int32
	peer := startTLSPeer(t, &tls.Config{Certificates: []tls.Certificate{selfSignedCert(t)}, NextProtos: []string{"http/1.1"}},
		func(tc *tls.Conn) { serveDropTheCall(tc, `"delete_issue"`, &calls) })
	f.routeTo(onPort("443", peer))
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpInit); rec.Code != http.StatusOK {
		t.Fatalf("warm-up answer %d %q, want 200", rec.Code, rec.Body.String())
	}
	rec := f.post(t, mcpToken("codex-cli"), "linear", mcpCall(2, "delete_issue"), "Idempotency-Key", "agent-chosen")
	if rec.Code != http.StatusBadGateway || calls.Load() != 1 {
		t.Fatalf("answer %d %q, peer calls %d; want 502 and one send", rec.Code, rec.Body.String(), calls.Load())
	}
	findDecision(t, f.buf, "builtin:dial-failed")
}

// TestMCPApprovedRelayCallIsNotRetriedOnAReusedConnection is the same through a relay server.
func TestMCPApprovedRelayCallIsNotRetriedOnAReusedConnection(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "mcp__docs__publish", Effect: types.ToolApproveEach}}}, nil, nil)
	f.p.mcp.setApproveEach(&MCPApproveEachConfig{})
	cp := newOpCP(t, f.relay.hitCount)
	(&eachCP{srv: cp.srv}).wire(t, f.p)
	cp.approve = true
	var calls atomic.Int32
	peer := startPlainPeer(t, func(c net.Conn) { serveDropTheCall(c, `"publish"`, &calls) })
	f.routeTo(func(target string) string {
		if target == mcpRelayAddr {
			return peer
		}
		return ""
	})
	if rec := f.post(t, mcpToken("claude-code"), "docs", mcpInit); rec.Code != http.StatusOK {
		t.Fatalf("warm-up answer %d %q, want 200", rec.Code, rec.Body.String())
	}
	rec := f.post(t, mcpToken("claude-code"), "docs", mcpCall(2, "publish"), "Idempotency-Key", "agent-chosen")
	if !strings.Contains(rec.Body.String(), mcpRelayDownMessage) || calls.Load() != 1 {
		t.Fatalf("answer %d %q, peer calls %d; want the relay-down answer and one send", rec.Code, rec.Body.String(), calls.Load())
	}
	findDecision(t, f.buf, ruleSourceMCPRelayDown)
}

// TestMCPApprovedCallToASniffedPeerIsSentOnceOverHTTP2: a peer the post-TLS sniff catches saw no request byte,
// so the approved call is still sent, once, over HTTP/2.
func TestMCPApprovedCallToASniffedPeerIsSentOnceOverHTTP2(t *testing.T) {
	f, cp := newOpFixture(t)
	cp.approve = true
	var c h2Counts
	f.routeTo(onPort("443", startTLSPeer(t, noALPNConfig(t), serveH2Unasked(&c))))
	rec := f.post(t, mcpToken("codex-cli"), "linear", keyedCall(1, `{"id":"ENG-1"}`, `"step-1"`))
	if rec.Code != http.StatusOK || c.h2.Load() != 1 || c.h1.Load() != 0 {
		t.Fatalf("answer %d %q, peer h2 %d h1 %d; want 200, one HTTP/2 send", rec.Code, rec.Body.String(), c.h2.Load(), c.h1.Load())
	}
	wantRecords(t, cp, onlyRow(t, cp), false, true)
	if !cp.send("step-1").answered {
		t.Fatalf("send %+v, want answered", cp.send("step-1"))
	}
}

// TestMCPApprovedCallIsNotRetriedAfterARefusedHTTP2Stream: an approved call whose HTTP/2 stream is refused
// after its body was written is not sent again.
func TestMCPApprovedCallIsNotRetriedAfterARefusedHTTP2Stream(t *testing.T) {
	f, cp := newOpFixture(t)
	cp.approve = true
	var calls atomic.Int32
	f.routeTo(onPort("443", startTLSPeer(t, noALPNConfig(t), serveRefuseFirstCall(&calls))))
	if rec := f.post(t, mcpToken("codex-cli"), "linear", mcpInit); rec.Code != http.StatusOK {
		t.Fatalf("warm-up answer %d %q, want 200", rec.Code, rec.Body.String())
	}
	rec := f.post(t, mcpToken("codex-cli"), "linear", keyedCall(2, `{"id":"ENG-1"}`, `"step-1"`))
	if rec.Code != http.StatusBadGateway || calls.Load() != 1 {
		t.Fatalf("answer %d %q, peer calls %d; want 502 and one send", rec.Code, rec.Body.String(), calls.Load())
	}
	wantRecords(t, cp, onlyRow(t, cp), false)
	again := f.post(t, mcpToken("codex-cli"), "linear", keyedCall(2, `{"id":"ENG-1"}`, `"step-1"`))
	if s := cp.send("step-1"); s.answered {
		t.Fatalf("send %+v, want unanswered", s)
	}
	wantSentText(t, again, cp.send("step-1"))
	if calls.Load() != 1 {
		t.Fatalf("peer calls %d after the repeat, want still 1", calls.Load())
	}
}
