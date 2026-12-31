// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// logPut is what the fake control plane saw of one PUT.
type logPut struct {
	n      int64 // bytes received
	length int64 // declared Content-Length
	sum    [sha256.Size]byte
	head   []byte // first bytes of the body
	tail   []byte // last bytes of the body
}

// logServer answers every PUT with status and records it. It reads the body
// in full, as the real handler does, and hashes it rather than keeping it.
func logServer(t *testing.T, status int) (*httptest.Server, *[]logPut) {
	t.Helper()
	var puts []logPut
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		p := logPut{length: r.ContentLength}
		var buf [4096]byte
		for {
			k, err := r.Body.Read(buf[:])
			if k > 0 {
				h.Write(buf[:k])
				if p.head == nil {
					p.head = append([]byte(nil), buf[:min(k, 16)]...)
				}
				p.n += int64(k)
				p.tail = append(p.tail, buf[:k]...)
				if len(p.tail) > 1024 {
					p.tail = p.tail[len(p.tail)-1024:]
				}
			}
			if err != nil {
				break
			}
		}
		copy(p.sum[:], h.Sum(nil))
		puts = append(puts, p)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, &puts
}

// sparseLog makes a log of size bytes: zeros (sparse on disk) with a
// recognisable first and last line, and no other newline.
func sparseLog(t *testing.T, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "run.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("FIRST-LINE\n"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("LAST-LINE"), size-9); err != nil {
		t.Fatal(err)
	}
	return path
}

func fileSum(t *testing.T, path string) [sha256.Size]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	var s [sha256.Size]byte
	copy(s[:], h.Sum(nil))
	return s
}

// A small log reaches the server byte for byte, with its length declared.
func TestUploadLog_SmallParity(t *testing.T) {
	srv, puts := logServer(t, http.StatusNoContent)
	path := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(path, []byte("hello\nworld\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := uploadLog(path, srv.URL); err != nil {
		t.Fatal(err)
	}
	if len(*puts) != 1 {
		t.Fatalf("got %d PUTs, want 1", len(*puts))
	}
	p := (*puts)[0]
	if p.n != 12 || p.length != 12 || p.sum != fileSum(t, path) {
		t.Errorf("small log: n=%d length=%d, want 12/12 with identical bytes", p.n, p.length)
	}
}

// Logs the single-upload contract accepts today, 33 MiB and exactly the cap,
// upload complete: no prefix, no marker.
func TestUploadLog_WithinCapUploadsComplete(t *testing.T) {
	for _, size := range []int64{33 << 20, maxLogUploadBytes} {
		srv, puts := logServer(t, http.StatusNoContent)
		path := sparseLog(t, size)
		if err := uploadLog(path, srv.URL); err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		p := (*puts)[0]
		if p.n != size || p.length != size || p.sum != fileSum(t, path) {
			t.Errorf("%d bytes: server got n=%d length=%d, want the file complete", size, p.n, p.length)
		}
		if !bytes.HasSuffix(p.tail, []byte("LAST-LINE")) {
			t.Errorf("%d bytes: body does not end with the log's last line", size)
		}
	}
}

// Over the cap the server would refuse the lot, so a bounded prefix goes up
// instead, ends in a marker that says it is cut, and the file is untouched.
// The single 70 MiB line (no newline in it) takes the same path.
func TestUploadLog_OverCapSendsMarkedPrefix(t *testing.T) {
	for _, size := range []int64{maxLogUploadBytes + 1, 70 << 20} {
		srv, puts := logServer(t, http.StatusNoContent)
		path := sparseLog(t, size)
		before := fileSum(t, path)
		if err := uploadLog(path, srv.URL); err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		p := (*puts)[0]
		if p.n >= maxLogUploadBytes || p.n != p.length {
			t.Errorf("%d bytes: body %d (declared %d), want under the %d cap", size, p.n, p.length, maxLogUploadBytes)
		}
		if !bytes.HasPrefix(p.head, []byte("FIRST-LINE\n")) {
			t.Errorf("%d bytes: body does not start with the log's start: %q", size, p.head)
		}
		tail := string(p.tail)
		if !strings.Contains(tail, "log truncated") || !strings.HasSuffix(tail, "the rest was not]\n") {
			t.Errorf("%d bytes: body does not end in the truncation marker: %q", size, tail[max(0, len(tail)-200):])
		}
		if strings.Contains(tail, "LAST-LINE") {
			t.Errorf("%d bytes: the cut tail must not be presented as sent", size)
		}
		if fileSum(t, path) != before {
			t.Errorf("%d bytes: the local log was modified", size)
		}
	}
}

// The cut backs up to a line end in the last 4 KiB, so it does not slice through a secret on that line.
func TestUploadLog_OverCapCutsAtALineEnd(t *testing.T) {
	srv, puts := logServer(t, http.StatusNoContent)
	size := int64(maxLogUploadBytes + 1)
	path := sparseLog(t, size)
	keep := int64(maxLogUploadBytes - logMarkerReserve)
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("\n"), keep-100); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := uploadLog(path, srv.URL); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("the first %d of %d bytes were uploaded", keep-99, size)
	if tail := string((*puts)[0].tail); !strings.Contains(tail, want) {
		t.Errorf("marker %q does not say %q", tail[max(0, len(tail)-200):], want)
	}
}

