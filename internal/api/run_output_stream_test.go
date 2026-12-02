// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// streamTimers shrinks the stream's clocks for one test.
func streamTimers(t *testing.T) {
	t.Helper()
	r, l, p, s := runOutputStreamRelease, runOutputStreamLinger, runOutputStreamPoll, runOutputStreamSettle
	runOutputStreamRelease, runOutputStreamLinger, runOutputStreamPoll, runOutputStreamSettle = 20*time.Millisecond, 100*time.Millisecond, 20*time.Millisecond, 600*time.Millisecond
	t.Cleanup(func() {
		runOutputStreamRelease, runOutputStreamLinger, runOutputStreamPoll, runOutputStreamSettle = r, l, p, s
	})
}

// outFrame is one event of an open output stream.
type outFrame struct{ event, id, data string }

type outputStreamConn struct {
	t    *testing.T
	resp *http.Response
	sc   *bufio.Scanner
}

// openOutputStream opens GET /runs/{id}/output/stream as cookie's reader; the status is the answer's.
func openOutputStream(t *testing.T, ctx context.Context, base string, id uuid.UUID, cookie *http.Cookie, lastEventID, query string) (*outputStreamConn, int) {
	t.Helper()
	return openOutputStreamAs(t, ctx, base, id, func(r *http.Request) { r.AddCookie(cookie) }, lastEventID, query)
}

// bearerAuth authenticates a request with token.
func streamBearer(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

// openOutputStreamAs is openOutputStream for any caller: auth authenticates the request.
func openOutputStreamAs(t *testing.T, ctx context.Context, base string, id uuid.UUID, auth func(*http.Request), lastEventID, query string) (*outputStreamConn, int) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/runs/"+id.String()+"/output/stream"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth(req)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET output stream: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return &outputStreamConn{t: t, resp: resp, sc: bufio.NewScanner(resp.Body)}, resp.StatusCode
}

// drain reads every event until the server closes the stream.
func (c *outputStreamConn) drain() []outFrame {
	c.t.Helper()
	var out []outFrame
	for {
		f, ok := c.next()
		if !ok {
			return out
		}
		out = append(out, f)
	}
}

// next reads one event, skipping comments and the retry line. ok is false once the server closed the stream.
func (c *outputStreamConn) next() (f outFrame, ok bool) {
	c.t.Helper()
	have := false
	for c.sc.Scan() {
		line := c.sc.Text()
		switch {
		case line == "":
			if have {
				return f, true
			}
		case strings.HasPrefix(line, "id: "):
			f.id, have = strings.TrimPrefix(line, "id: "), true
		case strings.HasPrefix(line, "event: "):
			f.event, have = strings.TrimPrefix(line, "event: "), true
		case strings.HasPrefix(line, "data: "):
			f.data, have = strings.TrimPrefix(line, "data: "), true
		}
	}
	return f, false
}

type outLineData struct {
	Offset int64  `json:"offset"`
	Text   string `json:"text"`
}

func (f outFrame) line(t *testing.T) outLineData {
	t.Helper()
	var d outLineData
	if f.event != "output" || json.Unmarshal([]byte(f.data), &d) != nil {
		t.Fatalf("frame %+v is not an output line", f)
	}
	return d
}

type outEnd struct {
	State    types.RunState `json:"state"`
	Cursor   string         `json:"cursor"`
	Complete bool           `json:"complete"`
}

func (f outFrame) end(t *testing.T) outEnd {
	t.Helper()
	var d outEnd
	if f.event != "end" || json.Unmarshal([]byte(f.data), &d) != nil {
		t.Fatalf("frame %+v is not an end", f)
	}
	return d
}

func streamFixture(t *testing.T, state types.RunState) (*Server, uuid.UUID, *httptest.Server, *http.Cookie, func(...string)) {
	t.Helper()
	return streamFixtureWith(t, state)
}

// streamFixtureWith is streamFixture on a server shaped by shape.
func streamFixtureWith(t *testing.T, state types.RunState, shape ...func(*Config)) (*Server, uuid.UUID, *httptest.Server, *http.Cookie, func(...string)) {
	t.Helper()
	streamTimers(t)
	srv, _, seed := runOutputServer(t, shape...)
	id := seed(types.AgentRun{State: state})
	srv.runEvents.hold = 0 // the matrix server cuts a connection at once, which ends a stream the test means to follow
	w := srv.openExecOutput(types.AgentRun{ID: id}, false)
	ts := httptest.NewServer(panicFails(t, srv.Handler()))
	t.Cleanup(ts.Close)
	return srv, id, ts, outputOwnerCookie(t), func(chunks ...string) { writeExecOutput(t, w, chunks...) }
}

