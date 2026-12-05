// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// pqUpstream is a TLS origin offering only groups (nil: Go's defaults) that counts the requests it answered.
func pqUpstream(t *testing.T, groups []tls.CurveID) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
	}))
	srv.TLS = &tls.Config{CurvePreferences: groups}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, &hits
}

// pqMITMProxy is mitmProxy with egress.tls.post_quantum set.
func pqMITMProxy(t *testing.T, upstream *httptest.Server, require bool) (*Proxy, []byte) {
	t.Helper()
	certPEM, keyPEM := genTestCA(t)
	ca, err := newCertAuthority(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	p := newProxy(Options{
		RunID:              uuid.New(),
		Policy:             CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{anthropicHost, "tls.test"}}),
		Sink:               &decisionSink{out: io.Discard, ch: make(chan queuedDecision, 64)},
		Scanner:            scanEngine(t, "alert", scanTestSecret),
		CA:                 ca,
		MITMLLM:            true,
		Resolver:           publicResolver{},
		Dial:               redirectDial(upstreamAddr(upstream)),
		TLSClientConfig:    testInsecureTLSConfig,
		PostQuantumRequire: require,
	})
	return p, certPEM
}

// pqAgent opens a terminated tunnel to the Anthropic host whose agent leg offers only groups (nil: defaults).
func pqAgent(t *testing.T, proxyURL string, caPEM []byte, groups []tls.CurveID) *tls.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(proxyURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "CONNECT "+anthropicHost+":443 HTTP/1.1\r\nHost: "+anthropicHost+":443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	tc := tls.Client(conn, &tls.Config{ServerName: anthropicHost, RootCAs: pool, CurvePreferences: groups})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("agent handshake: %v", err)
	}
	t.Cleanup(func() { _ = tc.Close() })
	return tc
}

// pqPost sends one model request on the tunnel and returns the status.
func pqPost(t *testing.T, tc *tls.Conn, br *bufio.Reader) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(anthropicMessagesBody("hi")))
	req.Header.Set("Content-Type", "application/json")
	if err := req.Write(tc); err != nil {
		t.Fatal(err)
	}
	_ = tc.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func pqRows(p *Proxy) []egress.DecisionLog {
	var out []egress.DecisionLog
	for {
		select {
		case q := <-p.sink.ch:
			out = append(out, q.log)
		default:
			return out
		}
	}
}

// Evidence is per connection: two requests on one reused tunnel both carry that tunnel's agent group and the
// origin connection's group, and a second tunnel carries its own.
func TestPQEvidence_MITMRowsCarryEachLegPerConnection(t *testing.T) {
	up, _ := pqUpstream(t, nil)
	p, caPEM := pqMITMProxy(t, up, false)
	srv := httptest.NewServer(p)
	defer srv.Close()

	classical := pqAgent(t, srv.URL, caPEM, []tls.CurveID{tls.X25519})
	br := bufio.NewReader(classical)
	for range 2 {
		if code := pqPost(t, classical, br); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
	}
	hybrid := pqAgent(t, srv.URL, caPEM, nil)
	if code := pqPost(t, hybrid, bufio.NewReader(hybrid)); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	var agents []string
	for _, d := range pqRows(p) {
		if d.Decision != egress.Allow || d.Request.Method != http.MethodPost {
			continue
		}
		if d.OriginTLSGroup != "X25519MLKEM768" {
			t.Errorf("row %s origin_tls_group = %q, want X25519MLKEM768", d.RuleSource, d.OriginTLSGroup)
		}
		agents = append(agents, d.AgentTLSGroup)
	}
	// Each request writes the same number of allow rows, so the reused tunnel's two requests give twice the
	// rows of the second tunnel's one, all before it.
	n := len(agents) / 3
	want := strings.Repeat("X25519,", 2*n) + strings.TrimSuffix(strings.Repeat("X25519MLKEM768,", n), ",")
	if n == 0 || len(agents)%3 != 0 || strings.Join(agents, ",") != want {
		t.Fatalf("agent_tls_group per row = %v, want X25519 on the reused tunnel's rows, then X25519MLKEM768", agents)
	}
}

