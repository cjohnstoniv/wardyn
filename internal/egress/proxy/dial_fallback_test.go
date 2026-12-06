// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	deadAddr = "93.184.216.34"
	goodAddr = "93.184.216.35"
)

// dialRecorder records the addresses a stub dial was asked for, in order.
type dialRecorder struct {
	mu   sync.Mutex
	got  []string
	dial func(ctx context.Context, addr string) (net.Conn, error)
}

func (d *dialRecorder) Dial(ctx context.Context, _, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.got = append(d.got, addr)
	d.mu.Unlock()
	return d.dial(ctx, addr)
}

func (d *dialRecorder) addrs() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.Join(d.got, " ")
}

// A host that resolves to several vetted addresses yields all of them, in the resolver's order.
func TestEgressTarget_NamesEveryVettedAddress(t *testing.T) {
	p := newProxy(Options{
		RunID:    uuid.New(),
		Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"multi.example.com"}}),
		Sink:     &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 64)},
		Resolver: fakeResolver{m: map[string][]net.IP{"multi.example.com": ips(deadAddr, goodAddr)}},
	})
	got, _, err := p.egressTarget("multi.example.com", 443)
	if err != nil {
		t.Fatal(err)
	}
	if want := deadAddr + ":443" + dialTargetSep + goodAddr + ":443"; got != want {
		t.Errorf("target = %q, want %q", got, want)
	}
}

// A first address that refuses does not fail the request: the next vetted one answers.
func TestProxy_RequestSucceedsWhenTheFirstVettedAddressRefuses(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer up.Close()
	rec := &dialRecorder{dial: func(ctx context.Context, addr string) (net.Conn, error) {
		if addr == deadAddr+":80" {
			return nil, errors.New("connect: network is unreachable")
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", up.Listener.Addr().String())
	}}
	p := newProxy(Options{
		RunID:    uuid.New(),
		Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"multi.example.com"}}),
		Sink:     &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 64)},
		Resolver: fakeResolver{m: map[string][]net.IP{"multi.example.com": ips(deadAddr, goodAddr)}},
		Dial:     rec.Dial,
	})
	w := httptest.NewRecorder()
	p.ServeHTTP(w, mustAbsReq(t, http.MethodGet, "http://multi.example.com/", ""))
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("status %d body %q, want 200 ok", w.Code, w.Body.String())
	}
	if got, want := rec.addrs(), deadAddr+":80 "+goodAddr+":80"; got != want {
		t.Errorf("dialed %q, want %q (the refused address first, then the next)", got, want)
	}
}

// When the overall budget is spent, no further address is tried and the dial fails with what ended it.
func TestDialVetted_StopsWhenTheBudgetRunsOut(t *testing.T) {
	rec := &dialRecorder{dial: func(ctx context.Context, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	p := newProxy(Options{RunID: uuid.New(), Dial: rec.Dial})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	target := dialTarget(ips(deadAddr, goodAddr), 443)
	_, err := p.dialVetted(ctx, "tcp", target, "multi.example.com")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if got, want := rec.addrs(), deadAddr+":443"; got != want {
		t.Errorf("dialed %q, want only %q once the budget was spent", got, want)
	}
}