// TestRunOutputStream_LinesAsWritten: a line goes out as its newline arrives, a partial line after the linger, and
// a line over the cap is split.
func TestRunOutputStream_LinesAsWritten(t *testing.T) {
	_, id, ts, cookie, write := streamFixture(t, types.RunRunning)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	write("one\ntwo\npar")
	c, code := openOutputStream(t, ctx, ts.URL, id, cookie, "", "")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	f, _ := c.next()
	first := f.line(t)
	f2, _ := c.next()
	if first.Offset != 0 || first.Text != "one\n" || f2.line(t).Offset != 4 || !strings.HasSuffix(f.id, ":4") || !strings.HasSuffix(f2.id, ":8") {
		t.Fatalf("lines = %+v %+v", f, f2)
	}
	f3, _ := c.next() // the partial line, after the linger
	if d := f3.line(t); d.Offset != 8 || d.Text != "par" || !strings.HasSuffix(f3.id, ":11") {
		t.Fatalf("partial = %+v", f3)
	}
	write("tial\n" + strings.Repeat("x", 20000) + "\n")
	var got []string
	for range 3 {
		f, ok := c.next()
		if !ok {
			t.Fatal("stream closed")
		}
		got = append(got, f.line(t).Text)
	}
	if got[0] != "tial\n" || len(got[1]) != runOutputStreamMaxLine || len(got[2]) != 20001-runOutputStreamMaxLine {
		t.Fatalf("lengths = %d %d %d, want tial, a split at %d and the rest", len(got[0]), len(got[1]), len(got[2]), runOutputStreamMaxLine)
	}
}

// TestRunOutputStream_EndsWithCaptureFinal: complete is true only after every byte, once the run is over and its
// tail is sealed.
func TestRunOutputStream_EndsWithCaptureFinal(t *testing.T) {
	srv, id, ts, cookie, write := streamFixture(t, types.RunRunning)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	write("a\nb")
	c, _ := openOutputStream(t, ctx, ts.URL, id, cookie, "", "")
	if f, _ := c.next(); f.line(t).Text != "a\n" {
		t.Fatalf("first = %+v", f)
	}
	if ok, err := srv.casRunState(ctx, id, types.RunRunning, types.RunCompleted); !ok || err != nil {
		t.Fatalf("end the run: %v %v", ok, err)
	}
	srv.finishRunOutput(ctx, id)
	f, _ := c.next()
	if f.line(t).Text != "b" {
		t.Fatalf("the final partial line = %+v", f)
	}
	f, _ = c.next()
	end := f.end(t)
	if !end.Complete || end.State != types.RunCompleted || end.Cursor != f.id || !strings.HasSuffix(end.Cursor, ":3") {
		t.Fatalf("end = %+v (id %q), want complete at offset 3", end, f.id)
	}
	if _, ok := c.next(); ok {
		t.Fatal("the stream carried bytes after end")
	}
}

// TestRunOutputStream_SettleBound: a terminal run whose capture never becomes final ends incomplete.
func TestRunOutputStream_SettleBound(t *testing.T) {
	_, id, ts, cookie, write := streamFixture(t, types.RunCompleted)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	write("x\n")
	c, _ := openOutputStream(t, ctx, ts.URL, id, cookie, "", "")
	if f, _ := c.next(); f.line(t).Text != "x\n" {
		t.Fatalf("first = %+v", f)
	}
	f, _ := c.next()
	if end := f.end(t); end.Complete {
		t.Fatalf("end = %+v, want complete false after the settle bound", end)
	}
}

// TestRunOutputStream_ResumeCursor: Last-Event-ID wins over ?cursor=, and a malformed cursor is 400.
func TestRunOutputStream_ResumeCursor(t *testing.T) {
	_, id, ts, cookie, write := streamFixture(t, types.RunRunning)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	write("a\nb\nc\n")
	c, _ := openOutputStream(t, ctx, ts.URL, id, cookie, "", "")
	f, _ := c.next()
	cursor := f.id // after "a\n"
	resumed, code := openOutputStream(t, ctx, ts.URL, id, cookie, cursor, "?cursor=zzz")
	if code != http.StatusOK {
		t.Fatalf("Last-Event-ID with a bad ?cursor=: status %d, want the header to win", code)
	}
	if g, _ := resumed.next(); g.line(t).Text != "b\n" {
		t.Fatalf("resumed at %+v, want b", g)
	}
	for _, bad := range []string{"x", "1", "1:", ":1", "1:-2", "1:" + strings.Repeat("9", 20)} {
		conn, code := openOutputStream(t, ctx, ts.URL, id, cookie, "", "?cursor="+bad)
		b, _ := io.ReadAll(conn.resp.Body)
		if code != http.StatusBadRequest || !strings.Contains(string(b), reasonRunOutputCursorInvalid) {
			t.Errorf("cursor %q: status %d body %s, want 400 %s", bad, code, b, reasonRunOutputCursorInvalid)
		}
	}
}