// Under require a classical origin is refused in its handshake: the origin answers no request, so no request
// line, header or credential reached it.
func TestPQRequire_ClassicalOriginRefusedBeforeAnyByte(t *testing.T) {
	up, hits := pqUpstream(t, []tls.CurveID{tls.X25519, tls.CurveP256})
	p, caPEM := pqMITMProxy(t, up, true)
	srv := httptest.NewServer(p)
	defer srv.Close()
	tc := pqAgent(t, srv.URL, caPEM, nil)
	// A policy refusal, never the 502 an SDK retries blindly.
	if code := pqPost(t, tc, bufio.NewReader(tc)); code != http.StatusForbidden {
		t.Fatalf("a classical origin under require: status %d, want 403", code)
	}
	if hits.Load() != 0 {
		t.Fatalf("the classical origin served %d request(s) under require", hits.Load())
	}
	var denies []egress.DecisionLog
	for _, d := range pqRows(p) {
		if d.Decision == egress.Deny {
			denies = append(denies, d)
		}
	}
	if len(denies) != 1 || denies[0].RuleSource != ruleSourcePostQuantum || denies[0].OriginTLSGroup != "X25519" ||
		denies[0].AgentTLSGroup != "X25519MLKEM768" || !strings.Contains(denies[0].Cause, "post_quantum is require") {
		t.Fatalf("deny rows = %+v, want one policy:post-quantum row with origin_tls_group X25519", denies)
	}

	hybridUp, hybridHits := pqUpstream(t, nil)
	p2, caPEM2 := pqMITMProxy(t, hybridUp, true)
	srv2 := httptest.NewServer(p2)
	defer srv2.Close()
	tc2 := pqAgent(t, srv2.URL, caPEM2, nil)
	if code := pqPost(t, tc2, bufio.NewReader(tc2)); code != http.StatusOK || hybridHits.Load() != 1 {
		t.Fatalf("a hybrid origin under require: status %d, hits %d", code, hybridHits.Load())
	}
}

// countingListener counts the connections an origin accepted.
func countingListener(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var n atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String(), &n
}

// An opaque tunnel is unobservable: under report its rows say unknown; under require it is refused before the
// dial, so the origin sees no connection and no byte.
func TestPQRequire_OpaqueTunnelForwardsZeroBytes(t *testing.T) {
	for _, require := range []bool{false, true} {
		addr, accepted := countingListener(t)
		p := newProxy(Options{
			RunID:              uuid.New(),
			Policy:             CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"tls.test"}}),
			Sink:               &decisionSink{out: io.Discard, ch: make(chan queuedDecision, 64)},
			Resolver:           publicResolver{},
			Dial:               redirectDial(addr),
			PostQuantumRequire: require,
		})
		srv := httptest.NewServer(p)
		conn, status := connectThrough(t, srv.URL, "tls.test:443")
		_, _ = io.WriteString(conn, "\x16\x03\x01 client hello bytes")
		_ = conn.Close()
		srv.Close()
		rows := pqRows(p)
		if len(rows) == 0 {
			t.Fatalf("require=%v: no row", require)
		}
		d := rows[0]
		if d.AgentTLSGroup != egress.TLSGroupUnknown || d.OriginTLSGroup != egress.TLSGroupUnknown {
			t.Errorf("require=%v: groups = %q/%q, want unknown/unknown", require, d.AgentTLSGroup, d.OriginTLSGroup)
		}
		if !require {
			if !strings.Contains(status, "200") || d.Decision != egress.Allow {
				t.Fatalf("report: status %q, row %s", status, d.Decision)
			}
			continue
		}
		if !strings.Contains(status, "403") || d.Decision != egress.Deny || d.RuleSource != ruleSourcePostQuantum {
			t.Fatalf("require: status %q, row %s %s", status, d.Decision, d.RuleSource)
		}
		if accepted.Load() != 0 {
			t.Fatalf("require: the origin accepted %d connection(s)", accepted.Load())
		}
	}
}

// Under require a plain-HTTP origin is refused before the dial.
func TestPQRequire_PlaintextOriginRefused(t *testing.T) {
	cu := captureUpstream(t, false, "ok")
	p := newProxy(Options{
		RunID:              uuid.New(),
		Policy:             CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"plain.test"}}),
		Sink:               &decisionSink{out: io.Discard, ch: make(chan queuedDecision, 64)},
		Resolver:           publicResolver{},
		Dial:               redirectDial(upstreamAddr(cu.srv)),
		PostQuantumRequire: true,
	})
	srv := httptest.NewServer(p)
	defer srv.Close()
	proxyURL, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL.URL)}}
	resp, err := client.Get("http://plain.test/x")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || cu.reached {
		t.Fatalf("plain origin under require: status %d, reached %v; want 403 and no connection", resp.StatusCode, cu.reached)
	}
	var denies []egress.DecisionLog
	for _, d := range pqRows(p) {
		if d.Decision == egress.Deny {
			denies = append(denies, d)
		}
	}
	if len(denies) != 1 || denies[0].RuleSource != ruleSourcePostQuantum || denies[0].OriginTLSGroup != egress.TLSGroupPlaintext {
		t.Fatalf("deny rows = %+v, want one policy:post-quantum row with origin_tls_group plaintext", denies)
	}
}

