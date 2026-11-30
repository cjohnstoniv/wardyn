// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

const hxPath = "/v1/items"

// hxRules give hxPath on hrHost effect and allow everything else there.
func hxRules(effect types.HostRuleEffect) []types.HostRuleSet {
	return []types.HostRuleSet{{Rules: []types.HostRule{
		{Host: hrHost, Paths: []string{hxPath}, Effect: effect},
		{Host: hrHost, Effect: types.HostRuleAllow},
	}}}
}

// hxProxy is a proxy whose rules decide hxPath on hrHost by its exact bytes, with a control plane. Its cleanup
// waits for every exact slot of the process to be given back.
func hxProxy(t *testing.T, effect types.HostRuleEffect) (*Proxy, *bytes.Buffer, *hcCP) {
	t.Helper()
	p, buf := hcProxy(t, types.RunPolicySpec{HostRules: hxRules(effect)})
	cp := newHCCP(t, p)
	t.Cleanup(func() { hcWait(t, "every exact slot given back", func() bool { return len(exactProcessSlots) == 0 }) })
	return p, buf, cp
}

func hxReq(t *testing.T, ctx context.Context, method, target string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func hxSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// hxRefusedBy reports the rule source of err's refusal row, or "".
func hxRefusedBy(err error) string {
	var hr *hostRuleRefusal
	if !errors.As(err, &hr) {
		return ""
	}
	return hr.log.RuleSource
}

// hxScopes is every scope the control plane was asked about, in order.
func (c *hcCP) hxScopes() []types.HostCallScope {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]types.HostCallScope, 0, len(c.rows))
	for _, r := range c.rows {
		out = append(out, r.scope)
	}
	return out
}

