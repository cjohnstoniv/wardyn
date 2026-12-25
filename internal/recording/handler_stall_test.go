// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// endlessCast streams zeros and gives its slot back on Close, as a PGStore cast does.
type endlessCast struct{ release func() }

func (endlessCast) Read(p []byte) (int, error) { return len(p), nil }
func (c endlessCast) Close() error             { c.release(); return nil }

type slotStore struct {
	recording.Store
	slots *recording.SlotQueue
	size  int64 // the cast's length; 0 never ends
}

func (s slotStore) OpenCast(ctx context.Context, _ string) (io.ReadCloser, error) {
	release, err := s.slots.Take(ctx)
	if err != nil {
		return nil, err
	}
	cast := endlessCast{release: release}
	if s.size == 0 {
		return cast, nil
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(cast, s.size), cast}, nil
}

// A reader that stops reading must not hold a read slot past the replay write bound.
func TestHandler_StalledReaderFreesItsSlot(t *testing.T) {
	defer recording.SetReplayWriteTimeout(300 * time.Millisecond)()
	const runID = "0a000000-0000-4000-8000-000000000001"
	key := recording.CastKey(runID, "s1")
	store := slotStore{slots: recording.NewSlotQueue(1)}
	srv := httptest.NewServer(newTestRouter(store))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(1024)
	}
	if _, err := fmt.Fprintf(conn, "GET /api/v1/runs/%s/recording/%s HTTP/1.1\r\nHost: x\r\n\r\n", runID, key); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(conn).Peek(1); err != nil {
		t.Fatalf("no response: %v", err)
	}
	// The client reads nothing more: the socket buffers fill and the server's writes block.
	deadline := time.Now().Add(5 * time.Second)
	for store.slots.Held() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a stalled reader still holds the read slot after the write bound")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// slowClient takes every write in delay, inside the per-write bound, and fails one whose deadline is sooner.
type slowClient struct {
	*httptest.ResponseRecorder
	delay    time.Duration
	deadline time.Time
	got      int64
}

func (c *slowClient) SetWriteDeadline(t time.Time) error { c.deadline = t; return nil }
func (c *slowClient) Write(p []byte) (int, error) {
	if left := time.Until(c.deadline); left < c.delay {
		return 0, os.ErrDeadlineExceeded
	}
	time.Sleep(c.delay)
	c.got += int64(len(p))
	return len(p), nil
}

// A reader that keeps each write inside its bound but falls behind the least rate is cut and gives its slot back;
// one that keeps up gets the whole cast, past the per-write bound's length.
func TestHandler_SlowReaderFreesItsSlot(t *testing.T) {
	defer recording.SetReplayWriteTimeout(200 * time.Millisecond)()
	const runID, size = "0a000000-0000-4000-8000-000000000001", 1 << 20
	for _, tc := range []struct {
		name    string
		minRate int
		whole   bool
	}{
		{"behind the least rate", 100 << 20, false}, // a 32 KiB write in 20 ms is about 1.6 MiB/s
		{"ahead of it", 64 << 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer recording.SetReplayMinRate(tc.minRate)()
			store := slotStore{slots: recording.NewSlotQueue(1), size: size}
			client := &slowClient{ResponseRecorder: httptest.NewRecorder(), delay: 20 * time.Millisecond}
			newTestRouter(store).ServeHTTP(client, httptest.NewRequest("GET", fmt.Sprintf("/api/v1/runs/%s/recording/%s", runID, recording.CastKey(runID, "s1")), nil))
			if (client.got == size) != tc.whole || store.slots.Held() != 0 {
				t.Errorf("sent %d of %d bytes with %d slots held; want whole %v and none held", client.got, size, store.slots.Held(), tc.whole)
			}
		})
	}
}
