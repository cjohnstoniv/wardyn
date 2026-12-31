// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

// Tail-and-upload. A run that lives for weeks would otherwise deliver its cast
// only when the agent exits (never, if the sandbox is lost first) and as one
// PUT the control plane refuses past 64 MiB. So while asciinema records,
// wardyn-rec tails the cast file and uploads it in parts: every partInterval,
// or as soon as a part's worth (partMaxBytes) is waiting. Each part is the cast's own header
// line followed by whole event lines, so each is a valid asciicast v2 document
// and no event (nor a secret inside one) is split between two uploads, which
// the control plane masks one at a time. Part 1 goes to the upload URL itself,
// the one request a short run has always made; part n >= 2 goes to
// <url>/parts/<n>, and the control plane joins them (recording.OpenJoined).
// The cast file itself is left to grow; this only tracks how much of it is sent.
var (
	// partMaxBytes is the most a part holds, header included: half the control
	// plane's 64 MiB per-upload cap (maxRecordingUploadBytes in internal/api),
	// because the PG store applies that cap again after masking, and a secret
	// shorter than its placeholder lengthens a part. A part refused for size
	// would be re-sent unchanged and stall every part behind it.
	partMaxBytes int64 = 32 << 20
	partInterval       = 24 * time.Hour
	// firstPartInterval is how long the first part waits. A stop ends the recorder with no flush (the
	// sandbox's idle process exits on TERM and the kernel ends the rest), so a run killed before a
	// part went up lost its whole cast. Each part then waits twice as long as the last, up to
	// partInterval: a short run loses minutes, and a long one stays far under the control plane's part cap.
	firstPartInterval = 5 * time.Minute
	tailPoll          = 30 * time.Second
	// tailRetry spaces the attempts after a refused part, so an unreachable
	// control plane is not re-sent up to partMaxBytes on every poll.
	tailRetry = 10 * time.Minute
	// logRefresh is the longest a plain log's upload stands while the agent runs. Retention goes by the last write and
	// its shortest window is a day, and this upload is the run's only recording, so it goes up again well inside that,
	// also when it would send the same bytes: an agent that prints nothing new, or a log past the upload cap.
	logRefresh = 12 * time.Hour
)

type tailUploader struct {
	cast, url  string
	header     []byte    // the cast's first line, newline included; nil until written
	off        int64     // offset of the first cast byte not yet uploaded
	part       int       // the next part's number, from 1
	due        time.Time // when the interval trigger fires
	retryAt    time.Time // no mid-run attempt before this, after a refusal
	stop, done chan struct{}
}

// partWait is how long part n waits for the interval trigger.
func partWait(n int) time.Duration {
	return min(partInterval, firstPartInterval<<min(max(n-1, 0), 16))
}

func startTailUploader(cast, url string) *tailUploader {
	t := &tailUploader{
		cast: cast, url: url, part: 1, due: time.Now().Add(partWait(1)),
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	go t.loop()
	return t
}

func (t *tailUploader) loop() {
	defer close(t.done)
	tick := time.NewTicker(tailPoll)
	defer tick.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-tick.C:
			// Mid-run errors stay quiet: this process's stderr is the agent's own
			// terminal (a tmux pane, for a long run). The final flush reports
			// whatever never landed.
			_ = t.flush(false)
		}
	}
}

// finish stops the tail and uploads everything still unsent, a last line with
// no newline included, retrying a part that may yet pass (retryFinal).
func (t *tailUploader) finish() error {
	close(t.stop)
	<-t.done
	return retryFinal(func() error { return t.flush(true) })
}