// TestHostExactL1GateCallers: what each caller does by effect. The plain lane's first look and the lane gate
// pass an approve_each request on unheld, the via_org sandbox side re-arms for it as for a hold, the outbound
// gate holds it by its exact bytes, and a send of the proxy's own passes everything.
func TestHostExactL1GateCallers(t *testing.T) {
	type want struct{ firstLook, laneGate, viaOrgRearm, outbound, ownSend string }
	for _, tc := range []struct {
		name     string
		effect   types.HostRuleEffect
		override bool
		want     want
	}{
		{"deny", types.HostRuleDeny, false, want{"refuse", "refuse", "no", "refuse", "pass"}},
		{"override header", types.HostRuleAllow, true, want{"refuse", "refuse", "no", "refuse", "pass"}},
		{"hold", types.HostRuleHold, false, want{"pass", "hold", "yes", "hold", "pass"}},
		{"approve_each", types.HostRuleApproveEach, false, want{"pass", "pass", "yes", "exact", "pass"}},
		{"allow", types.HostRuleAllow, false, want{"pass", "pass", "no", "pass", "pass"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, cp := hxProxy(t, tc.effect)
			cp.newState = types.ApprovalApproved
			mk := func() *http.Request {
				r := hxReq(t, t.Context(), http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader(`{"a":1}`))
				if tc.override {
					r.Header.Set("X-HTTP-Method-Override", "DELETE")
				}
				return r
			}
			raises := func() int { _, n, _ := cp.counts(); return n }
			got := want{}
			if p.hostRuleRefusedNotHeld(httptest.NewRecorder(), mk(), hrHost, 80) {
				got.firstLook = "refuse"
			} else {
				got.firstLook = "pass"
			}
			before := raises()
			_, refused := p.hostRuleRefused(httptest.NewRecorder(), mk(), hrHost, 80)
			switch {
			case refused:
				got.laneGate = "refuse"
			case raises() > before:
				got.laneGate = "hold"
			default:
				got.laneGate = "pass"
			}
			got.viaOrgRearm = "no"
			if r := mk(); func() bool { _, held, _ := p.hostRuleVerdict(r, hrHost, requestEscapedPath(r)); return held }() {
				got.viaOrgRearm = "yes" // mitm.go re-arms by the hold window exactly when held
			}
			before = raises()
			out, err := p.outboundHostRuleRefused(mk())
			switch {
			case err != nil:
				got.outbound = "refuse"
			case raises() > before && isExactSend(out):
				got.outbound = "exact"
				if s := cp.hxScopes(); s[len(s)-1].Exact == nil {
					t.Errorf("the outbound gate's exact raise carries no exact scope")
				}
			case out.Context().Value(hostCallAdmittedKey{}) != nil: // held here; the lane gate's yes is kept for the run
				got.outbound = "hold"
			default:
				got.outbound = "pass"
			}
			if out != nil && out.Body != nil {
				_ = out.Body.Close()
			}
			before = raises()
			own := mk()
			own = own.WithContext(withProxyOwnSend(own.Context()))
			if _, err := p.outboundHostRuleRefused(own); err == nil && raises() == before {
				got.ownSend = "pass"
			} else {
				got.ownSend = fmt.Sprintf("err %v, raises %d", err, raises()-before)
			}
			if got != tc.want {
				t.Errorf("callers = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// countingReader counts the reads made of it.
type countingReader struct {
	reads atomic.Int32
	r     io.Reader
}

func (c *countingReader) Read(b []byte) (int, error) { c.reads.Add(1); return c.r.Read(b) }

// TestHostExactQ2RefusedBeforeAsking: each request the gate cannot bind is refused exact-refused before any raise,
// with its slot given back; the boundaries, a nil body and http.NoBody are admitted.
func TestHostExactQ2RefusedBeforeAsking(t *testing.T) {
	const maxB = types.MaxHostExactBytes
	declared := &countingReader{r: strings.NewReader("x")}
	for _, tc := range []struct {
		name   string
		target string
		body   io.Reader
		edit   func(p *Proxy, r *http.Request)
		detail string
	}{
		{"a declared trailer", "", strings.NewReader("{}"), func(_ *Proxy, r *http.Request) { r.Trailer = http.Header{"X-Sum": nil} }, exactTrailerText},
		{"a Trailer header", "", strings.NewReader("{}"), func(_ *Proxy, r *http.Request) { r.Header.Set("Trailer", "X-Sum") }, exactTrailerText},
		{"two Content-Type lines", "", nil, func(_ *Proxy, r *http.Request) { r.Header["Content-Type"] = []string{"a/b", "a/b"} }, exactHeaderText},
		{"two Content-Encoding lines", "", nil, func(_ *Proxy, r *http.Request) { r.Header["Content-Encoding"] = []string{"gzip", "gzip"} }, exactHeaderText},
		{"a Content-Type in another case beside one", "", nil, func(_ *Proxy, r *http.Request) {
			r.Header["Content-Type"], r.Header["content-type"] = []string{"a/b"}, []string{"a/b"}
		}, exactHeaderText},
		{"an empty Content-Type", "", nil, func(_ *Proxy, r *http.Request) { r.Header["Content-Type"] = []string{""} }, exactHeaderText},
		{"an empty Content-Encoding", "", nil, func(_ *Proxy, r *http.Request) { r.Header["Content-Encoding"] = []string{""} }, exactHeaderText},
		{"an unparseable Content-Type", "", nil, func(_ *Proxy, r *http.Request) { r.Header.Set("Content-Type", "/json") }, exactHeaderText},
		{"a media type off the pattern", "", nil, func(_ *Proxy, r *http.Request) {
			r.Header.Set("Content-Type", "application/"+strings.Repeat("a", 65))
		}, exactHeaderText},
		{"an encoding off the pattern", "", nil, func(_ *Proxy, r *http.Request) { r.Header.Set("Content-Encoding", "gzip;q=1") }, exactHeaderText},
		{"an uppercase encoding", "", nil, func(_ *Proxy, r *http.Request) { r.Header.Set("Content-Encoding", "GZIP") }, exactHeaderText},
		{"an encoding over 64 bytes", "", nil, func(_ *Proxy, r *http.Request) { r.Header.Set("Content-Encoding", strings.Repeat("a", 65)) }, exactHeaderText},
		{"a declared length over 1 MiB", "", declared, func(_ *Proxy, r *http.Request) { r.ContentLength = maxB + 1 }, exactSizeText},
		{"a body read over 1 MiB", "", io.LimitReader(zeroReader{}, maxB+1), func(_ *Proxy, r *http.Request) { r.ContentLength = -1 }, exactSizeText},
		{"a query over 1 MiB", "?" + strings.Repeat("q", maxB+1), nil, nil, exactSizeText},
		{"a read error", "", iotest.ErrReader(errors.New("reset")), func(_ *Proxy, r *http.Request) { r.ContentLength = -1 }, exactReadText},
		{"a host remembered as speaking HTTP/2 unasked", "https", nil, func(p *Proxy, _ *http.Request) {
			p.h2.hosts.Store(memoKey(hrHost, "443"), true)
		}, exactH2Text},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, cp := hxProxy(t, types.HostRuleApproveEach)
			cp.newState = types.ApprovalApproved
			target := "http://" + hrHost + hxPath + tc.target
			if tc.target == "https" {
				target = "https://" + hrHost + hxPath
			}
			req := hxReq(t, t.Context(), http.MethodPost, target, tc.body)
			if tc.edit != nil {
				tc.edit(p, req)
			}
			_, err := p.outboundHostRuleRefused(req)
			var hr *hostRuleRefusal
			if !errors.As(err, &hr) || hr.log.RuleSource != ruleSourceHostRuleExactRefused || hr.hold == nil || hr.hold.detail != tc.detail {
				t.Fatalf("err = %v (%+v), want %s with %q", err, hr, ruleSourceHostRuleExactRefused, tc.detail)
			}
			if _, raises, _ := cp.counts(); raises != 0 || len(p.exactSlots) != 0 {
				t.Errorf("raises %d, slots held %d, want none", raises, len(p.exactSlots))
			}
		})
	}
	if n := declared.reads.Load(); n != 0 {
		t.Errorf("a declared length over 1 MiB read the body %d times, want none", n)
	}
	t.Run("admitted", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			query  string
			body   func() io.Reader
			noBody bool
			n      int
		}{
			{"a body of exactly 1 MiB", "", func() io.Reader { return io.LimitReader(zeroReader{}, maxB) }, false, maxB},
			{"a query of exactly 1 MiB", strings.Repeat("q", maxB), func() io.Reader { return nil }, false, 0},
			{"a nil body", "", func() io.Reader { return nil }, false, 0},
			{"http.NoBody", "", func() io.Reader { return nil }, true, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, _, cp := hxProxy(t, types.HostRuleApproveEach)
				cp.newState = types.ApprovalApproved
				target := "http://" + hrHost + hxPath
				if tc.query != "" {
					target += "?" + tc.query
				}
				req := hxReq(t, t.Context(), http.MethodPost, target, tc.body())
				if tc.noBody {
					req.Body = http.NoBody
				}
				out, err := p.outboundHostRuleRefused(req)
				if err != nil || !isExactSend(out) {
					t.Fatalf("err = %v, exact send %v, want admitted", err, err == nil && isExactSend(out))
				}
				body, ok := out.Body.(*exactBody)
				if !ok || out.ContentLength != int64(tc.n) || out.GetBody != nil {
					t.Fatalf("sent body %T, length %d, GetBody set %v; want an exactBody of %d", out.Body, out.ContentLength, out.GetBody != nil, tc.n)
				}
				e := cp.hxScopes()[0].Exact
				if e.BodyBytes != tc.n || e.QueryBytes != len(tc.query) || (tc.n == 0 && e.BodySHA256 != hxSum(nil)) {
					t.Errorf("bound body %d %s, query %d; want %d and %d", e.BodyBytes, e.BodySHA256, e.QueryBytes, tc.n, len(tc.query))
				}
				_ = body.Close()
			})
		}
	})
}

// zeroReader reads zeros forever.
type zeroReader struct{}

func (zeroReader) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// TestHostExactQ5SecondLook: a second look at an admitted forward passes it when its key and its unread reader are
// the ones approved, refuses it once that reader was read, judges another reader anew, and holds a forward with no
// admission. A deny landed since the release refuses it and gives the slot back.
func TestHostExactQ5SecondLook(t *testing.T) {
	admit := func(t *testing.T) (*Proxy, *bytes.Buffer, *hcCP, *http.Request) {
		p, buf, cp := hxProxy(t, types.HostRuleApproveEach)
		cp.newState = types.ApprovalApproved
		out, err := p.outboundHostRuleRefused(hxReq(t, t.Context(), http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader(`{"a":1}`)))
		if err != nil {
			t.Fatal(err)
		}
		return p, buf, cp, out
	}
	raises := func(cp *hcCP) int { _, n, _ := cp.counts(); return n }
	t.Run("same key, admitted reader, unread", func(t *testing.T) {
		p, _, cp, out := admit(t)
		again, err := p.outboundHostRuleRefused(out)
		if err != nil || again != out || raises(cp) != 1 {
			t.Fatalf("second look: err %v, same request %v, raises %d; want a pass with no new raise", err, again == out, raises(cp))
		}
		_ = out.Body.Close()
	})
	t.Run("admitted reader read in part", func(t *testing.T) {
		p, _, _, out := admit(t)
		_, _ = out.Body.Read(make([]byte, 1))
		if _, err := p.outboundHostRuleRefused(out); hxRefusedBy(err) != ruleSourceHostRuleExactRefused {
			t.Fatalf("err = %v, want %s", err, ruleSourceHostRuleExactRefused)
		}
		if len(p.exactSlots) != 0 {
			t.Errorf("a refused second look kept its slot")
		}
	})
	t.Run("same key, another reader", func(t *testing.T) {
		p, _, cp, out := admit(t)
		other := out.Clone(out.Context())
		other.Body = io.NopCloser(strings.NewReader(`{"a":1}`))
		again, err := p.outboundHostRuleRefused(other)
		if err != nil || raises(cp) != 2 || again.Body == out.Body {
			t.Fatalf("err %v, raises %d; want it judged anew (a second raise and its own buffer)", err, raises(cp))
		}
		_, _ = again.Body.Close(), out.Body.Close()
	})
	t.Run("no admission", func(t *testing.T) {
		p, _, cp := hxProxy(t, types.HostRuleApproveEach)
		cp.newState = types.ApprovalApproved
		out, err := p.outboundHostRuleRefused(hxReq(t, t.Context(), http.MethodPost, "http://"+hrHost+hxPath, nil))
		if err != nil || raises(cp) != 1 {
			t.Fatalf("err %v, raises %d; want it held", err, raises(cp))
		}
		_ = out.Body.Close()
	})
	t.Run("a deny since the release", func(t *testing.T) {
		p, buf, _, out := admit(t)
		p.policy.live.set([]string{hrHost})
		if _, err := p.outboundHostRuleRefused(out); hxRefusedBy(err) != "policy:denied" {
			t.Fatalf("err = %v, want policy:denied", err)
		}
		if len(p.exactSlots) != 0 || !strings.Contains(buf.String(), `"rule_source":"policy:denied"`) {
			t.Errorf("slots held %d, rows:\n%s", len(p.exactSlots), buf.String())
		}
	})
}

// TestHostExactQ7Origin: the scheme, lowercased, and the effective port are bound; another of either is another key.
func TestHostExactQ7Origin(t *testing.T) {
	p, _ := hcProxy(t, types.RunPolicySpec{HostRules: hxRules(types.HostRuleApproveEach)})
	keys := map[string]string{}
	for _, tc := range []struct {
		target, scheme string
		port           int
	}{
		{"https://" + hrHost + "/", "https", 443},
		{"http://" + hrHost + "/", "http", 80},
		{"https://" + hrHost + ":8443/", "https", 8443},
		{"HTTPS://" + hrHost + "/", "https", 443},
	} {
		req := hxReq(t, t.Context(), http.MethodGet, tc.target, nil)
		if strings.HasPrefix(tc.target, "HTTPS") {
			req.URL.Scheme = "HTTPS" // as a route might spell it
		}
		_, port := splitHostPort(req.URL.Host, defaultPortForScheme(req.URL.Scheme))
		e, bad := p.exactHeadOf(req, port)
		if bad != nil || e.Scheme != tc.scheme || e.Port != tc.port {
			t.Errorf("%s: %s %d (%v), want %s %d", tc.target, e.Scheme, e.Port, bad, tc.scheme, tc.port)
		}
		keys[types.HostExactKey(hrHost, "GET", "/", e)] = tc.target
	}
	if len(keys) != 3 {
		t.Errorf("distinct keys %d, want 3 (HTTPS:// is https://): %v", len(keys), keys)
	}
}

// TestHostExactQ8Instance: two proxies have different instances, one proxy always the same, and the key differs
// by instance.
func TestHostExactQ8Instance(t *testing.T) {
	a, b := newProxy(Options{RunID: uuid.New()}), newProxy(Options{RunID: uuid.New()})
	hex32 := func(s string) bool {
		_, err := hex.DecodeString(s)
		return len(s) == 32 && err == nil && s == strings.ToLower(s)
	}
	if a.exactInstance == b.exactInstance || !hex32(a.exactInstance) || !hex32(b.exactInstance) {
		t.Fatalf("instances %q and %q, want two different 32-hex ids", a.exactInstance, b.exactInstance)
	}
	req := hxReq(t, t.Context(), http.MethodGet, "http://"+hrHost+"/", nil)
	ea, _ := a.exactHeadOf(req, 80)
	ea2, _ := a.exactHeadOf(req, 80)
	eb, _ := b.exactHeadOf(req, 80)
	if ea.Instance != ea2.Instance || ea.Instance != a.exactInstance {
		t.Errorf("one proxy gave instances %q and %q", ea.Instance, ea2.Instance)
	}
	if types.HostExactKey(hrHost, "GET", "/", ea) == types.HostExactKey(hrHost, "GET", "/", eb) {
		t.Errorf("the key does not differ by instance")
	}
}

// TestHostExactChunkedSentAsContentLength: a body of unknown length is bound by the bytes read and sent with that
// Content-Length, no Transfer-Encoding, no trailer and no way to replay it.
func TestHostExactChunkedSentAsContentLength(t *testing.T) {
	p, _, cp := hxProxy(t, types.HostRuleApproveEach)
	cp.newState = types.ApprovalApproved
	payload := []byte(`{"items":[1,2,3]}`)
	req := hxReq(t, t.Context(), http.MethodPost, "http://"+hrHost+hxPath, io.MultiReader(bytes.NewReader(payload)))
	req.ContentLength, req.TransferEncoding = -1, []string{"chunked"}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	out, err := p.outboundHostRuleRefused(req)
	if err != nil {
		t.Fatal(err)
	}
	e := cp.hxScopes()[0].Exact
	if out.ContentLength != int64(len(payload)) || out.TransferEncoding != nil || out.Trailer != nil || out.GetBody != nil {
		t.Errorf("sent length %d, TE %v, trailer %v, GetBody set %v", out.ContentLength, out.TransferEncoding, out.Trailer, out.GetBody != nil)
	}
	if e.BodySHA256 != hxSum(payload) || e.BodyBytes != len(payload) || e.MediaType != "application/json" ||
		e.ContentTypeSHA256 != hxSum([]byte("application/json; charset=utf-8")) {
		t.Errorf("bound %+v", e)
	}
	got, _ := io.ReadAll(out.Body)
	if !bytes.Equal(got, payload) || hxSum(got) != e.BodySHA256 {
		t.Errorf("sent %q, want the bytes bound", got)
	}
}

// TestHostExactSlotRelease: the slot is given back at EOF (while the response may still stream), at Close, at the
// end of the request's context, and when the client goes away while waiting.
func TestHostExactSlotRelease(t *testing.T) {
	approved := func(t *testing.T, ctx context.Context) (*Proxy, *http.Request) {
		p, _, cp := hxProxy(t, types.HostRuleApproveEach)
		cp.newState = types.ApprovalApproved
		out, err := p.outboundHostRuleRefused(hxReq(t, ctx, http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader("abc")))
		if err != nil || len(p.exactSlots) != 1 || len(exactProcessSlots) != 1 {
			t.Fatalf("err %v, slots %d/%d; want one held", err, len(p.exactSlots), len(exactProcessSlots))
		}
		return p, out
	}
	t.Run("EOF", func(t *testing.T) {
		p, out := approved(t, t.Context())
		_, _ = io.ReadAll(out.Body)
		if len(p.exactSlots) != 0 || len(exactProcessSlots) != 0 {
			t.Errorf("slots %d/%d after EOF, before any Close or the context's end", len(p.exactSlots), len(exactProcessSlots))
		}
	})
	t.Run("Close", func(t *testing.T) {
		p, out := approved(t, t.Context())
		_ = out.Body.Close()
		if len(p.exactSlots) != 0 || len(exactProcessSlots) != 0 {
			t.Errorf("slots %d/%d after Close", len(p.exactSlots), len(exactProcessSlots))
		}
	})
	t.Run("the context ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		p, _ := approved(t, ctx)
		cancel()
		hcWait(t, "the slot given back", func() bool { return len(p.exactSlots) == 0 })
	})
	t.Run("the client goes away while waiting", func(t *testing.T) {
		p, _, cp := hxProxy(t, types.HostRuleApproveEach)
		hostCallSecond = time.Second
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := p.outboundHostRuleRefused(hxReq(t, ctx, http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader("abc")))
			done <- err
		}()
		hcWait(t, "the raise", func() bool { rows, _, _ := cp.counts(); return rows == 1 })
		cancel()
		if err := <-done; err == nil {
			t.Fatal("a request whose client went away was admitted")
		}
		if len(p.exactSlots) != 0 {
			t.Errorf("slots %d after the client went away", len(p.exactSlots))
		}
	})
}

