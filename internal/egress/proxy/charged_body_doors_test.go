// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// chargedDoor sends one request with a body of at least size bytes through a door that holds it charged.
type chargedDoor struct {
	name string
	size int
	make func(t *testing.T) (*Proxy, func(context.Context) *httptest.ResponseRecorder)
}

const chargedDoorBody = 4 << 20

func chargedDoors() []chargedDoor {
	const size = chargedDoorBody
	pad := strings.Repeat("a", size)
	type sender = func(context.Context) *httptest.ResponseRecorder
	serve := func(p *Proxy, req *http.Request) sender {
		return func(ctx context.Context) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req.WithContext(ctx))
			return rec
		}
	}
	inTunnel := func(p *Proxy, req *http.Request, host string) sender {
		return func(ctx context.Context) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			p.serveMITMRequest(rec, req.WithContext(ctx), host, 443)
			return rec
		}
	}
	model := func(allowed []string, mode string, scanCap int) func(t *testing.T) (*Proxy, sender) {
		return func(t *testing.T) (*Proxy, sender) {
			old := maxLLMScanBody
			maxLLMScanBody = scanCap
			t.Cleanup(func() { maxLLMScanBody = old })
			p, _, _ := rrProxy(t, allowed, mode)
			return p, serve(p, mustLocalReq(t, http.MethodPost, rrAnthropic.brokered,
				strings.NewReader(`{"model":"claude-sonnet-5","messages":[{"role":"user","content":"`+pad+`"}]}`)))
		}
	}
	aws := func(inspected bool) func(t *testing.T) (*Proxy, sender) {
		return func(t *testing.T) (*Proxy, sender) {
			h := newSigV4Harness(t)
			if inspected {
				h.p.scanner = forwardScanEngine(t, "alert")
			}
			if _, err := h.p.awsSigV4Credentials(t.Context()); err != nil { // before the upstream is replaced
				t.Fatal(err)
			}
			return h.p, inTunnel(h.p, sandboxRequest(t, "POST", sigv4Bedrock, "/model/m/converse", pad, nil, "", "bedrock", "us-east-1", ""), sigv4Bedrock)
		}
	}
	return []chargedDoor{
		{"model route, listed model", size, model(rrAllowed(), "", maxLLMScanBody)},
		{"model route, inspected", size, model(nil, "alert", maxLLMScanBody)},
		{"model route, over the scan cap", size, model(nil, "alert", size/2)},
		{"plain forward, inspected", size, func(t *testing.T) (*Proxy, sender) {
			p, _ := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"connector.test"}}, "127.0.0.1:1", nil, nil)
			p.scanner = forwardScanEngine(t, "alert")
			return p, serve(p, httptest.NewRequest(http.MethodPost, "https://connector.test/api", strings.NewReader(pad)))
		}},
		{"forge API, inspected", 200 << 10, func(t *testing.T) (*Proxy, sender) { // the door checks at most 256 KiB
			h := newAPIHarness(t, types.PATForgeGitLab, apiGrants[types.PATForgeGitLab])
			h.p.scanner = forwardScanEngine(t, "alert")
			return h.p, inTunnel(h.p, rawAPIRequest(t, http.MethodPost, glBase+"/merge_requests", jsonCT,
				`{"source_branch":"f","target_branch":"main","title":"t","description":"`+pad[:200<<10]+`"}`, nil), apiHost)
		}},
		{"AWS re-signing", size, aws(false)},
		{"AWS re-signing, inspected", size, aws(true)},
		{"Azure gate", size, func(t *testing.T) (*Proxy, sender) {
			h := newAzureHarness(t, 2*size)
			h.p.mitmPlaintext = nil
			return h.p, inTunnel(h.p, azRequest(t, http.MethodPost, azMessages, `{"model":"`+azMain+`","pad":"`+pad+`"}`, nil), azHost)
		}},
		{"push rules", size, func(t *testing.T) (*Proxy, sender) {
			up := newGitBrokerUpstream(t, "gh-inst-token")
			p, _ := newGitBrokerProxyWithSpec(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv),
				contentRulesSpec(".github/workflows/**"))
			body := string(pushOfSize(t, p, "README.md", size))
			return p, serve(p, mustLocalReq(t, http.MethodPost, "/wardyn/gh/octocat/hello-world/git-receive-pack", strings.NewReader(body)))
		}},
	}
}