func TestPQConfig_TLSPostQuantumValues(t *testing.T) {
	for v, ok := range map[string]bool{"": true, PostQuantumReport: true, PostQuantumRequire: true, "only": false} {
		c := Config{TLSPostQuantum: v}
		if err := c.validateRunTerms(); (err == nil) != ok {
			t.Errorf("tls_post_quantum %q: err = %v", v, err)
		}
	}
}

// The control plane's own endpoint gets the groups; a runner's spool record gets them only from a reader that keeps
// version 3 (TestPQEvidence_SpoolRecordsCarryGroupsFromV3), so a record's digest stays the one older runners replay.
func TestPQEvidence_SpoolRecordsCarryNoGroups(t *testing.T) {
	ev := &egress.TLSEvidence{Agent: "X25519MLKEM768"}
	ev.SetOrigin("SecP256r1MLKEM768")
	cp := &decisionSink{}
	d := egress.DecisionLog{Request: egress.Request{TLS: ev}}
	cp.stampTLS(&d)
	if d.AgentTLSGroup != "X25519MLKEM768" || d.OriginTLSGroup != "SecP256r1MLKEM768" {
		t.Fatalf("control plane row = %q/%q", d.AgentTLSGroup, d.OriginTLSGroup)
	}
	for _, s := range []*decisionSink{{remote: &remoteSink{}}, {local: &runnerspool.Spool{}}} {
		d := egress.DecisionLog{Request: egress.Request{TLS: ev}, AgentTLSGroup: egress.TLSGroupUnknown, OriginTLSGroup: egress.TLSGroupUnknown}
		s.stampTLS(&d)
		if d.AgentTLSGroup != "" || d.OriginTLSGroup != "" {
			t.Fatalf("spool record carries %q/%q", d.AgentTLSGroup, d.OriginTLSGroup)
		}
	}
}

// A remote sink stamps the groups when the connected runner's accept says it keeps version-3 records, and strips them
// below that; the local spool never carries them.
func TestPQEvidence_SpoolRecordsCarryGroupsFromV3(t *testing.T) {
	ev := &egress.TLSEvidence{Agent: "X25519MLKEM768"}
	ev.SetOrigin("SecP256r1MLKEM768")
	remoteAt := func(reader, org int32) func() *decisionSink {
		return func() *decisionSink {
			s := &decisionSink{remote: &remoteSink{}}
			s.remote.readerV.Store(reader)
			s.remote.orgV.Store(org)
			return s
		}
	}
	for _, tc := range []struct {
		name string
		s    func() *decisionSink
		want bool
	}{
		{"remote v2", remoteAt(2, 3), false},
		{"remote v3, organisation unknown", remoteAt(3, 0), false},
		{"remote v3, organisation v2", remoteAt(3, 2), false},
		{"remote v3, organisation v3", remoteAt(3, 3), true},
		{"local", func() *decisionSink { return &decisionSink{local: &runnerspool.Spool{}} }, false},
	} {
		d := egress.DecisionLog{Request: egress.Request{TLS: ev}}
		tc.s().stampTLS(&d)
		got := d.AgentTLSGroup == "X25519MLKEM768" && d.OriginTLSGroup == "SecP256r1MLKEM768"
		if got != tc.want || !tc.want && (d.AgentTLSGroup != "" || d.OriginTLSGroup != "") {
			t.Errorf("%s: groups %q/%q, want kept %v", tc.name, d.AgentTLSGroup, d.OriginTLSGroup, tc.want)
		}
		if v := runnerspool.RecordVersionOf(d); tc.want && v != 3 || !tc.want && v != 1 {
			t.Errorf("%s: record version %d", tc.name, v)
		}
	}
}

// An origin leg is plaintext only when the request had no TLS; an https request whose response shows no TLS state is
// a leg the proxy did not observe, and records unknown. An observed leg records its negotiated group.
func TestPQEvidence_UnobservedHTTPSLegIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		scheme string
		tls    *tls.ConnectionState
		want   string
	}{
		{"https", nil, egress.TLSGroupUnknown},
		{"http", nil, egress.TLSGroupPlaintext},
		{"https", &tls.ConnectionState{CurveID: tls.X25519MLKEM768}, "X25519MLKEM768"},
	} {
		ev := &egress.TLSEvidence{}
		req := httptest.NewRequest(http.MethodGet, tc.scheme+"://origin.example/", nil)
		req = req.WithContext(context.WithValue(req.Context(), tlsEvidenceKey{}, ev))
		noteOriginTLS(req, &http.Response{TLS: tc.tls})
		d := egress.DecisionLog{}
		ev.Stamp(&d)
		if d.OriginTLSGroup != tc.want {
			t.Errorf("%s with TLS state %v: origin_tls_group %q, want %q", tc.scheme, tc.tls != nil, d.OriginTLSGroup, tc.want)
		}
	}
}