// hxWaiters starts n exact requests on p, each with its own body, and waits until each has asked.
func hxWaiters(t *testing.T, p *Proxy, cp *hcCP, n int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{}, n)
	t.Cleanup(func() {
		cancel()
		for range n {
			<-done
		}
	})
	for i := range n {
		go func() {
			defer func() { done <- struct{}{} }()
			_, _ = p.outboundHostRuleRefused(hxReq(t, ctx, http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader(fmt.Sprint(i))))
		}()
	}
	hcWait(t, "every waiter to ask", func() bool { rows, _, _ := cp.counts(); return rows == n })
}

// hxBusy reports whether one more exact request on p is refused busy at once with detail, and no raise.
func hxBusy(t *testing.T, p *Proxy, cp *hcCP, detail string) bool {
	t.Helper()
	_, before, _ := cp.counts()
	_, err := p.outboundHostRuleRefused(hxReq(t, t.Context(), http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader("next")))
	_, after, _ := cp.counts()
	var hr *hostRuleRefusal
	return errors.As(err, &hr) && hr.log.RuleSource == ruleSourceHostRuleApprovalBusy && hr.hold != nil && hr.hold.detail == detail && after == before
}

// TestHostExactSlotsBusy: the 9th waiting exact request in a sidecar proxy, the 5th in a via_org engine and the
// 17th in the process are refused busy before anyone is asked: the run's busy text for a proxy's cap, the
// process's own for the process's.
func TestHostExactSlotsBusy(t *testing.T) {
	t.Run("sidecar", func(t *testing.T) {
		p, _, cp := hxProxy(t, types.HostRuleApproveEach)
		hostCallSecond = time.Second
		hxWaiters(t, p, cp, 8)
		if !hxBusy(t, p, cp, hostCallBusyText) {
			t.Error("the 9th exact request in a sidecar was not refused busy")
		}
	})
	t.Run("engine", func(t *testing.T) {
		p, _, cp := hxProxy(t, types.HostRuleApproveEach)
		p.engine, p.exactSlots = true, make(chan struct{}, 4) // as serverHooks.start sets them
		hostCallSecond = time.Second
		hxWaiters(t, p, cp, 4)
		if !hxBusy(t, p, cp, hostCallBusyText) {
			t.Error("the 5th exact request in an engine was not refused busy")
		}
	})
	t.Run("process", func(t *testing.T) {
		a, _, cpa := hxProxy(t, types.HostRuleApproveEach)
		b, _, cpb := hxProxy(t, types.HostRuleApproveEach)
		c, _, cpc := hxProxy(t, types.HostRuleApproveEach)
		hostCallSecond = time.Second
		hxWaiters(t, a, cpa, 8)
		hxWaiters(t, b, cpb, 8)
		if !hxBusy(t, c, cpc, exactProcessBusyText) || len(c.exactSlots) != 0 {
			t.Errorf("the 17th exact request in the process was not refused busy, or kept its proxy's slot (%d)", len(c.exactSlots))
		}
	})
}