// TestRunOutputStream_HighOrUnknownCursorRestarts: a cursor of another generation, whatever it is, restarts the
// stream on the current capture without waiting.
func TestRunOutputStream_HighOrUnknownCursorRestarts(t *testing.T) {
	_, id, ts, cookie, write := streamFixture(t, types.RunRunning)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	write("hello\n")
	for _, cur := range []string{"99:0", "0:5", "1:999999"} {
		c, _ := openOutputStream(t, ctx, ts.URL, id, cookie, cur, "")
		g, ok := c.next()
		if !ok || g.event != "gap" || !strings.Contains(g.data, `"reason":"restarted"`) {
			t.Fatalf("cursor %q: first frame %+v, want a restarted gap", cur, g)
		}
		if l, _ := c.next(); l.line(t).Text != "hello\n" {
			t.Fatalf("cursor %q: after the restart %+v, want the current capture", cur, l)
		}
	}
}

// TestRunOutputStream_PersistOffRestartRestarts: a new tail for the run (a restart or a revive) is a new capture,
// so the old cursor restarts and never resumes.
func TestRunOutputStream_PersistOffRestartRestarts(t *testing.T) {
	srv, id, ts, cookie, write := streamFixture(t, types.RunRunning)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	write("old\n")
	c, _ := openOutputStream(t, ctx, ts.URL, id, cookie, "", "")
	f, _ := c.next()
	old := f.id
	writeExecOutput(t, srv.openExecOutput(types.AgentRun{ID: id}, false), "new\n")
	again, _ := openOutputStream(t, ctx, ts.URL, id, cookie, old, "")
	g, _ := again.next()
	if g.event != "gap" || !strings.Contains(g.data, "restarted") {
		t.Fatalf("first = %+v, want restarted", g)
	}
	if l, _ := again.next(); l.line(t).Text != "new\n" || l.id == old {
		t.Fatalf("after restart = %+v", l)
	}
}

// TestRunOutputStream_SameGateAsOutput: a caller's status on the stream equals the status on /output.
func TestRunOutputStream_SameGateAsOutput(t *testing.T) {
	_, id, ts, _, write := streamFixture(t, types.RunRunning)
	write("x\n")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for name, cookie := range map[string]*http.Cookie{
		"owner":   outputOwnerCookie(t),
		"foreign": ssoSession(t, "sub-other", "other@corp.example", "user"),
	} {
		conn, code := openOutputStream(t, ctx, ts.URL, id, cookie, "", "")
		conn.resp.Body.Close()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/runs/"+id.String()+"/output", nil)
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if code != resp.StatusCode {
			t.Errorf("%s: stream status %d, /output status %d, want equal", name, code, resp.StatusCode)
		}
	}
}

// TestRunOutputStream_SDKResumesAcrossDisconnect runs the real SDK against the real router: the server closes each
// held connection, and the concatenated text equals the bytes written, with no repeat.
func TestRunOutputStream_SDKResumesAcrossDisconnect(t *testing.T) {
	srv, id, ts, cookie, write := streamFixture(t, types.RunRunning)
	srv.runEvents.hold = 150 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := client.New(ts.URL, "")
	c.HTTPClient = &http.Client{Transport: cookieTransport{cookie}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	go func() {
		for i := range 12 {
			line := "line " + strconv.Itoa(i) + "\n"
			write(line)
			time.Sleep(60 * time.Millisecond)
		}
		_, _ = srv.casRunState(ctx, id, types.RunRunning, types.RunCompleted)
		srv.finishRunOutput(ctx, id)
	}()
	var got strings.Builder
	end, err := c.RunOutputStream(ctx, id, "", func(ev client.RunOutputEvent) error {
		if ev.Type == client.RunOutputLine {
			got.WriteString(ev.Text)
		}
		return nil
	})
	if err != nil || !end.Complete {
		t.Fatalf("end = %+v, err = %v", end, err)
	}
	var wantFinal strings.Builder
	for i := range 12 {
		wantFinal.WriteString("line " + strconv.Itoa(i) + "\n")
	}
	if got.String() != wantFinal.String() {
		t.Fatalf("got %q, want the 12 lines once each", got.String())
	}
}

// cookieTransport sends a session cookie with every request.
type cookieTransport struct{ c *http.Cookie }

func (t cookieTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.AddCookie(t.c)
	return http.DefaultTransport.RoundTrip(r)
}