// flush uploads the parts that are due: every waiting byte when final, else a
// part's worth of whole lines, or any whole lines once the interval is due.
func (t *tailUploader) flush(final bool) error {
	if !final && time.Now().Before(t.retryAt) {
		return nil
	}
	f, err := os.Open(t.cast)
	if err != nil {
		return fmt.Errorf("open cast: %w", err)
	}
	defer f.Close()
	if t.header == nil {
		h, err := bufio.NewReader(io.LimitReader(f, partMaxBytes)).ReadBytes('\n')
		if err != nil {
			if !final {
				return nil
			}
			// No complete header line at exit: send the file as it stands.
			return uploadCast(t.cast, t.url)
		}
		t.header, t.off = h, int64(len(h))
	}
	for {
		info, err := f.Stat()
		if err != nil {
			return fmt.Errorf("stat cast: %w", err)
		}
		pending := info.Size() - t.off
		room := partMaxBytes - int64(len(t.header))
		// A final flush always sends once more: the last bytes, or, with nothing pending after part 1, the
		// header line alone, so the final marker rides a real upload.
		if !(final ||
			!final && pending >= room ||
			!final && pending > 0 && !time.Now().Before(t.due)) {
			return nil
		}
		n := min(pending, room)
		body := make([]byte, int64(len(t.header))+n)
		copy(body, t.header)
		if _, err := f.ReadAt(body[len(t.header):], t.off); err != nil {
			return fmt.Errorf("read cast: %w", err)
		}
		if !final || pending > room {
			cut := bytes.LastIndexByte(body[len(t.header):], '\n') + 1
			if cut == 0 {
				if pending >= room {
					t.retryAt = time.Now().Add(tailRetry)
					return errors.New("an event line exceeds the upload cap")
				}
				return nil // only a partial line so far
			}
			body = body[:len(t.header)+cut]
		}
		url := t.url
		if t.part > 1 {
			url += "/parts/" + strconv.Itoa(t.part)
		}
		// The upload that leaves no bytes pending is the cast's last on a final flush.
		last := final && pending <= room
		finalPart := 0
		if last {
			finalPart = t.part
		}
		if err := putCast(body, url, finalPart); err != nil {
			t.retryAt = time.Now().Add(tailRetry)
			return fmt.Errorf("part %d: %w", t.part, err)
		}
		t.off += int64(len(body) - len(t.header))
		t.part++
		t.due = time.Now().Add(partWait(t.part))
		if last {
			return nil
		}
	}
}

// startLogUploader uploads the plain log so far while the agent runs, so a sandbox killed or lost before the agent
// exits leaves a recording. The waits are the cast's (partWait), up to logRefresh, but each upload is the log from its
// start and replaces the one before, unmarked, so the recording stays open. An empty log is not uploaded before the
// finish, refresh or not: there is nothing in it to keep. The finish it returns stops that, cancelling an upload still
// in flight since the final one replaces it, and uploads the whole log as final, retried as the cast's last part is
// (retryFinal). Mid-run errors stay quiet, as the cast's do.
func startLogUploader(log, url string) (finish func() error) {
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		n, sent, at, wait := 1, int64(0), time.Now(), partWait(1)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			if time.Since(at) >= logRefresh {
				sent = 0
			}
			switch now, err := uploadLogSoFar(ctx, log, url, sent); {
			case err != nil:
				wait = tailRetry
			case now == sent:
				wait = tailPoll
			default:
				n, sent, at = n+1, now, time.Now()
				wait = min(partWait(n), logRefresh)
			}
		}
	}()
	return func() error {
		stop()
		<-done
		return retryFinal(func() error { return uploadLog(log, url) })
	}
}

// uploadLogSoFar uploads the log's whole lines so far, up to the upload cap, and returns how many bytes that was: sent,
// with nothing uploaded, when that is no more than last time. For a log past the cap it is the cap itself, so the
// marker that says the log is cut goes up even when the bytes before it are the last upload's.
func uploadLogSoFar(ctx context.Context, log, url string, sent int64) (int64, error) {
	f, err := os.Open(log)
	if err != nil {
		return sent, fmt.Errorf("open log: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return sent, fmt.Errorf("stat log: %w", err)
	}
	size := info.Size()
	keep := cutAtLine(f, min(size, int64(maxLogUploadBytes-logMarkerReserve)))
	mark := keep
	if size > maxLogUploadBytes-logMarkerReserve {
		mark = maxLogUploadBytes
	} else {
		size = keep // only a line still being written is left out: the marker says log so far, not a cut
	}
	if mark <= sent {
		return sent, nil
	}
	return mark, putLogPrefix(ctx, f, keep, size, url, 0)
}

// uploadTransport is a clone of http.DefaultTransport with a bounded DialContext (uploadDialTimeout's doc) and
// Proxy: nil. The upload URL is the run proxy's own local route, e.g.
// http://wardyn-proxy:3128/wardyn/v1/recordings/<runID>, which the proxy serves only for a request sent to it
// directly; through HTTP_PROXY the same PUT would arrive in absolute form, take the forward path and be denied, so
// the upload must never depend on NO_PROXY naming the proxy host (internal/sidecar's upload client says the same).
func uploadTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: uploadDialTimeout}).DialContext
	return transport
}