// TestHostExactSlotCaps: an engine built through newServer holds 4 exact requests at once, a proxy 8.
func TestHostExactSlotCaps(t *testing.T) {
	f := viaOrgRuleFixtureWith(t, &fakeOrg{}, viaOrgHoldRules()...)
	if got := cap(f.engine.srv.proxy.exactSlots); got != 4 {
		t.Errorf("engine cap %d, want 4", got)
	}
	if got := cap(newProxy(Options{RunID: uuid.New()}).exactSlots); got != 8 {
		t.Errorf("proxy cap %d, want 8", got)
	}
}

// TestHostExactApprovedRunScopeSpentOnce: an approved exact row is spent by one request even when it reads
// decision_scope run; the same bytes then ask again.
func TestHostExactApprovedRunScopeSpentOnce(t *testing.T) {
	p, _, cp := hxProxy(t, types.HostRuleApproveEach)
	cp.newState, cp.newScope = types.ApprovalApproved, types.ScopeRun
	send := func() error {
		out, err := p.outboundHostRuleRefused(hxReq(t, t.Context(), http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader("same")))
		if err == nil {
			_ = out.Body.Close()
		}
		return err
	}
	if err := send(); err != nil {
		t.Fatalf("first: %v", err)
	}
	cp.mu.Lock()
	cp.newState, cp.newScope = "", ""
	cp.mu.Unlock()
	if err := send(); hxRefusedBy(err) != ruleSourceHostRuleApprovalWait {
		t.Fatalf("second: %v, want it held again (the yes was spent)", err)
	}
	if rows, _, _ := cp.counts(); rows != 2 {
		t.Errorf("rows %d, want a second ask", rows)
	}
}