// http2Upstream makes p's upstreams one HTTP/2 server that h answers. wrap, when set, wraps its connections.
func http2Upstream(t *testing.T, p *Proxy, h http.HandlerFunc, wrap func(net.Conn) net.Conn) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	// The protocol's default. The client's connection keeps a buffer of one frame, and Go's server allows 1 MiB.
	srv.Config.HTTP2 = &http.HTTP2Config{MaxReadFrameSize: 16 << 10}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	dial := redirectDial(upstreamAddr(srv))
	p.offerHTTP2(func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil || wrap == nil {
			return c, err
		}
		return wrap(c), nil
	}, testInsecureTLSConfig)
}

func assertNothingCharged(t *testing.T, p *Proxy) {
	t.Helper()
	if !retainedBudgetEmpty(p) || p.azure != nil && !p.azure.budget.TryAcquire(azureInflightBudget) {
		t.Error("bytes still charged after the door returned")
	}
}

// heapInUse is the heap still reachable.
func heapInUse() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC() // the second drops what a sync.Pool still held
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// Every door that holds a body charged lets its bytes go with the charge. A cancelled HTTP/2 send returns to the
// door while its writer is still blocked on the shared connection, holding the request, so bytes the request
// still reached would stay in memory uncounted, one body for each cancelled request.
func TestChargedBody_GoesWithItsChargeAtEveryDoor(t *testing.T) {
	for _, door := range chargedDoors() {
		if door.size < chargedDoorBody {
			continue // too small to tell from the rest of the heap
		}
		t.Run(door.name, func(t *testing.T) {
			p, send := door.make(t)
			opened, stalled := make(chan struct{}), make(chan struct{})
			reached := sync.OnceFunc(func() { close(stalled) })
			http2Upstream(t, p, func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) },
				func(c net.Conn) net.Conn {
					return &stuckConn{Conn: c, left: 32 << 10, stuck: reached, onClose: func() {}, opened: opened}
				})
			t.Cleanup(func() { close(opened) }) // before the server closes, which waits for its connections
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			before, done := heapInUse(), make(chan struct{})
			go func() { defer close(done); send(ctx) }()
			select {
			case <-stalled:
			case <-done:
				t.Fatal("the door returned before its send stalled")
			}
			cancel()
			<-done
			assertNothingCharged(t, p)
			var kept int64
			waitFor(3*time.Second, func() bool { kept = heapInUse() - before; return kept < chargedDoorBody/4 })
			if kept >= chargedDoorBody/4 {
				t.Errorf("%d KiB still held after the charge went back", kept>>10)
			}
			runtime.KeepAlive(send) // the sandbox's own copy counts on both sides
		})
	}
}

// An upstream that answers before it has read the body still gets all of it: the door ends the body when it
// returns, not when the answer starts.
func TestChargedBody_SentWhileTheAnswerStreams(t *testing.T) {
	for _, door := range chargedDoors() {
		t.Run(door.name, func(t *testing.T) {
			p, send := door.make(t)
			var got int64
			var readErr error
			http2Upstream(t, p, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				got, readErr = io.Copy(io.Discard, r.Body)
				fmt.Fprintf(w, "read %d", got)
			}, nil)
			rec := send(t.Context())
			if want := fmt.Sprintf("read %d", got); rec.Code != http.StatusOK || rec.Body.String() != want || readErr != nil || got < int64(door.size) {
				t.Fatalf("status %d, answer %.200q, the upstream read %d bytes (%v), want the whole body", rec.Code, rec.Body, got, readErr)
			}
			assertNothingCharged(t, p)
		})
	}
}