// A refusal reaches the caller as an error, and delivery stays non-fatal with
// the local log intact.
func TestUploadLog_ServerRefusal(t *testing.T) {
	srv, puts := logServer(t, http.StatusRequestEntityTooLarge)
	path := sparseLog(t, maxLogUploadBytes+1)
	err := uploadLog(path, srv.URL)
	if err == nil || !strings.Contains(err.Error(), "413") {
		t.Fatalf("uploadLog err = %v, want the 413", err)
	}
	if len(*puts) != 1 {
		t.Errorf("got %d PUTs, want one (no retry)", len(*puts))
	}
	if err := deliverAndExit(path, "", func() error { return uploadLog(path, srv.URL) }, 0); err != nil {
		t.Errorf("deliverAndExit must stay non-fatal on a refusal, got %v", err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() != maxLogUploadBytes+1 {
		t.Errorf("local log must stay whole after a refusal: %v %v", fi, err)
	}
}

// A non-zero agent exit still uploads the log and is the process's exit code.
func TestRun_LogUploadKeepsAgentExit(t *testing.T) {
	srv, puts := logServer(t, http.StatusNoContent)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	args := []string{"-cast-dir", dir, "-run", "run-x", "-asciinema", "definitely-not-a-real-binary-xyz",
		"-upload-url", srv.URL, "--", "sh", "-c", "echo agent-output; exit 7"}
	c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
	c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"))
	_ = c.Run()
	if c.ProcessState.ExitCode() != 7 {
		t.Errorf("exit = %d, want the agent's 7", c.ProcessState.ExitCode())
	}
	srv.Close() // the upload came from another process: wait for the handler before reading what it stored
	if len(*puts) != 1 || !bytes.HasSuffix((*puts)[0].tail, []byte("agent-output\n")) {
		t.Errorf("the log of a failed agent must still upload: %+v", *puts)
	}
}

// A log goes up declared as a log, so the server need not guess from its first bytes; a cast does not.
func TestUploadLog_DeclaresItsFormat(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get(recording.FormatHeader))
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(path, []byte(`{"version": 2}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := uploadLog(path, srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := putCast([]byte("{}\n"), srv.URL, 0); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != recording.FormatLog || got[1] != "" {
		t.Errorf("format headers = %q, want the log declared and the cast not", got)
	}
}

// The closing line of the stdout copy comes after delivery, failed or not, so delivery's diagnostics cannot follow it.
func TestDeliverThenExit_ClosesTheCopyAfterDelivery(t *testing.T) {
	for _, derr := range []error{nil, fmt.Errorf("refused")} {
		var order []string
		err := deliverThenExit("unused", "", func() error { order = append(order, "deliver"); return derr }, 0,
			func() { order = append(order, "close") })
		if err != nil || strings.Join(order, ",") != "deliver,close" {
			t.Errorf("delivery error %v: err = %v, order = %v, want deliver then close", derr, err, order)
		}
	}
}

// The finish does not wait for a mid-run upload the server never answers: it cancels it and sends the final one.
func TestStartLogUploader_FinishCancelsTheUploadInFlight(t *testing.T) {
	orig, origPoll := firstPartInterval, tailPoll
	firstPartInterval, tailPoll = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { firstPartInterval, tailPoll = orig, origPoll })
	started, release, final := make(chan struct{}, 1), make(chan struct{}), make(chan string, 1)
	ps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get(recording.FinalHeader) == "" {
			started <- struct{}{}
			<-release
			return
		}
		final <- string(body)
	}))
	defer ps.Close()
	defer close(release)
	log := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(log, []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	finish := startLogUploader(log, ps.URL)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no upload while the agent ran")
	}
	if err := os.WriteFile(log, []byte("one\ntwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- finish() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finish waited for the upload in flight")
	}
	select {
	case body := <-final:
		if body != "one\ntwo\n" {
			t.Errorf("final upload = %q, want the whole log", body)
		}
	default:
		t.Error("finish sent no final upload")
	}
}

// The plain log goes up while the agent runs, unmarked and cut at a line, so a recorder that never finishes leaves what
// was written so far; at exit the whole log replaces it, marked final. Mutation: upload only at exit, and the agent
// below, which waits for the first upload, never sees one.
func TestRun_PlainLogUploadsWhileTheAgentRuns(t *testing.T) {
	ps := newPartServer(t)
	orig, origPoll := firstPartInterval, tailPoll
	firstPartInterval, tailPoll = 50*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { firstPartInterval, tailPoll = orig, origPoll })
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	ps.onFirst = func() { _ = os.WriteFile(seen, nil, 0o600) }
	script := `echo early; printf partial; i=0; while [ ! -e "$1" ] && [ $i -lt 500 ]; do sleep 0.02; i=$((i+1)); done; echo; echo late`
	err := recordPlainLog(filepath.Join(dir, "run.log"), plainLogOpts{agentArgv: []string{"/bin/sh", "-c", script, "sh", seen},
		uploadURL: ps.srv.URL + "/rec", recordingOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	ups, finals := ps.uploads(), ps.finalMarks()
	if len(ups) < 2 {
		t.Fatalf("uploads = %+v; want one while the agent ran and one at exit", ups)
	}
	if first := ups[0]; finals[0] != "" || first.path != "/rec" || !strings.HasPrefix(first.body, "early\n") ||
		strings.Contains(first.body, "late") || recording.LogCutAt([]byte(first.body)) < 0 {
		t.Errorf("first upload = %q (final %q); want the log so far, marked cut and not final", first.body, finals[0])
	}
	if last := ups[len(ups)-1]; finals[len(finals)-1] != "1" || last.path != "/rec" || last.body != "early\npartial\nlate\n" {
		t.Errorf("last upload = %q (final %q); want the whole log, final", last.body, finals[len(finals)-1])
	}
}

// With no new whole line since the last upload nothing is sent again.
func TestUploadLogSoFar_SendsOnlyWhenThereIsMore(t *testing.T) {
	ps := newPartServer(t)
	log := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(log, []byte("one\ntw"), 0o600); err != nil {
		t.Fatal(err)
	}
	sent, err := uploadLogSoFar(t.Context(), log, ps.srv.URL, 0)
	if err != nil || sent != 4 {
		t.Fatalf("first = %d, %v; want the 4 bytes of the whole line", sent, err)
	}
	if again, err := uploadLogSoFar(t.Context(), log, ps.srv.URL, sent); err != nil || again != sent || len(ps.uploads()) != 1 {
		t.Fatalf("again = %d, %v after %d uploads; want nothing sent", again, err, len(ps.uploads()))
	}
}

// A log that passes the cap right after an upload that ended at it goes up once more, for the marker that says it is
// cut, and then no more.
func TestUploadLogSoFar_SaysTheLogIsCutOnce(t *testing.T) {
	ps := newPartServer(t)
	path := filepath.Join(t.TempDir(), "run.log")
	line := bytes.Repeat([]byte("x"), 1023)
	body := bytes.Repeat(append(line, '\n'), (maxLogUploadBytes-1024)/1024)
	body = append(body, bytes.Repeat([]byte("y"), 1024-logMarkerReserve-1)...)
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	sent, err := uploadLogSoFar(t.Context(), path, ps.srv.URL, 0)
	if err != nil || sent != maxLogUploadBytes-logMarkerReserve {
		t.Fatalf("at the cap = %d, %v; want the whole log", sent, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := range 2 {
		if _, err := f.WriteString("more\n"); err != nil {
			t.Fatal(err)
		}
		if sent, err = uploadLogSoFar(t.Context(), path, ps.srv.URL, sent); err != nil || len(ps.uploads()) != 2 {
			t.Fatalf("past the cap, look %d: %v after %d uploads; want one more upload in all", i+1, err, len(ps.uploads()))
		}
	}
}

// While the agent runs, a log with nothing new goes up again once logRefresh has passed, so retention, which goes by the
// last write, does not take the recording of a run still going. Mutation: skip every upload that adds nothing, and the
// second never comes.
func TestStartLogUploader_RefreshesALogThatDoesNotGrow(t *testing.T) {
	ps := newPartServer(t)
	orig, origPoll, origRefresh := firstPartInterval, tailPoll, logRefresh
	firstPartInterval, tailPoll, logRefresh = 10*time.Millisecond, 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { firstPartInterval, tailPoll, logRefresh = orig, origPoll, origRefresh })
	log := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(log, []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	finish := startLogUploader(log, ps.srv.URL)
	start := time.Now()
	for len(ps.uploads()) < 3 && time.Since(start) < 20*time.Second {
		time.Sleep(5 * time.Millisecond)
	}
	took := time.Since(start)
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	ups, finals := ps.uploads(), ps.finalMarks()
	if len(ups) < 4 || ups[0] != ups[2] || finals[2] != "" {
		t.Fatalf("uploads = %+v (final %q); want the same log again while the agent runs", ups, finals)
	}
	if took < 2*logRefresh {
		t.Fatalf("two refreshes in %s; want them %s apart", took, logRefresh)
	}
}

// A log under the cap that is still being written is marked as the log so far; one past the cap is marked cut.
// Mutation: pass the file's size for both, and a partial last line reads as a truncated log.
func TestUploadLogSoFar_OnlyALogPastTheCapIsMarkedCut(t *testing.T) {
	ps := newPartServer(t)
	log := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(log, []byte("one\ntw"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := uploadLogSoFar(t.Context(), log, ps.srv.URL, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(log, maxLogUploadBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := uploadLogSoFar(t.Context(), log, ps.srv.URL, 0); err != nil {
		t.Fatal(err)
	}
	keep := int64(maxLogUploadBytes - logMarkerReserve)
	for i, want := range []string{recording.LogCutMarker(4, 4), recording.LogCutMarker(keep, maxLogUploadBytes)} {
		if body := ps.uploads()[i].body; !strings.HasSuffix(body, want) {
			t.Errorf("upload %d ends %q, want %q", i+1, body[max(0, len(body)-120):], want)
		}
	}
}