// TestHostExactDenyHoldsForTheRun: a no on an exact key holds for the run, even one decided once; other bytes ask
// again.
func TestHostExactDenyHoldsForTheRun(t *testing.T) {
	p, _, cp := hxProxy(t, types.HostRuleApproveEach)
	cp.newState, cp.newScope = types.ApprovalDenied, types.ScopeOnce
	send := func(body string) error {
		_, err := p.outboundHostRuleRefused(hxReq(t, t.Context(), http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader(body)))
		return err
	}
	for i := range 2 {
		if err := send("same"); hxRefusedBy(err) != ruleSourceHostRuleApprovalDenied {
			t.Fatalf("send %d: %v, want %s", i, err, ruleSourceHostRuleApprovalDenied)
		}
	}
	if _, raises, _ := cp.counts(); raises != 1 {
		t.Errorf("raises %d, want the no kept with no second ask", raises)
	}
	_ = send("other")
	if _, raises, _ := cp.counts(); raises != 2 {
		t.Errorf("raises %d, want other bytes to ask again", raises)
	}
}

// TestHostExactPlainLaneStalledBody: on the plain lane, an exact request whose body stalls fails at the deadline
// the lane gate re-armed, before anyone is asked.
func TestHostExactPlainLaneStalledBody(t *testing.T) {
	prev := mitmReadTimeout
	mitmReadTimeout = 200 * time.Millisecond
	t.Cleanup(func() { mitmReadTimeout = prev })
	p, buf, cp := hxProxy(t, types.HostRuleApproveEach)
	srv := httptest.NewServer(p)
	defer srv.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "POST http://"+hrHost+hxPath+" HTTP/1.1\r\nHost: "+hrHost+"\r\nContent-Length: 10\r\n\r\nab"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	start := time.Now()
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("no answer to a stalled exact body: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || time.Since(start) > 5*time.Second {
		t.Errorf("status %d after %s, want 403 at the re-armed deadline", resp.StatusCode, time.Since(start))
	}
	if _, raises, _ := cp.counts(); raises != 0 || !strings.Contains(buf.String(), `"rule_source":"`+ruleSourceHostRuleExactRefused+`"`) {
		t.Errorf("raises %d, rows:\n%s", raises, buf.String())
	}
}

// TestLoadConfigRefusesAnUnknownHostRuleEffect: a sidecar config whose host rule names an effect outside the list
// is refused at load; approve_each loads.
func TestLoadConfigRefusesAnUnknownHostRuleEffect(t *testing.T) {
	for effect, wantErr := range map[string]bool{"approve_each": false, "hold": false, "approve_every": true, "": true} {
		rules := []any{map[string]any{"rules": []any{map[string]any{"host": hrHost, "effect": effect}}}}
		_, err := LoadConfigBytes(baseConfigJSON(t, map[string]any{"policy": map[string]any{"host_rules": rules}}))
		if (err != nil) != wantErr || (wantErr && !strings.Contains(err.Error(), "effect")) {
			t.Errorf("effect %q: err = %v, want refused %v", effect, err, wantErr)
		}
	}
}
